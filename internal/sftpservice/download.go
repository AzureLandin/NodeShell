package sftpservice

import (
	"context"
	"io"
	"os"
	"path"

	"nodeshell/internal/apperror"
	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

// Download streams a remote file to localPath. The local target must stay
// inside the home boundary (ResolveTarget: existing symlinks are resolved
// and rejected when they escape). An existing regular target keeps its
// permissions across the replace (the temp is chmod'd to the old mode before
// the atomic rename); a directory target is refused. Data is written to a
// same-directory temp file, synced and atomically replaced over the target,
// so a failed transfer keeps the previous target intact and cleans up the
// temp.
func (s *Service) Download(sessionID, remotePath, localPath string) error {
	plan, err := s.prepareDownload(context.Background(), sessionID, remotePath, localPath)
	if err != nil {
		return err
	}
	t := newTransfer(s.sink, sessionID, "down", plan.name, plan.total)
	t.start()
	if err := s.executeDownload(context.Background(), plan, t.add, nil); err != nil {
		t.fail()
		return err
	}
	t.finish()
	return nil
}

type downloadPlan struct {
	ss          *Session
	client      sshclient.SFTPClient
	remoteFile  io.ReadCloser
	name        string
	safeTarget  string
	boundary    *localpathguard.Boundary
	localTarget *localpathguard.DownloadTarget
	total       int64
}

func (s *Service) prepareDownload(ctx context.Context, sessionID, remotePath, localPath string) (*downloadPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return nil, err
	}
	remote := JoinRemote(cwd, remotePath)
	resolvedRemote, err := client.RealPath(remote)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolvedRemote)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}
	if isDir(fi) {
		return nil, errf(apperror.Unknown, "Path is a directory")
	}
	if localPath == "" {
		return nil, errf(apperror.Unknown, "local path is required")
	}
	root, err := localpathguard.OpenHome(s.home)
	if err != nil {
		return nil, err
	}
	rel, safeTarget, err := root.TargetPath(localPath)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	plan, err := prepareLocalDownload(root, rel, safeTarget, ss, client, resolvedRemote, fi.Size())
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	plan.boundary = root
	return plan, nil
}

func prepareLocalDownload(root *localpathguard.Boundary, rel, display string, ss *Session, client sshclient.SFTPClient, remote string, size int64) (*downloadPlan, error) {
	target, err := root.DownloadTarget(rel)
	if err != nil {
		return nil, err
	}
	remoteFile, err := client.Open(remote)
	if err != nil {
		_ = target.Close()
		return nil, ss.mapErr(client, err)
	}
	return &downloadPlan{ss: ss, client: client, remoteFile: remoteFile, name: path.Base(remote),
		safeTarget: display, localTarget: target, total: size}, nil
}

func (s *Service) executeDownload(ctx context.Context, plan *downloadPlan, onRead func(int), onFinalizing func()) error {
	if plan.boundary != nil {
		defer plan.boundary.Close()
	}
	defer plan.localTarget.Close()
	tmp, err := plan.localTarget.CreateTemp()
	if err != nil {
		_ = plan.remoteFile.Close()
		return err
	}
	defer tmp.Close()
	if err := s.streamDownload(ctx, plan, tmp, onRead); err != nil {
		return err
	}
	if onFinalizing != nil {
		onFinalizing()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return plan.localTarget.Commit(tmp)
}

// streamDownload verifies the remote byte count before the local commit.
func (s *Service) streamDownload(ctx context.Context, plan *downloadPlan, tmp *os.File, onRead func(int)) error {
	stop := context.AfterFunc(ctx, func() { _ = plan.remoteFile.Close() })
	defer stop()
	cr := &contextProgressReader{ctx: ctx, r: plan.remoteFile, onRead: onRead}
	n, err := io.Copy(tmp, cr)
	stop()
	closeErr := plan.remoteFile.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return plan.ss.mapErr(plan.client, err)
	}
	if n != plan.total {
		return errf(apperror.Unknown, "Remote file changed during download")
	}
	return plan.ss.mapErr(plan.client, closeErr)
}

// DownloadWithContext streams a remote file to localPath with context cancellation and progress updates.
func (s *Service) DownloadWithContext(
	ctx context.Context,
	sessionID, remotePath, localPath string,
	onProgress func(transferred, total int64, finalizing bool),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := s.prepareDownload(ctx, sessionID, remotePath, localPath)
	if err != nil {
		return err
	}
	onRead, onFinalizing := newThrottledProgress(plan.total, onProgress)
	return s.executeDownload(ctx, plan, onRead, onFinalizing)
}
