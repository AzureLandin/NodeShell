package app

import (
	"context"
	"path"
	"strings"

	"github.com/wailsapp/wails/v2/pkg/runtime"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sftpservice"
)

// sftpGUITextMaxBytes is the GUI text-editor cap; kept identical to the MCP
// MaxFileBytes (512KiB) so the same remote files are editable in both paths.
const sftpGUITextMaxBytes int64 = 512 * 1024

// SftpTextContent is the SftpReadText IPC payload.
type SftpTextContent struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// SftpTextPath is the SftpWriteText IPC payload.
type SftpTextPath struct {
	Path string `json:"path"`
}

var openUploadDialog = func(ctx context.Context) ([]string, error) {
	return runtime.OpenMultipleFilesDialog(ctx, runtime.OpenDialogOptions{Title: "Upload files"})
}

var openSaveDialog = func(ctx context.Context, defaultName string) (string, error) {
	return runtime.SaveFileDialog(ctx, runtime.SaveDialogOptions{Title: "Save file", DefaultFilename: defaultName})
}

var openPrivateKeyDialog = func(ctx context.Context) (string, error) {
	return runtime.OpenFileDialog(ctx, runtime.OpenDialogOptions{Title: "Select private key"})
}

func (a *App) dialogCtx() (context.Context, error) {
	a.mu.RLock()
	ctx := a.ctx
	a.mu.RUnlock()
	if ctx == nil {
		return nil, &appError{code: apperror.Unknown, message: "File dialogs are unavailable outside the GUI"}
	}
	return ctx, nil
}

// DialogOpenPrivateKeyFile opens the private-key picker.
func (a *App) DialogOpenPrivateKeyFile() (string, error) {
	ctx, err := a.dialogCtx()
	if err != nil {
		return "", err
	}
	return openPrivateKeyDialog(ctx)
}

func (a *App) sftpService() (*sftpservice.Service, error) {
	return requireService(a, func() *sftpservice.Service { return a.sftp })
}

// SftpList returns the session's current remote directory listing.
func (a *App) SftpList(sessionID string) ([]sftpservice.Entry, error) {
	svc, err := a.sftpService()
	if err != nil {
		return nil, err
	}
	return svc.List(sessionID, "")
}

// SftpCwd returns the session's current remote directory.
func (a *App) SftpCwd(sessionID string) (string, error) {
	svc, err := a.sftpService()
	if err != nil {
		return "", err
	}
	return svc.Cwd(sessionID)
}

// SftpChdir changes the session's remote directory and returns the new one.
func (a *App) SftpChdir(sessionID, remotePath string) (string, error) {
	svc, err := a.sftpService()
	if err != nil {
		return "", err
	}
	return svc.Chdir(sessionID, remotePath)
}

// SftpMkdir creates a directory under the session's current remote directory.
func (a *App) SftpMkdir(sessionID, name string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	return svc.Mkdir(sessionID, name)
}

// SftpRename moves a remote entry under the session's current directory.
func (a *App) SftpRename(sessionID, from, to string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	return svc.Rename(sessionID, from, to)
}

// SftpRemove deletes a remote entry recursively (never following symlinks).
func (a *App) SftpRemove(sessionID, remotePath string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	return svc.Remove(sessionID, remotePath)
}

// SftpUpload opens the multi-file selection dialog and uploads every chosen
// file into the session's current remote directory.
func (a *App) SftpUpload(sessionID string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	ctx, err := a.dialogCtx()
	if err != nil {
		return err
	}
	paths, err := openUploadDialog(ctx)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return nil
	}
	return svc.UploadPaths(sessionID, paths)
}

// SftpUploadPaths validates and uploads the given local paths.
func (a *App) SftpUploadPaths(sessionID string, localPaths []string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	return svc.UploadPaths(sessionID, localPaths)
}

// SftpDownload opens the save dialog with defaultName and downloads the
// remote file into the chosen target.
func (a *App) SftpDownload(sessionID, remotePath, defaultName string) error {
	svc, err := a.sftpService()
	if err != nil {
		return err
	}
	ctx, err := a.dialogCtx()
	if err != nil {
		return err
	}
	target, err := openSaveDialog(ctx, defaultName)
	if err != nil {
		return err
	}
	if target == "" {
		return nil
	}
	return svc.Download(sessionID, remotePath, target)
}

// SftpReadText reads a remote text file (512KiB cap) for the in-app editor.
func (a *App) SftpReadText(sessionID, remotePath string) (SftpTextContent, error) {
	svc, err := a.sftpService()
	if err != nil {
		return SftpTextContent{}, err
	}
	resolved, content, err := svc.ReadText(sessionID, remotePath, sftpGUITextMaxBytes)
	if err != nil {
		return SftpTextContent{}, err
	}
	return SftpTextContent{Path: resolved, Content: content}, nil
}

