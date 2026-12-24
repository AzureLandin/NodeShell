package sftpservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

// TestUploadDownloadRoundtrip uploads a file (temp + rename), downloads it
// to a fresh target and asserts byte equality; progress events carry
// sessionId/direction/name/done.
func TestUploadDownloadRoundtrip(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, sink := newTestService(t, root, home, false)
	const sid = "s1"

	content := strings.Repeat("hello sftp\n", 5000)
	src := filepath.Join(home, "data.bin")
	writeLocal(t, src, content)

	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	// The remote file exists and the temp is gone.
	remotePath := filepath.Join(root, "data.bin")
	gotRemote, err := os.ReadFile(remotePath)
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(gotRemote) != content {
		t.Fatalf("remote content mismatch (%d bytes)", len(gotRemote))
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp files left behind: %v", leftover)
	}

	// Upload again (overwrite semantics): new content replaces the old file.
	writeLocal(t, src, "shorter")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("Upload overwrite: %v", err)
	}
	gotRemote, _ = os.ReadFile(remotePath)
	if string(gotRemote) != "shorter" {
		t.Fatalf("overwrite left stale content %q", gotRemote)
	}

	// Download to a fresh local target.
	dl := filepath.Join(home, "downloads")
	if err := os.MkdirAll(dl, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dlTarget := filepath.Join(dl, "data.bin")
	writeLocal(t, dlTarget, "old contents must survive a failed download")
	if err := svc.Download(sid, "data.bin", dlTarget); err != nil {
		t.Fatalf("Download: %v", err)
	}
	gotDL, err := os.ReadFile(dlTarget)
	if err != nil {
		t.Fatalf("read download: %v", err)
	}
	if string(gotDL) != "shorter" {
		t.Fatalf("download content = %q, want %q", gotDL, "shorter")
	}
	leftover, _ = filepath.Glob(filepath.Join(dl, ".nodeshell-download-*"))
	if len(leftover) != 0 {
		t.Fatalf("download temp files left behind: %v", leftover)
	}

	events := sink.all()
	if len(events) < 6 {
		t.Fatalf("progress events = %d, want >= 6 (up x2, down x2 with initial+done)", len(events))
	}
	for _, e := range events {
		if e.SessionID != sid {
			t.Fatalf("event sessionId = %q, want %q", e.SessionID, sid)
		}
	}
	// Each transfer ends with a done event naming the file.
	var upDone, downDone bool
	for _, e := range events {
		if e.Done {
			if e.Direction == "up" && e.Name == "data.bin" {
				upDone = true
			}
			if e.Direction == "down" && e.Name == "data.bin" {
				downDone = true
			}
		}
	}
	if !upDone || !downDone {
		t.Fatalf("missing done events: up=%v down=%v (events=%+v)", upDone, downDone, events)
	}
}

// TestDownloadFailsKeepsOldTargetAndCleansTemp uses a read-only server so the
// remote open fails; the previous local target must survive and no temp file
// may remain.
func TestDownloadFailsKeepsOldTarget(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, true)
	const sid = "s1"

	target := filepath.Join(home, "keep.txt")
	writeLocal(t, target, "previous")

	if err := svc.Download(sid, "whatever.txt", target); err == nil {
		t.Fatal("download from a read-only server must fail")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target lost: %v", err)
	}
	if string(got) != "previous" {
		t.Fatalf("target content = %q, want %q", got, "previous")
	}
	leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*"))
	if len(leftover) != 0 {
		t.Fatalf("download temp left behind: %v", leftover)
	}
}

// TestUploadOverwritePrefersPosixRename simulates a spec-compliant server
// whose plain Rename refuses to overwrite an existing target: an overwriting
// upload must still succeed, so the service has to use the posix-rename
// extension rather than a bare Rename over the target.
func TestUploadOverwritePrefersPosixRename(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &specRenameClient{SFTPClient: c}
	})
	const sid = "s1"

	src := filepath.Join(home, "data.txt")
	writeLocal(t, src, "first")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	// The second upload replaces the existing remote target even though a
	// spec-compliant plain Rename would reject it.
	writeLocal(t, src, "second")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("overwrite Upload must succeed via posix-rename, got: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "data.txt"))
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(got) != "second" {
		t.Fatalf("remote content = %q, want %q", got, "second")
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp files left behind: %v", leftover)
	}
}

// TestUploadOverwriteFallbackNoExtension forces the fallback path (no
// posix-rename extension) on a server whose plain Rename is spec-compliant:
// the target is first moved to a same-directory backup, the temp takes its
// place, and the backup is removed — no temp or backup may remain.
func TestUploadOverwriteFallbackNoExtension(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &specRenameClient{SFTPClient: c, noPosix: true}
	})
	const sid = "s1"

	src := filepath.Join(home, "data.txt")
	writeLocal(t, src, "first")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	writeLocal(t, src, "second")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("overwrite Upload via fallback: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "data.txt"))
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(got) != "second" {
		t.Fatalf("remote content = %q, want %q", got, "second")
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}
	// No ".nodeshell-backup-*" file may survive the successful commit.
	backups, _ := filepath.Glob(filepath.Join(root, ".nodeshell-backup-*"))
	if len(backups) != 0 {
		t.Fatalf("upload backup left behind: %v", backups)
	}
}

