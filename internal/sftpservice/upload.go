package sftpservice

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"nodeshell/internal/apperror"
	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

// Upload streams one local file into the session's current remote directory
// under its basename (UploadAs with an empty name).
func (s *Service) Upload(sessionID, localPath string) error {
	return s.UploadAs(sessionID, localPath, "")
}

// UploadAs streams one local file into the session's current remote
// directory under name — the explicit remote name when given (path segments
// resolve against the session cwd), otherwise the local basename. The remote
// write goes to a temp file that is renamed over the target on success, so a
// partial or failed transfer never leaves a truncated target in place. The
// local source must resolve inside the user home (symlinks followed and
// re-checked) and be a regular file — the home boundary is enforced here, at
// the service entry, never bypassed. An existing target is replaced (POSIX
// rename semantics, matching the Electron createWriteStream overwrite
// behaviour).
func (s *Service) UploadAs(sessionID, localPath, name string) error {
	plan, err := s.prepareUpload(context.Background(), sessionID, "", name, localPath, false)
	if err != nil {
		return err
	}
	t := newTransfer(s.sink, sessionID, "up", plan.name, plan.total)
	t.start()
	if err := s.executeUpload(context.Background(), plan, t.add, nil); err != nil {
		t.fail()
		return err
	}
	t.finish()
	return nil
}

type uploadPlan struct {
	ss      *Session
	client  sshclient.SFTPClient
	local   *os.File
	name    string
	target  string
	tmpName string
	total   int64
}

func (s *Service) prepareUpload(ctx context.Context, sessionID, remoteDir, remoteName, localPath string, useResolvedBase bool) (*uploadPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	local, safe, info, err := localpathguard.OpenExisting(localPath, s.home)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = local.Close()
		return nil, errf(apperror.Unknown, "Upload source is not a regular file")
	}
	if remoteName == "" {
		if useResolvedBase {
			remoteName = filepath.Base(safe)
		} else {
			remoteName = path.Base(strings.ReplaceAll(localPath, "\\", "/"))
		}
	}
	return s.openUploadTarget(sessionID, remoteDir, remoteName, local, info.Size())
}

func (s *Service) openUploadTarget(sessionID, remoteDir, name string, local *os.File, size int64) (_ *uploadPlan, err error) {
	defer func() {
		if err != nil {
			_ = local.Close()
		}
	}()
	if name == "" || name == "/" {
		return nil, errf(apperror.Unknown, "Upload name is invalid")
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return nil, err
	}
	if remoteDir == "" {
		remoteDir = cwd
	}
	target, err := resolveMutable(ss, client, JoinRemote(remoteDir, name))
	if err != nil {
		return nil, err
	}
	return &uploadPlan{ss: ss, client: client, local: local, name: name, target: target,
		tmpName: path.Join(path.Dir(target), ".nodeshell-upload-"+s.uuid()), total: size}, nil
}

func (s *Service) executeUpload(ctx context.Context, plan *uploadPlan, onRead func(int), onFinalizing func()) error {
	defer plan.local.Close()
	if err := s.streamUpload(ctx, plan, onRead); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = plan.client.Remove(plan.tmpName)
		return err
	}
	if onFinalizing != nil {
		onFinalizing()
	}
	if err := s.commitUpload(plan.ss, plan.client, plan.tmpName, plan.target); err != nil {
		_ = plan.client.Remove(plan.tmpName)
		return err
	}
	return nil
}

// streamUpload streams plan.local into a remote temp file; any failure closes
// and removes the temp so a partial file never reaches commitUpload.
func (s *Service) streamUpload(ctx context.Context, plan *uploadPlan, onRead func(int)) error {
	remote, err := plan.client.Create(plan.tmpName)
	if err != nil {
		return plan.ss.mapErr(plan.client, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = remote.Close()
			_ = plan.client.Remove(plan.tmpName)
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = remote.Close() })
	defer stop()

	cr := &contextProgressReader{ctx: ctx, r: plan.local, onRead: onRead}
	if _, err := io.Copy(remote, cr); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return plan.ss.mapErr(plan.client, err)
	}
	stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remote.Close(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return plan.ss.mapErr(plan.client, err)
	}
	cleanup = false
	return nil
}

