package mcpcli

import (
	"context"
	"os"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sftpservice"
)

// sftpDispose is safe to call with a nil service.
func (r *Runtime) sftpDispose(sessionID string) {
	if r.sftp != nil {
		r.sftp.Dispose(sessionID)
	}
}

// sftpInterrupt is safe to call with a nil service.
func (r *Runtime) sftpInterrupt(sessionID string) {
	if r.sftp != nil {
		r.sftp.Interrupt(sessionID)
	}
}

// sftpResult is one sftpOp worker outcome.
type sftpResult[T any] struct {
	value T
	err   error
}

// sftpOp runs one SFTP operation under ctx. pkg/sftp has no context API, so
// the operation runs on a worker goroutine; a cancelled ctx closes the
// session's SFTP client — unblocking every in-flight pkg/sftp call — then
// joins the worker (never a goroutine leak) and maps the outcome to
// CANCELLED. MCP-owned sessions Dispose the handle; guest sessions Interrupt
// so the GUI panel's cwd survives. The operation's own result wins when it
// finishes before the cancel is observed. The caller holds the session busy
// via begin/done; the join happens before this returns, so the busy count is
// never released while the worker could still be running. All five SFTP
// tools route through this helper; the ctx-aware operations (run_command,
// connect) pass ctx into the manager directly.
func sftpOp[T any](r *Runtime, ctx context.Context, sessionID string, run func() (T, error)) (T, error) {
	if ctx.Err() != nil {
		var zero T
		return zero, &Error{Code: apperror.Cancelled, Message: "Operation cancelled"}
	}
	ch := make(chan sftpResult[T], 1)
	go func() {
		v, err := run()
		ch <- sftpResult[T]{value: v, err: err}
	}()
	select {
	case res := <-ch:
		return res.value, res.err
	case <-ctx.Done():
		// pkg/sftp has no context API: closing the client unblocks the
		// worker. MCP-owned sessions Dispose the whole handle. Guest
		// sessions share the GUI SFTP service, so cancel only Interrupts
		// the cached client and keeps Session.cwd for the panel.
		if r.guest {
			r.sftpInterrupt(sessionID)
		} else {
			r.sftpDispose(sessionID)
		}
		<-ch // join the worker so no goroutine outlives the call
		var zero T
		return zero, &Error{Code: apperror.Cancelled, Message: "Operation cancelled"}
	}
}

func withSessionSFTP[T any](r *Runtime, ctx context.Context, sessionID string, run func(SFTP) (T, error)) (T, error) {
	done, err := r.begin(sessionID)
	if err != nil {
		var zero T
		return zero, err
	}
	defer done()
	if r.sftp == nil {
		var zero T
		return zero, &Error{Code: apperror.Unknown, Message: "SFTP is not initialised"}
	}
	if service, ok := r.sftp.(interface {
		WithIsolated(context.Context, string, func(*sftpservice.Service) error) error
	}); ok {
		var result T
		err := service.WithIsolated(ctx, sessionID, func(scoped *sftpservice.Service) error {
			var err error
			result, err = run(scoped)
			return err
		})
		if err != nil {
			var zero T
			if ctx.Err() != nil {
				return zero, &Error{Code: apperror.Cancelled, Message: "Operation cancelled"}
			}
			return zero, err
		}
		return result, nil
	}
	return sftpOp(r, ctx, sessionID, func() (T, error) { return run(r.sftp) })
}

// SftpList lists the session's remote directory; an optional path is chdir'd
// first (the TS side effect).
func (r *Runtime) SftpList(ctx context.Context, sessionID, remotePath string) (SftpListResult, error) {
	return r.sftpList(ctx, sessionID, remotePath, true)
}

// sftpList lists a remote directory. When chdir is true (MCP default) an
// optional path is chdir'd first so later tools see that cwd. When chdir is
// false the path is listed in place and the session cwd is left alone — the
// in-app Agent uses that so the GUI SFTP panel does not jump.
func (r *Runtime) sftpList(ctx context.Context, sessionID, remotePath string, chdir bool) (SftpListResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpListResult, error) {
		var cwd string
		listPath := remotePath
		if chdir {
			if remotePath != "" {
				resolved, err := sftp.Chdir(sessionID, remotePath)
				if err != nil {
					return SftpListResult{}, err
				}
				cwd = resolved
			}
		}
		if cwd == "" {
			if err := ctx.Err(); err != nil {
				return SftpListResult{}, err
			}
			var err error
			cwd, err = sftp.Cwd(sessionID)
			if err != nil {
				return SftpListResult{}, err
			}
		}
		if err := ctx.Err(); err != nil {
			return SftpListResult{}, err
		}
		if chdir {
			listPath = cwd
		}
		entries, err := sftp.List(sessionID, listPath)
		if err != nil {
			return SftpListResult{}, err
		}
		return SftpListResult{Cwd: cwd, Entries: entries}, nil
	})
}

// SftpRead reads a remote text file with the 512KiB cap; the result carries
// the resolved remote path.
func (r *Runtime) SftpRead(ctx context.Context, sessionID, remotePath string) (SftpReadResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpReadResult, error) {
		resolved, content, err := sftp.ReadText(sessionID, remotePath, MaxFileBytes)
		if err != nil {
			return SftpReadResult{}, err
		}
		return SftpReadResult{Path: resolved, Content: content}, nil
	})
}