// TestUploadFallbackCommitFailureRollsBack forces the fallback path and makes
// the final Rename(tmp, target) fail after the old target was moved aside:
// the upload must error, the old target must be restored, and neither the
// temp nor the backup may remain.
func TestUploadFallbackCommitFailureRollsBack(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		var commitRenames int
		return &specRenameClient{
			SFTPClient: c,
			noPosix:    true,
			renameFail: func(oldpath, _ string) bool {
				if !strings.HasPrefix(path.Base(oldpath), ".nodeshell-upload-") {
					return false
				}
				commitRenames++
				// Fail the overwrite commit (the second temp->target rename),
				// after the old target has already been moved aside.
				return commitRenames == 2
			},
		}
	})
	const sid = "s1"

	src := filepath.Join(home, "data.txt")
	writeLocal(t, src, "original")
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("first Upload: %v", err)
	}
	writeLocal(t, src, "new-content")
	if err := svc.Upload(sid, src); err == nil {
		t.Fatal("overwrite with a failing commit must error")
	}
	// The previous target is rolled back, not clobbered or lost.
	got, err := os.ReadFile(filepath.Join(root, "data.txt"))
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(got) != "original" {
		t.Fatalf("remote content = %q, want the rolled-back original %q", got, "original")
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}
	backups, _ := filepath.Glob(filepath.Join(root, ".nodeshell-backup-*"))
	if len(backups) != 0 {
		t.Fatalf("upload backup left behind: %v", backups)
	}
}

// TestCommitUploadLstatErrorRefusesRename: when Lstat on the target fails
// with a permission or an opaque error, commitUpload must map the error and
// never fall through to a plain Rename — a target that cannot be inspected
// must not be treated as absent. The upload temp is still cleaned up and the
// pre-existing target survives untouched.
func TestCommitUploadLstatErrorRefusesRename(t *testing.T) {
	for _, lstatErr := range []error{os.ErrPermission, errors.New("opaque transport failure")} {
		t.Run(lstatErr.Error(), func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			writeLocal(t, filepath.Join(root, "data.txt"), "existing target")
			var w *commitProbeClient
			svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
				w = &commitProbeClient{SFTPClient: c, lstatErr: lstatErr}
				return w
			})
			const sid = "s1"
			src := filepath.Join(home, "src.txt")
			writeLocal(t, src, "new content")

			if err := svc.Upload(sid, src); err == nil {
				t.Fatal("upload must fail when the target cannot be inspected")
			}
			if len(w.renames) != 0 {
				t.Fatalf("commitUpload called Rename (%v) despite a failing Lstat", w.renames)
			}
			leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
			if len(leftover) != 0 {
				t.Fatalf("upload temp left behind: %v", leftover)
			}
			got, err := os.ReadFile(filepath.Join(root, "data.txt"))
			if err != nil || string(got) != "existing target" {
				t.Fatalf("pre-existing target clobbered: %q, err=%v", got, err)
			}
		})
	}
}

// TestUploadOverDirectoryTargetRejected: committing an upload over a target
// that is a directory must be refused — the fallback must never move the
// directory to a backup path (or delete it after the commit).
func TestUploadOverDirectoryTargetRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &specRenameClient{SFTPClient: c, noPosix: true}
	})
	const sid = "s1"

	if err := svc.Mkdir(sid, "data.txt"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	src := filepath.Join(home, "data.txt")
	writeLocal(t, src, "new content")

	if err := svc.Upload(sid, src); err == nil {
		t.Fatal("upload over a directory target must be rejected")
	}
	fi, err := os.Stat(filepath.Join(root, "data.txt"))
	if err != nil || !fi.IsDir() {
		t.Fatalf("target directory lost or replaced: %v", err)
	}
	backups, _ := filepath.Glob(filepath.Join(root, ".nodeshell-backup-*"))
	if len(backups) != 0 {
		t.Fatalf("directory moved to backup: %v", backups)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}
}

