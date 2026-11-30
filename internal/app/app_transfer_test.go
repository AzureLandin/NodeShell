package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nodeshell/internal/sftpservice"
)

func TestAppTransferBindingsUninitialised(t *testing.T) {
	a := NewApp()
	if _, err := a.TransferGetTasks(); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferGetTasks = %v, want errBackendNotInitialised", err)
	}
	if _, err := a.TransferEnqueueUpload("s", "/", []string{"/tmp/a"}); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferEnqueueUpload = %v, want errBackendNotInitialised", err)
	}
	if _, err := a.TransferEnqueueDownload("s", "/a", "/tmp/a"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferEnqueueDownload = %v, want errBackendNotInitialised", err)
	}
	if _, err := a.TransferChooseUploadFiles("s", "/"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferChooseUploadFiles = %v, want errBackendNotInitialised", err)
	}
	if _, err := a.TransferChooseDownloadTarget("s", "/a", "a"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferChooseDownloadTarget = %v, want errBackendNotInitialised", err)
	}
	if err := a.TransferCancel("t1"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferCancel = %v, want errBackendNotInitialised", err)
	}
	if _, err := a.TransferRetry("t1"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferRetry = %v, want errBackendNotInitialised", err)
	}
	if err := a.TransferClear("t1"); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferClear = %v, want errBackendNotInitialised", err)
	}
	if err := a.TransferClearCompleted(); !errors.Is(err, errBackendNotInitialised) {
		t.Fatalf("TransferClearCompleted = %v, want errBackendNotInitialised", err)
	}
}