// commitUpload moves the uploaded temp over target, preserving an existing
// target's permissions. The target is inspected first: absent takes a plain
// atomic Rename; present-regular is replaced keeping its mode — the temp is
// chmod'd to the old permissions BEFORE any rename, so a replaced file never
// exposes a default-created mode — preferring the posix-rename extension (an
// atomic overwrite) when the server advertises it. Without the extension,
// the target is first moved aside to a same-directory backup (fresh UUID —
// never a collision), the temp takes its place, and the backup is removed on
// success; a failed commit restores the backup so the previous target is
// never lost. A target that turns out to be a directory is refused — the
// fallback never moves (or later deletes) a directory. Any other Lstat
// failure (permission, transport) is mapped and never mistaken for "target
// absent", so a bare Rename is never attempted over a target that could not
// be inspected. A failed permission chmod aborts before any rename: the old
// target is untouched and the temp is removed by the caller's cleanup. Every
// error passes through mapRemoteErr so no path text crosses the boundary.
func (s *Service) commitUpload(ss *Session, client sshclient.SFTPClient, tmpName, target string) error {
	return s.commitUploadWithMode(ss, client, tmpName, target, nil)
}

func (s *Service) commitUploadWithMode(ss *Session, client sshclient.SFTPClient, tmpName, target string, newFileMode *os.FileMode) error {
	fi, err := client.Lstat(target)
	switch {
	case err == nil:
		if isDir(fi) {
			return errf(apperror.Unknown, "Path is a directory")
		}
	case errors.Is(err, os.ErrNotExist):
		if newFileMode != nil {
			if err := client.Chmod(tmpName, unixModeToFileMode(*newFileMode)); err != nil {
				return ss.mapErr(client, err)
			}
		}
		if err := client.Rename(tmpName, target); err != nil {
			return ss.mapErr(client, err)
		}
		return nil
	default:
		return ss.mapErr(client, err)
	}
	if err := client.Chmod(tmpName, fi.Mode().Perm()); err != nil {
		return ss.mapErr(client, err)
	}
	if _, ok := client.HasExtension("posix-rename@openssh.com"); ok {
		if err := client.PosixRename(tmpName, target); err != nil {
			return ss.mapErr(client, err)
		}
		return nil
	}
	backup := path.Join(path.Dir(target), ".nodeshell-backup-"+s.uuid())
	if err := client.Rename(target, backup); err != nil {
		return ss.mapErr(client, err)
	}
	if err := client.Rename(tmpName, target); err != nil {
		_ = client.Rename(backup, target) // best-effort restore
		return ss.mapErr(client, err)
	}
	_ = client.Remove(backup)
	return nil
}

// UploadPaths validates every local path against the home boundary, skips
// entries that are not regular files, and uploads the rest sequentially.
// Home violations are strict: the whole call fails observably so the UI can
// surface them.
func (s *Service) UploadPaths(sessionID string, localPaths []string) error {
	if len(localPaths) == 0 {
		return nil
	}
	var pending []string
	for _, p := range localPaths {
		if p == "" {
			continue
		}
		f, safe, info, err := localpathguard.OpenExisting(p, s.home)
		if err != nil {
			return err
		}
		_ = f.Close()
		if info.IsDir() {
			continue // directories are skipped, matching the Electron drop UI
		}
		pending = append(pending, safe)
	}
	for _, p := range pending {
		if err := s.Upload(sessionID, p); err != nil {
			return err
		}
	}
	return nil
}

// UploadWithContext streams a local file to remoteDir with context cancellation and progress updates.
func (s *Service) UploadWithContext(
	ctx context.Context,
	sessionID, remoteDir, localPath string,
	onProgress func(transferred, total int64, finalizing bool),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := s.prepareUpload(ctx, sessionID, remoteDir, "", localPath, true)
	if err != nil {
		return err
	}
	onRead, onFinalizing := newThrottledProgress(plan.total, onProgress)
	return s.executeUpload(ctx, plan, onRead, onFinalizing)
}