// TestUploadOverwritePreservesMode: overwriting an existing remote target
// must keep the old permissions on the new content — the temp is chmod'd to
// the old mode before the commit rename — on both the posix-rename path and
// the no-extension fallback. The real SFTP server applies chmod via
// os.Chmod, whose mode bits are not honoured on Windows, so the mode equality
// is asserted only where the OS supports it.
func TestUploadOverwritePreservesMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o755} {
		for _, noPosix := range []bool{false, true} {
			t.Run(fmt.Sprintf("mode-%o-noPosix-%v", mode, noPosix), func(t *testing.T) {
				root := t.TempDir()
				home := t.TempDir()
				svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
					return &specRenameClient{SFTPClient: c, noPosix: noPosix}
				})
				const sid = "s1"

				remotePath := filepath.Join(root, "data.txt")
				if err := os.WriteFile(remotePath, []byte("old content"), mode); err != nil {
					t.Fatalf("seed remote target: %v", err)
				}
				seeded, err := os.Stat(remotePath)
				if err != nil {
					t.Fatalf("stat seeded target: %v", err)
				}
				src := filepath.Join(home, "data.txt")
				writeLocal(t, src, "new content")

				if err := svc.Upload(sid, src); err != nil {
					t.Fatalf("Upload overwrite: %v", err)
				}
				got, err := os.ReadFile(remotePath)
				if err != nil {
					t.Fatalf("read remote: %v", err)
				}
				if string(got) != "new content" {
					t.Fatalf("remote content = %q, want the new content", got)
				}
				if runtime.GOOS != "windows" {
					fi, err := os.Stat(remotePath)
					if err != nil {
						t.Fatalf("stat remote: %v", err)
					}
					if fi.Mode().Perm() != seeded.Mode().Perm() {
						t.Fatalf("remote mode = %o, want %o preserved", fi.Mode().Perm(), seeded.Mode().Perm())
					}
				}
				leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
				if len(leftover) != 0 {
					t.Fatalf("upload temp left behind: %v", leftover)
				}
			})
		}
	}
}

// TestUploadCommitChmodBeforeRename: when the target exists, commitUpload
// must chmod the temp with the old target's permissions BEFORE the commit
// rename, so a replaced file never exposes a default-created mode; when the
// target is absent it must skip the chmod and commit with a plain Rename.
func TestUploadCommitChmodBeforeRename(t *testing.T) {
	t.Run("existing target", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		remotePath := filepath.Join(root, "data.txt")
		if err := os.WriteFile(remotePath, []byte("old"), 0o600); err != nil {
			t.Fatalf("seed remote target: %v", err)
		}
		seeded, err := os.Stat(remotePath)
		if err != nil {
			t.Fatalf("stat seeded target: %v", err)
		}
		var w *permProbeClient
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			w = &permProbeClient{SFTPClient: c}
			return w
		})
		const sid = "s1"
		src := filepath.Join(home, "data.txt")
		writeLocal(t, src, "new")

		if err := svc.Upload(sid, src); err != nil {
			t.Fatalf("Upload overwrite: %v", err)
		}
		assertChmodPrecedesCommit(t, w.snapshot(), w.chmodPath, seeded.Mode().Perm())
	})

	t.Run("absent target", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		var w *permProbeClient
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			w = &permProbeClient{SFTPClient: c}
			return w
		})
		const sid = "s1"
		src := filepath.Join(home, "data.txt")
		writeLocal(t, src, "new")

		if err := svc.Upload(sid, src); err != nil {
			t.Fatalf("Upload to a fresh target: %v", err)
		}
		calls := w.snapshot()
		for _, c := range calls {
			if strings.HasPrefix(c, "chmod:") {
				t.Fatalf("absent target must not be chmod'd: %v", calls)
			}
			if strings.HasPrefix(c, "posix:") {
				t.Fatalf("absent target must commit with a plain Rename, got %v", calls)
			}
		}
		if len(calls) != 1 || !strings.HasPrefix(calls[0], "rename:") {
			t.Fatalf("commit calls = %v, want exactly one plain Rename", calls)
		}
		oldpath, _, _ := strings.Cut(strings.TrimPrefix(calls[0], "rename:"), " -> ")
		if base := path.Base(oldpath); !strings.HasPrefix(base, ".nodeshell-upload-") {
			t.Fatalf("rename source %q is not the upload temp", calls[0])
		}
	})
}

// TestUploadCommitChmodFailureKeepsTarget: when preserving permissions fails,
// the upload must error with a generic coded message, the previous target
// must survive untouched, no commit rename may be attempted, and the temp
// must be cleaned up.
func TestUploadCommitChmodFailureKeepsTarget(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	remotePath := filepath.Join(root, "data.txt")
	if err := os.WriteFile(remotePath, []byte("existing target"), 0o600); err != nil {
		t.Fatalf("seed remote target: %v", err)
	}
	var w *permProbeClient
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		w = &permProbeClient{SFTPClient: c, chmodFail: true}
		return w
	})
	const sid = "s1"
	src := filepath.Join(home, "data.txt")
	writeLocal(t, src, "new content")

	err := svc.Upload(sid, src)
	if err == nil {
		t.Fatal("upload must fail when the permission chmod fails")
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) {
		t.Fatalf("error = %T, want a coded error", err)
	}
	if msg := err.Error(); strings.Contains(msg, "simulated") || strings.Contains(msg, "existing") {
		t.Fatalf("error message %q leaks the underlying cause", msg)
	}
	got, err := os.ReadFile(remotePath)
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(got) != "existing target" {
		t.Fatalf("target content = %q, want the untouched original", got)
	}
	for _, c := range w.snapshot() {
		if strings.HasPrefix(c, "rename:") || strings.HasPrefix(c, "posix:") {
			t.Fatalf("commit rename attempted despite the chmod failure: %v", c)
		}
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}
}