func waitForTransferDone(t *testing.T, a *App, taskID string) sftpservice.TransferTaskDTO {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tasks, err := a.TransferGetTasks()
		if err != nil {
			t.Fatalf("TransferGetTasks: %v", err)
		}
		for _, task := range tasks {
			if task.TaskID == taskID {
				switch task.State {
				case sftpservice.StateSucceeded, sftpservice.StateFailed, sftpservice.StateCancelled:
					return task
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for transfer task %s", taskID)
	return sftpservice.TransferTaskDTO{}
}

func TestAppTransferEnqueueUploadDownloadAndLifecycle(t *testing.T) {
	root := t.TempDir()
	a, sid, home := newSFTPApp(t, root, false)

	// Verify resolveSessionTitle resolves the host name ("lab") for active sessions
	// and falls back to the session ID when unknown.
	if got := a.resolveSessionTitle(sid); got != "lab" {
		t.Fatalf("resolveSessionTitle(%q) = %q, want %q", sid, got, "lab")
	}
	if got := a.resolveSessionTitle("unknown-sid"); got != "unknown-sid" {
		t.Fatalf("resolveSessionTitle(unknown) = %q, want unknown-sid", got)
	}

	// Empty task list initially.
	tasks, err := a.TransferGetTasks()
	if err != nil {
		t.Fatalf("TransferGetTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("initial tasks = %+v, want empty", tasks)
	}

	// Enqueue upload.
	cwd, err := a.SftpCwd(sid)
	if err != nil {
		t.Fatalf("SftpCwd: %v", err)
	}
	src := filepath.Join(home, "upload.txt")
	if err := os.WriteFile(src, []byte("hello transfer"), 0o600); err != nil {
		t.Fatal(err)
	}
	upIDs, err := a.TransferEnqueueUpload(sid, cwd, []string{src})
	if err != nil {
		t.Fatalf("TransferEnqueueUpload: %v", err)
	}
	if len(upIDs) != 1 {
		t.Fatalf("upIDs = %v, want 1 task", upIDs)
	}
	upTask := waitForTransferDone(t, a, upIDs[0])
	if upTask.State != sftpservice.StateSucceeded {
		t.Fatalf("upload task = %+v, want succeeded", upTask)
	}
	if upTask.SessionTitle != "lab" {
		t.Fatalf("upload SessionTitle = %q, want lab", upTask.SessionTitle)
	}

	// Enqueue download using a relative remote path (exercises resolveRemotePath).
	dst := filepath.Join(home, "downloaded.txt")
	dlID, err := a.TransferEnqueueDownload(sid, "upload.txt", dst)
	if err != nil {
		t.Fatalf("TransferEnqueueDownload: %v", err)
	}
	dlTask := waitForTransferDone(t, a, dlID)
	if dlTask.State != sftpservice.StateSucceeded {
		t.Fatalf("download task = %+v, want succeeded", dlTask)
	}
	gotBytes, err := os.ReadFile(dst)
	if err != nil || string(gotBytes) != "hello transfer" {
		t.Fatalf("downloaded file = (%q, %v), want %q", gotBytes, err, "hello transfer")
	}

	// Clear one task and ClearCompleted for the rest.
	if err := a.TransferClear(upIDs[0]); err != nil {
		t.Fatalf("TransferClear: %v", err)
	}
	if err := a.TransferClearCompleted(); err != nil {
		t.Fatalf("TransferClearCompleted: %v", err)
	}
	tasks, err = a.TransferGetTasks()
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 0 {
		t.Fatalf("tasks after clear = %+v, want empty", tasks)
	}
}

func TestAppTransferCancelAndRetry(t *testing.T) {
	root := t.TempDir()
	a, sid, home := newSFTPApp(t, root, false)

	// Enqueue a download of a missing file so it fails, then retry it.
	dlID, err := a.TransferEnqueueDownload(sid, "/nonexistent-file.bin", filepath.Join(home, "out.bin"))
	if err != nil {
		t.Fatalf("TransferEnqueueDownload: %v", err)
	}
	failed := waitForTransferDone(t, a, dlID)
	if failed.State != sftpservice.StateFailed {
		t.Fatalf("expected failed state, got %s", failed.State)
	}

	retryID, err := a.TransferRetry(dlID)
	if err != nil {
		t.Fatalf("TransferRetry: %v", err)
	}
	if retryID == "" || retryID == dlID {
		t.Fatalf("retryID = %q, want a new task id", retryID)
	}
	_ = waitForTransferDone(t, a, retryID)

	// Cancel unknown task returns an error from TransferManager.
	if err := a.TransferCancel("nonexistent-task"); err == nil {
		t.Fatal("TransferCancel of unknown task must error")
	}
}

func TestAppTransferChooseDialogs(t *testing.T) {
	origUpload := openUploadDialog
	origSave := openSaveDialog
	t.Cleanup(func() {
		openUploadDialog = origUpload
		openSaveDialog = origSave
	})

	root := t.TempDir()
	a, sid, home := newSFTPApp(t, root, false)

	// Without GUI context, dialog bindings return an error.
	if _, err := a.TransferChooseUploadFiles(sid, "."); err == nil {
		t.Fatal("TransferChooseUploadFiles outside GUI must error")
	}
	if _, err := a.TransferChooseDownloadTarget(sid, "x", "x"); err == nil {
		t.Fatal("TransferChooseDownloadTarget outside GUI must error")
	}

	// Set a non-nil context so dialogCtx() succeeds and fake dialogs run.
	a.mu.Lock()
	a.ctx = context.Background()
	a.mu.Unlock()

	// Cancelled dialogs return nil / empty without error.
	openUploadDialog = func(context.Context) ([]string, error) { return nil, nil }
	openSaveDialog = func(context.Context, string) (string, error) { return "", nil }

	if ids, err := a.TransferChooseUploadFiles(sid, "."); err != nil || ids != nil {
		t.Fatalf("cancelled TransferChooseUploadFiles = (%v, %v), want (nil, nil)", ids, err)
	}
	if id, err := a.TransferChooseDownloadTarget(sid, "x", "x"); err != nil || id != "" {
		t.Fatalf("cancelled TransferChooseDownloadTarget = (%q, %v), want (\"\", nil)", id, err)
	}

	// Selected files enqueue upload and download tasks.
	cwd, err := a.SftpCwd(sid)
	if err != nil {
		t.Fatalf("SftpCwd: %v", err)
	}
	src := filepath.Join(home, "chosen.txt")
	if err := os.WriteFile(src, []byte("chosen"), 0o600); err != nil {
		t.Fatal(err)
	}
	openUploadDialog = func(context.Context) ([]string, error) { return []string{src}, nil }
	ids, err := a.TransferChooseUploadFiles(sid, cwd)
	if err != nil || len(ids) != 1 {
		t.Fatalf("TransferChooseUploadFiles = (%v, %v), want 1 task", ids, err)
	}
	upTask := waitForTransferDone(t, a, ids[0])
	if upTask.State != sftpservice.StateSucceeded {
		t.Fatalf("chosen upload task = %+v, want succeeded", upTask)
	}

	dst := filepath.Join(home, "chosen-dl.txt")
	openSaveDialog = func(context.Context, string) (string, error) { return dst, nil }
	dlID, err := a.TransferChooseDownloadTarget(sid, "chosen.txt", "chosen.txt")
	if err != nil || dlID == "" {
		t.Fatalf("TransferChooseDownloadTarget = (%q, %v), want task id", dlID, err)
	}
	dlTask := waitForTransferDone(t, a, dlID)
	if dlTask.State != sftpservice.StateSucceeded {
		t.Fatalf("chosen download task = %+v, want succeeded", dlTask)
	}
}