// SftpWriteText writes UTF-8 text to a remote file (512KiB cap) from the
// in-app editor.
func (a *App) SftpWriteText(sessionID, remotePath, content string) (SftpTextPath, error) {
	svc, err := a.sftpService()
	if err != nil {
		return SftpTextPath{}, err
	}
	resolved, err := svc.WriteText(sessionID, remotePath, content, sftpGUITextMaxBytes)
	if err != nil {
		return SftpTextPath{}, err
	}
	return SftpTextPath{Path: resolved}, nil
}

func (a *App) transferManager() (*sftpservice.TransferManager, error) {
	return requireService(a, func() *sftpservice.TransferManager { return a.transfer })
}

// TransferGetTasks returns a snapshot of all active and recent transfer tasks.
func (a *App) TransferGetTasks() (tasks []sftpservice.TransferTaskDTO, err error) {
	defer a.diagnose(diagOperationTransferList, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return nil, err
	}
	return tm.GetTasks(), nil
}

// TransferEnqueueUpload enqueues local file paths for upload into remoteDir.
func (a *App) TransferEnqueueUpload(sessionID, remoteDir string, localPaths []string) (ids []string, err error) {
	defer a.diagnose(diagOperationTransferEnqueueUpload, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return nil, err
	}
	return tm.EnqueueUpload(sessionID, a.resolveSessionTitle(sessionID), remoteDir, localPaths)
}

// TransferEnqueueDownload enqueues a single file download from remotePath to localPath.
func (a *App) TransferEnqueueDownload(sessionID, remotePath, localPath string) (id string, err error) {
	defer a.diagnose(diagOperationTransferEnqueueDownload, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return "", err
	}
	return tm.EnqueueDownload(sessionID, a.resolveSessionTitle(sessionID), a.resolveRemotePath(sessionID, remotePath), localPath)
}

// TransferChooseUploadFiles opens the file chooser dialog and enqueues selected files.
func (a *App) TransferChooseUploadFiles(sessionID, remoteDir string) (ids []string, err error) {
	defer a.diagnose(diagOperationTransferChooseUpload, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return nil, err
	}
	ctx, err := a.dialogCtx()
	if err != nil {
		return nil, err
	}
	paths, err := openUploadDialog(ctx)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	return tm.EnqueueUpload(sessionID, a.resolveSessionTitle(sessionID), remoteDir, paths)
}

// TransferChooseDownloadTarget opens the save file dialog and enqueues the download.
func (a *App) TransferChooseDownloadTarget(sessionID, remotePath, defaultName string) (id string, err error) {
	defer a.diagnose(diagOperationTransferChooseDownload, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return "", err
	}
	ctx, err := a.dialogCtx()
	if err != nil {
		return "", err
	}
	target, err := openSaveDialog(ctx, defaultName)
	if err != nil {
		return "", err
	}
	if target == "" {
		return "", nil
	}
	return tm.EnqueueDownload(sessionID, a.resolveSessionTitle(sessionID), a.resolveRemotePath(sessionID, remotePath), target)
}

// TransferCancel cancels a queued or running transfer task.
func (a *App) TransferCancel(taskID string) (err error) {
	defer a.diagnose(diagOperationTransferCancel, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return err
	}
	return tm.Cancel(taskID)
}

// TransferRetry retries a failed or cancelled transfer task.
func (a *App) TransferRetry(taskID string) (id string, err error) {
	defer a.diagnose(diagOperationTransferRetry, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return "", err
	}
	return tm.Retry(taskID)
}

// TransferClear removes a finished task from history.
func (a *App) TransferClear(taskID string) (err error) {
	defer a.diagnose(diagOperationTransferClear, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return err
	}
	return tm.Clear(taskID)
}

// TransferClearCompleted removes all completed, cancelled, or failed tasks.
func (a *App) TransferClearCompleted() (err error) {
	defer a.diagnose(diagOperationTransferClearCompleted, &err)()
	tm, err := a.transferManager()
	if err != nil {
		return err
	}
	return tm.ClearCompleted()
}

func (a *App) resolveRemotePath(sessionID, remotePath string) string {
	a.mu.RLock()
	svc := a.sftp
	a.mu.RUnlock()
	if svc != nil {
		return svc.ResolveRemotePath(sessionID, remotePath)
	}
	if strings.HasPrefix(remotePath, "/") {
		return path.Clean(remotePath)
	}
	return path.Clean("/" + remotePath)
}

func (a *App) resolveSessionTitle(sessionID string) string {
	a.mu.RLock()
	sessMgr := a.sessions
	hostStore := a.hosts
	a.mu.RUnlock()
	if sessMgr != nil && hostStore != nil {
		if hID, ok := sessMgr.HostID(sessionID); ok {
			if h, ok, _ := hostStore.GetByID(hID); ok && h.Name != "" {
				return h.Name
			}
		}
	}
	return sessionID
}