// TestDownloadOverwritePreservesMode: overwriting an existing local target
// keeps its permissions — the temp is chmod'd to the old mode before the
// atomic replace. The mode equality is asserted only where the OS honours
// mode bits (not Windows).
func TestDownloadOverwritePreservesMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o755} {
		t.Run(fmt.Sprintf("mode-%o", mode), func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			svc, _ := newTestService(t, root, home, false)
			const sid = "s1"
			writeLocal(t, filepath.Join(root, "data.txt"), "remote content")

			target := filepath.Join(home, "data.txt")
			writeLocal(t, target, "old local content")
			if err := os.Chmod(target, mode); err != nil {
				t.Fatalf("chmod target: %v", err)
			}
			seeded, err := os.Stat(target)
			if err != nil {
				t.Fatalf("stat seeded target: %v", err)
			}

			if err := svc.Download(sid, "data.txt", target); err != nil {
				t.Fatalf("Download: %v", err)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatalf("read target: %v", err)
			}
			if string(got) != "remote content" {
				t.Fatalf("target content = %q, want the remote content", got)
			}
			if runtime.GOOS != "windows" {
				fi, err := os.Stat(target)
				if err != nil {
					t.Fatalf("stat target: %v", err)
				}
				if fi.Mode().Perm() != seeded.Mode().Perm() {
					t.Fatalf("target mode = %o, want %o preserved", fi.Mode().Perm(), seeded.Mode().Perm())
				}
			}
		})
	}
}

// TestDownloadNewTargetKeepsSafeDefaultMode: a download to a fresh path must
// keep the temp's 0600 default — never broadened. Asserted only where the OS
// honours mode bits.
func TestDownloadNewTargetKeepsSafeDefaultMode(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"
	writeLocal(t, filepath.Join(root, "data.txt"), "remote content")

	target := filepath.Join(home, "fresh.txt")
	if err := svc.Download(sid, "data.txt", target); err != nil {
		t.Fatalf("Download: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat target: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("fresh target mode = %o, want the 0600 temp default", fi.Mode().Perm())
		}
	}
}

// TestDownloadOverDirectoryTargetRejected: an existing directory as the
// download target is refused before any transfer and survives untouched.
func TestDownloadOverDirectoryTargetRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"
	writeLocal(t, filepath.Join(root, "data.txt"), "remote content")

	target := filepath.Join(home, "adir")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := svc.Download(sid, "data.txt", target); err == nil {
		t.Fatal("download over a directory target must be rejected")
	}
	fi, err := os.Stat(target)
	if err != nil || !fi.IsDir() {
		t.Fatalf("target directory lost or replaced: %v", err)
	}
	leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*"))
	if len(leftover) != 0 {
		t.Fatalf("download temp left behind: %v", leftover)
	}
}

// TestDownloadShortReadRejected delivers fewer bytes than the remote Stat
// reports: the download must fail with a generic error, keep the previous
// target intact, clean the temp, and end with a done event carrying the
// partial count (never raised to 100%).
func TestDownloadShortReadRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	remote := filepath.Join(root, "data.txt")
	writeLocal(t, remote, "a complete remote file") // real size 22 bytes
	svc, sink := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &truncatedOpenClient{SFTPClient: c, openReader: func() io.ReadCloser {
			// A transport that cuts the stream off after 5 bytes.
			return io.NopCloser(strings.NewReader("a com"))
		}}
	})
	const sid = "s1"

	target := filepath.Join(home, "data.txt")
	writeLocal(t, target, "previous target")

	err := svc.Download(sid, "data.txt", target)
	if err == nil {
		t.Fatal("short-read download must fail, not commit a truncated file")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target lost: %v", err)
	}
	if string(got) != "previous target" {
		t.Fatalf("target content = %q, want %q", got, "previous target")
	}
	leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*"))
	if len(leftover) != 0 {
		t.Fatalf("download temp left behind: %v", leftover)
	}

	// The final event is done=true with the partial count — never clamped to
	// the full size.
	events := sink.all()
	last, ok := lastDoneEvent(events)
	if !ok {
		t.Fatalf("no done event: %+v", events)
	}
	if last.Transferred >= last.Total {
		t.Fatalf("failed transfer must report the partial count, got transferred=%d total=%d", last.Transferred, last.Total)
	}
	if last.Transferred != 5 {
		t.Fatalf("partial transferred = %d, want 5 (bytes delivered before truncation)", last.Transferred)
	}
}

// TestDownloadLongReadRejected delivers more bytes than the remote Stat
// reports: an oversized stream is equally refused.
func TestDownloadLongReadRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	remote := filepath.Join(root, "data.txt")
	writeLocal(t, remote, "tiny") // real size 4 bytes
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &truncatedOpenClient{SFTPClient: c, openReader: func() io.ReadCloser {
			return io.NopCloser(strings.NewReader(strings.Repeat("x", 100)))
		}}
	})
	const sid = "s1"

	target := filepath.Join(home, "data.txt")
	writeLocal(t, target, "previous target")

	if err := svc.Download(sid, "data.txt", target); err == nil {
		t.Fatal("long-read download must fail")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("target lost: %v", err)
	}
	if string(got) != "previous target" {
		t.Fatalf("target content = %q, want %q", got, "previous target")
	}
	leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*"))
	if len(leftover) != 0 {
		t.Fatalf("download temp left behind: %v", leftover)
	}
}