// SftpReadRange reads a byte slice from a remote text file starting at offset
// for up to length bytes.
func (r *Runtime) SftpReadRange(ctx context.Context, sessionID, remotePath string, offset, length int64) (SftpReadResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpReadResult, error) {
		rs, ok := sftp.(RangeSFTP)
		if !ok {
			return SftpReadResult{}, &Error{Code: apperror.Unknown, Message: "Range read is unsupported by this SFTP service"}
		}
		res, err := rs.ReadTextRange(sessionID, remotePath, offset, length)
		if err != nil {
			return SftpReadResult{}, err
		}
		off := res.Offset
		end := res.End
		total := res.TotalSize
		eof := res.EOF
		return SftpReadResult{
			Path:       res.Path,
			Content:    res.Content,
			Offset:     &off,
			End:        &end,
			TotalSize:  &total,
			NextOffset: res.NextOffset,
			EOF:        &eof,
		}, nil
	})
}

// SftpWrite writes UTF-8 text (512KiB cap) and returns the resolved remote
// path of the written target.
func (r *Runtime) SftpWrite(ctx context.Context, sessionID, remotePath, content string) (SftpWriteResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpWriteResult, error) {
		resolved, err := sftp.WriteText(sessionID, remotePath, content, MaxFileBytes)
		if err != nil {
			return SftpWriteResult{}, err
		}
		return SftpWriteResult{OK: true, Path: resolved}, nil
	})
}

// SftpWriteWithOptions writes UTF-8 text (512KiB cap) with optional append
// and newly-created file mode options.
func (r *Runtime) SftpWriteWithOptions(ctx context.Context, sessionID, remotePath, content string, opts sftpservice.WriteTextOptions) (SftpWriteResult, error) {
	if !opts.Append && opts.Mode == nil {
		return r.SftpWrite(ctx, sessionID, remotePath, content)
	}
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpWriteResult, error) {
		ws, ok := sftp.(WriteOptionsSFTP)
		if !ok {
			return SftpWriteResult{}, &Error{Code: apperror.Unknown, Message: "Extended write options are unsupported by this SFTP service"}
		}
		resolved, err := ws.WriteTextWithOptions(sessionID, remotePath, content, MaxFileBytes, opts)
		if err != nil {
			return SftpWriteResult{}, err
		}
		return SftpWriteResult{OK: true, Path: resolved}, nil
	})
}

// SftpUpload uploads a home-bound local file into the session's current
// remote directory, optionally under an explicit remote name (the service
// enforces the home boundary and the atomic commit).
func (r *Runtime) SftpUpload(ctx context.Context, sessionID, localPath, remoteName string) (SftpUploadResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpUploadResult, error) {
		if err := sftp.UploadAs(sessionID, localPath, remoteName); err != nil {
			return SftpUploadResult{}, err
		}
		var name *string
		if remoteName != "" {
			n := remoteName
			name = &n
		}
		return SftpUploadResult{OK: true, LocalPath: localPath, RemoteName: name}, nil
	})
}

// SftpUploadPath uploads a home-bound local file or directory tree to
// remotePath (taking precedence over remoteName) or to remoteName under cwd.
func (r *Runtime) SftpUploadPath(ctx context.Context, sessionID, localPath, remoteName, remotePath string) (SftpUploadResult, error) {
	if remotePath == "" && !r.isLocalDir(localPath) {
		return r.SftpUpload(ctx, sessionID, localPath, remoteName)
	}
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpUploadResult, error) {
		ts, ok := sftp.(TreeSFTP)
		if !ok {
			return SftpUploadResult{}, &Error{Code: apperror.Unknown, Message: "Directory and path uploads are unsupported by this SFTP service"}
		}
		target := remotePath
		if target == "" {
			target = remoteName
		}
		res, err := ts.UploadPathTree(ctx, sessionID, localPath, target)
		if err != nil {
			return SftpUploadResult{}, err
		}
		ft := res.FilesTransferred
		sk := res.Skipped
		isDir := res.IsDirectory
		var name *string
		if remoteName != "" && remotePath == "" {
			n := remoteName
			name = &n
		}
		return SftpUploadResult{
			OK:               true,
			LocalPath:        localPath,
			RemoteName:       name,
			RemotePath:       res.TargetPath,
			FilesTransferred: &ft,
			Skipped:          &sk,
			IsDirectory:      &isDir,
		}, nil
	})
}

func (r *Runtime) isLocalDir(localPath string) bool {
	if service, ok := r.sftp.(interface{ IsLocalDirectory(string) bool }); ok {
		return service.IsLocalDirectory(localPath)
	}
	if localPath == "" {
		return false
	}
	info, err := os.Stat(localPath)
	return err == nil && info.IsDir()
}

// SftpDownload downloads a remote file or directory tree to a home-bound local
// path.
func (r *Runtime) SftpDownload(ctx context.Context, sessionID, remotePath, localPath string) (SftpDownloadResult, error) {
	return withSessionSFTP(r, ctx, sessionID, func(sftp SFTP) (SftpDownloadResult, error) {
		if ts, ok := sftp.(TreeSFTP); ok {
			res, err := ts.DownloadPathTree(ctx, sessionID, remotePath, localPath)
			if err != nil {
				return SftpDownloadResult{}, err
			}
			ft := res.FilesTransferred
			sk := res.Skipped
			isDir := res.IsDirectory
			return SftpDownloadResult{
				OK:               true,
				RemotePath:       remotePath,
				LocalPath:        localPath,
				FilesTransferred: &ft,
				Skipped:          &sk,
				IsDirectory:      &isDir,
			}, nil
		}
		if err := sftp.Download(sessionID, remotePath, localPath); err != nil {
			return SftpDownloadResult{}, err
		}
		return SftpDownloadResult{OK: true, RemotePath: remotePath, LocalPath: localPath}, nil
	})
}