// TestUploadToReadOnlyServerCleansTemp: a write that the server refuses
// leaves no temp file and never creates the target.
func TestUploadToReadOnlyServerCleansTemp(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, true)
	const sid = "s1"

	src := filepath.Join(home, "src.txt")
	writeLocal(t, src, "data")

	if err := svc.Upload(sid, src); err == nil {
		t.Fatal("upload to a read-only server must fail")
	}
	if _, err := os.Stat(filepath.Join(root, "src.txt")); !os.IsNotExist(err) {
		t.Fatalf("target created despite failure: %v", err)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}
}

// TestUploadPathsHomeEscapeRejected: a local path outside home fails the
// whole batch observably; directories are skipped; nothing transfers.
func TestUploadPathsHomeEscapeRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	outside := t.TempDir()
	writeLocal(t, filepath.Join(outside, "x.txt"), "x")
	writeLocal(t, filepath.Join(home, "ok.txt"), "ok")

	err := svc.UploadPaths(sid, []string{filepath.Join(outside, "x.txt")})
	if err == nil {
		t.Fatal("upload path outside home must be rejected")
	}
	if !errors.Is(err, localpathguard.ErrOutsideHome) {
		t.Fatalf("error = %v, want the outside-home guard error", err)
	}
	// Nothing was uploaded.
	if _, err := os.Stat(filepath.Join(root, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaped upload created a remote file")
	}

	// A directory in the batch is skipped, the valid file still uploads.
	dirInHome := filepath.Join(home, "adir")
	if err := os.MkdirAll(dirInHome, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := svc.UploadPaths(sid, []string{dirInHome, filepath.Join(home, "ok.txt")}); err != nil {
		t.Fatalf("UploadPaths with a directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "ok.txt")); err != nil {
		t.Fatalf("valid file not uploaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "adir")); !os.IsNotExist(err) {
		t.Fatalf("directory must not be uploaded")
	}
}

// TestUploadDirectHomeEscapeRejected: the public Upload entry must enforce
// the home boundary itself, not rely on UploadPaths doing it — a caller that
// passes a path outside home directly must be refused.
func TestUploadDirectHomeEscapeRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "x.txt")
	writeLocal(t, outsideFile, "x")

	err := svc.Upload(sid, outsideFile)
	if err == nil {
		t.Fatal("direct Upload of a path outside home must be rejected")
	}
	if !errors.Is(err, localpathguard.ErrOutsideHome) {
		t.Fatalf("error = %v, want the outside-home guard error", err)
	}
	if _, err := os.Stat(filepath.Join(root, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaped upload created a remote file")
	}
}

// TestUploadDirectSymlinkEscapeRejected: a symlink inside home that resolves
// outside home must be rejected by the direct Upload entry.
func TestUploadDirectSymlinkEscapeRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	outside := t.TempDir()
	victim := filepath.Join(outside, "secret.txt")
	writeLocal(t, victim, "x")
	link := filepath.Join(home, "escape.txt")
	makeLocalSymlink(t, victim, link)

	err := svc.Upload(sid, link)
	if err == nil {
		t.Fatal("direct Upload through a symlink escaping home must be rejected")
	}
	if !errors.Is(err, localpathguard.ErrOutsideHome) {
		t.Fatalf("error = %v, want the outside-home guard error", err)
	}
}

// TestUploadDirectDirectoryRejected: the direct Upload entry requires a
// regular file; a directory is refused before any transfer.
func TestUploadDirectDirectoryRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	dir := filepath.Join(home, "adir")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := svc.Upload(sid, dir); err == nil {
		t.Fatal("direct Upload of a directory must be rejected")
	}
	if _, err := os.Stat(filepath.Join(root, "adir")); !os.IsNotExist(err) {
		t.Fatalf("directory uploaded to the remote side")
	}
}

// TestDownloadHomeEscapeRejected: the local download target must stay inside
// home.
func TestDownloadHomeEscapeRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	writeLocal(t, filepath.Join(root, "data.txt"), "remote data")
	outside := t.TempDir()
	target := filepath.Join(outside, "escaped.txt")

	gotErr := svc.Download(sid, "data.txt", target)
	if gotErr == nil {
		t.Fatal("download target outside home must be rejected")
	}
	if !errors.Is(gotErr, localpathguard.ErrOutsideHome) {
		t.Fatalf("error = %v, want the outside-home guard error", gotErr)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("escaped download created a local file")
	}
}

// TestDownloadSymlinkTargetRejected: a download target that is a symlink
// pointing outside home is rejected (never written through).
func TestDownloadSymlinkTargetRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	writeLocal(t, filepath.Join(root, "data.txt"), "remote data")
	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	writeLocal(t, victim, "do not clobber")
	link := filepath.Join(home, "download-link")
	makeLocalSymlink(t, victim, link)

	if err := svc.Download(sid, "data.txt", link); err == nil {
		t.Fatal("download onto a symlink escaping home must be rejected")
	}
	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("victim lost: %v", err)
	}
	if string(got) != "do not clobber" {
		t.Fatalf("victim content = %q", got)
	}
}

// TestUploadAsRemoteName: UploadAs places the local file under the explicit
// remote name (with path segments resolved against the session cwd), and the
// basename default matches Upload.
func TestUploadAsRemoteName(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	src := filepath.Join(home, "data.bin")
	writeLocal(t, src, "payload")

	if err := svc.UploadAs(sid, src, "renamed.txt"); err != nil {
		t.Fatalf("UploadAs: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "renamed.txt"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("remote renamed file = %q (err %v), want payload", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "data.bin")); !os.IsNotExist(err) {
		t.Fatal("UploadAs must not also create the basename file")
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-upload-*"))
	if len(leftover) != 0 {
		t.Fatalf("upload temp left behind: %v", leftover)
	}

	// A remoteName with path segments resolves against the session cwd.
	if err := svc.Mkdir(sid, "sub"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := svc.UploadAs(sid, src, "sub/inner.txt"); err != nil {
		t.Fatalf("UploadAs with nested name: %v", err)
	}
	got, err = os.ReadFile(filepath.Join(root, "sub", "inner.txt"))
	if err != nil || string(got) != "payload" {
		t.Fatalf("nested remote file = %q (err %v), want payload", got, err)
	}

	// Upload (no remoteName) keeps the basename behaviour.
	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "data.bin")); err != nil {
		t.Fatalf("Upload basename file missing: %v", err)
	}
}

// TestUploadAsHomeEscapeRejected: UploadAs enforces the home boundary on the
// local source exactly like Upload.
func TestUploadAsHomeEscapeRejected(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "x.txt")
	writeLocal(t, outsideFile, "x")

	err := svc.UploadAs(sid, outsideFile, "x.txt")
	if err == nil {
		t.Fatal("UploadAs of a path outside home must be rejected")
	}
	if !errors.Is(err, localpathguard.ErrOutsideHome) {
		t.Fatalf("error = %v, want the outside-home guard error", err)
	}
	if _, err := os.Stat(filepath.Join(root, "x.txt")); !os.IsNotExist(err) {
		t.Fatalf("escaped UploadAs created a remote file")
	}
}

// TestUploadAsEmptyRemoteNameFallsBackToBasename: an empty remoteName behaves
// exactly like Upload (basename).
func TestUploadAsEmptyRemoteNameFallsBackToBasename(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	src := filepath.Join(home, "data.bin")
	writeLocal(t, src, "payload")

	if err := svc.UploadAs(sid, src, ""); err != nil {
		t.Fatalf("UploadAs with empty remoteName: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "data.bin")); err != nil {
		t.Fatalf("basename file missing after UploadAs with empty name: %v", err)
	}
}

func TestUploadAndDownloadWithContextSuccessAndProgress(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	payload := strings.Repeat("ctx-transfer-", 500)
	src := filepath.Join(home, "ctx.bin")
	writeLocal(t, src, payload)

	var upEvents []bool
	if err := svc.UploadWithContext(context.Background(), sid, "", src, func(transferred, total int64, finalizing bool) {
		if total != int64(len(payload)) {
			t.Fatalf("upload total = %d, want %d", total, len(payload))
		}
		upEvents = append(upEvents, finalizing)
	}); err != nil {
		t.Fatalf("UploadWithContext: %v", err)
	}
	if len(upEvents) < 2 || upEvents[0] || !upEvents[len(upEvents)-1] {
		t.Fatalf("upload progress finalizing sequence = %v, want [false ... true]", upEvents)
	}
	gotRemote, err := os.ReadFile(filepath.Join(root, "ctx.bin"))
	if err != nil || string(gotRemote) != payload {
		t.Fatalf("remote file mismatch: err=%v len=%d", err, len(gotRemote))
	}

	dlTarget := filepath.Join(home, "dl.bin")
	var downEvents []bool
	if err := svc.DownloadWithContext(context.Background(), sid, "ctx.bin", dlTarget, func(transferred, total int64, finalizing bool) {
		if total != int64(len(payload)) {
			t.Fatalf("download total = %d, want %d", total, len(payload))
		}
		downEvents = append(downEvents, finalizing)
	}); err != nil {
		t.Fatalf("DownloadWithContext: %v", err)
	}
	if len(downEvents) < 2 || downEvents[0] || !downEvents[len(downEvents)-1] {
		t.Fatalf("download progress finalizing sequence = %v, want [false ... true]", downEvents)
	}
	gotLocal, err := os.ReadFile(dlTarget)
	if err != nil || string(gotLocal) != payload {
		t.Fatalf("downloaded file mismatch: err=%v len=%d", err, len(gotLocal))
	}
}

type stalledStream struct {
	started chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func (s *stalledStream) signalStart() {
	s.once.Do(func() { close(s.started) })
}

func (s *stalledStream) Read(p []byte) (int, error) {
	s.signalStart()
	<-s.closed
	return 0, io.ErrClosedPipe
}

func (s *stalledStream) Write(p []byte) (int, error) {
	s.signalStart()
	<-s.closed
	return 0, io.ErrClosedPipe
}

func (s *stalledStream) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

type stalledClient struct {
	sshclient.SFTPClient
	stream *stalledStream
}

func (c *stalledClient) Create(string) (io.WriteCloser, error) { return c.stream, nil }

func (c *stalledClient) Open(string) (io.ReadCloser, error) { return c.stream, nil }

func TestUploadAndDownloadWithContextCancelUnblocksStalledStream(t *testing.T) {
	t.Run("upload", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		stream := &stalledStream{started: make(chan struct{}), closed: make(chan struct{})}
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			return &stalledClient{SFTPClient: c, stream: stream}
		})
		src := filepath.Join(home, "stall.txt")
		writeLocal(t, src, "hello")

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- svc.UploadWithContext(ctx, "s1", "", src, nil)
		}()
		<-stream.started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("UploadWithContext err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("UploadWithContext did not unblock on context cancellation")
		}
	})

	t.Run("download", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		writeLocal(t, filepath.Join(root, "stall.txt"), "hello")
		stream := &stalledStream{started: make(chan struct{}), closed: make(chan struct{})}
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			return &stalledClient{SFTPClient: c, stream: stream}
		})
		dst := filepath.Join(home, "stall.txt")

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- svc.DownloadWithContext(ctx, "s1", "stall.txt", dst, nil)
		}()
		<-stream.started
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DownloadWithContext err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DownloadWithContext did not unblock on context cancellation")
		}
		if leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*")); len(leftover) != 0 {
			t.Fatalf("download temp left behind: %v", leftover)
		}
	})
}

type closeErrReader struct {
	io.Reader
	closeErr error
}

func (r *closeErrReader) Close() error { return r.closeErr }

func TestDownloadWithContextCloseErrorAndSizeMismatch(t *testing.T) {
	t.Run("remote close error", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		writeLocal(t, filepath.Join(root, "data.txt"), "hello")
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			return &truncatedOpenClient{
				SFTPClient: c,
				openReader: func() io.ReadCloser {
					return &closeErrReader{Reader: strings.NewReader("hello"), closeErr: errors.New("close failed")}
				},
			}
		})
		dst := filepath.Join(home, "out.txt")
		if err := svc.DownloadWithContext(context.Background(), "s1", "data.txt", dst, nil); err == nil {
			t.Fatal("expected DownloadWithContext to surface remoteFile.Close() error")
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("target should not exist on close error: %v", err)
		}
		if leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*")); len(leftover) != 0 {
			t.Fatalf("download temp left behind: %v", leftover)
		}
	})

	t.Run("size mismatch cleanup", func(t *testing.T) {
		root := t.TempDir()
		home := t.TempDir()
		writeLocal(t, filepath.Join(root, "data.txt"), "hello world")
		svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
			return &truncatedOpenClient{
				SFTPClient: c,
				openReader: func() io.ReadCloser {
					return io.NopCloser(strings.NewReader("hi"))
				},
			}
		})
		dst := filepath.Join(home, "out.txt")
		if err := svc.DownloadWithContext(context.Background(), "s1", "data.txt", dst, nil); err == nil {
			t.Fatal("expected DownloadWithContext to fail on size mismatch")
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("target should not exist on size mismatch: %v", err)
		}
		if leftover, _ := filepath.Glob(filepath.Join(home, ".nodeshell-download-*")); len(leftover) != 0 {
			t.Fatalf("download temp left behind: %v", leftover)
		}
	})
}

func TestLargeFileUploadDownloadRoundtrip(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	// 2 MiB payload spans many 32 KiB SFTP packets to exercise concurrent pipeline.
	const totalBytes = 2 * 1024 * 1024
	payload := make([]byte, totalBytes)
	for i := range payload {
		payload[i] = byte(i%251 + 1)
	}
	src := filepath.Join(home, "large.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatalf("write large src: %v", err)
	}

	if err := svc.Upload(sid, src); err != nil {
		t.Fatalf("Upload large: %v", err)
	}
	dst := filepath.Join(home, "large-out.bin")
	if err := svc.Download(sid, "large.bin", dst); err != nil {
		t.Fatalf("Download large: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read downloaded large: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("large roundtrip mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestLocalSFTPAncestorReplacementCannotEscapeHome(t *testing.T) {
	for _, op := range []string{"upload", "upload-tree", "download", "download-tree"} {
		t.Run(op, func(t *testing.T) {
			root, home, outside := t.TempDir(), t.TempDir(), t.TempDir()
			// Check symlink permission before setting up testing hooks.
			makeLocalSymlink(t, outside, filepath.Join(home, "symlink-check"))
			sub := filepath.Join(home, "sub")
			if op == "upload-tree" {
				sub = filepath.Join(home, "tree", "sub")
			}
			windowsSymlinkSwap := runtime.GOOS == "windows" && op == "upload"
			if windowsSymlinkSwap {
				// Windows cannot rename a directory containing the pinned open
				// source file, so switch an in-home directory symlink instead.
				inside := filepath.Join(filepath.Dir(sub), "inside")
				writeLocal(t, filepath.Join(inside, "file"), "inside")
				makeLocalSymlink(t, inside, sub)
			} else {
				writeLocal(t, filepath.Join(sub, "file"), "inside")
			}
			writeLocal(t, filepath.Join(outside, "file"), "outside")
			writeLocal(t, filepath.Join(root, "file"), "remote")
			writeLocal(t, filepath.Join(root, "tree", "file"), "remote tree")
			var once sync.Once
			var swapErr error
			var moveBlocked bool
			swap := func(p string) {
				if strings.HasPrefix(op, "upload") && p != "." {
					return
				}
				once.Do(func() {
					if windowsSymlinkSwap {
						swapErr = os.Remove(sub)
					} else {
						swapErr = os.Rename(sub, filepath.Join(filepath.Dir(sub), "old"))
						// Only a single-file download pins sub itself during this hook.
						if runtime.GOOS == "windows" && op == "download" && errors.Is(swapErr, os.ErrPermission) {
							moveBlocked = true
							return
						}
					}
					if swapErr == nil {
						swapErr = os.Symlink(outside, sub)
					}
				})
			}
			svc, _ := newTestServiceWrapped(t, root, home, false, func(raw sshclient.SFTPClient) sshclient.SFTPClient {
				client := &localSwapClient{SFTPClient: raw}
				switch op {
				case "upload", "upload-tree":
					client.realpath = swap
				case "download":
					client.open = swap
				case "download-tree":
					client.readDir = swap
				}
				return client
			})
			var err error
			switch op {
			case "upload":
				err = svc.UploadAs("s1", filepath.Join(sub, "file"), "uploaded")
				if err == nil {
					got, err := os.ReadFile(filepath.Join(root, "uploaded"))
					if err != nil || string(got) != "inside" {
						t.Fatalf("uploaded through replaced path: %q %v", got, err)
					}
				}
			case "upload-tree":
				_, err = svc.UploadPathTree(context.Background(), "s1", filepath.Dir(sub), "uploaded-tree")
			case "download":
				err = svc.Download("s1", "file", filepath.Join(sub, "file"))
			case "download-tree":
				_, err = svc.DownloadPathTree(context.Background(), "s1", "tree", filepath.Join(sub, "target"))
			}
			if moveBlocked {
				// The OS prevented replacement. Verify the original target was
				// updated and the lock was released when the transfer finished.
				got, readErr := os.ReadFile(filepath.Join(sub, "file"))
				if err != nil || readErr != nil || string(got) != "remote" {
					t.Fatalf("pinned download = %q, %v, %v", got, readErr, err)
				}
				if err := os.Rename(sub, filepath.Join(home, "old")); err != nil {
					t.Fatalf("rename after download: %v", err)
				}
			} else {
				if swapErr != nil {
					t.Fatal(swapErr)
				}
				if info, err := os.Lstat(sub); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("test hook did not replace ancestor: %v", err)
				}
				if op != "upload" && (err == nil || strings.Contains(err.Error(), outside)) {
					t.Fatalf("transfer accepted replacement or leaked the path: %v", err)
				}
				if op == "upload-tree" {
					if _, err := os.Stat(filepath.Join(root, "uploaded-tree", "sub", "file")); !os.IsNotExist(err) {
						t.Fatalf("out-of-home tree file published: %v", err)
					}
				}
			}
			victim, readErr := os.ReadFile(filepath.Join(outside, "file"))
			entries, dirErr := os.ReadDir(outside)
			if readErr != nil || dirErr != nil || len(entries) != 1 || string(victim) != "outside" {
				t.Fatalf("escaped transfer: %q %v %v %v", victim, entries, readErr, dirErr)
			}
		})
	}
}

type localSwapClient struct {
	sshclient.SFTPClient
	realpath func(string)
	readDir  func(string)
	open     func(string)
}

func (c *localSwapClient) RealPath(p string) (string, error) {
	if c.realpath != nil {
		c.realpath(p)
	}
	return c.SFTPClient.RealPath(p)
}

func (c *localSwapClient) ReadDir(p string) ([]os.FileInfo, error) {
	if c.readDir != nil {
		c.readDir(p)
	}
	return c.SFTPClient.ReadDir(p)
}

func (c *localSwapClient) Open(p string) (io.ReadCloser, error) {
	if c.open != nil {
		c.open(p)
	}
	return c.SFTPClient.Open(p)
}
