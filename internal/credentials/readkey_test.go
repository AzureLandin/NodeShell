package credentials

import (
	"nodeshell/internal/localpathguard"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestReadPrivateKeyInsideHome(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".ssh", "id_rsa"), "PRIVATE KEY CONTENT")
	got, err := ReadPrivateKeyFile(filepath.Join(home, ".ssh", "id_rsa"), home)
	if err != nil {
		t.Fatalf("ReadPrivateKeyFile: %v", err)
	}
	if got != "PRIVATE KEY CONTENT" {
		t.Fatalf("content = %q", got)
	}
}

func TestReadPrivateKeyRelativePathRejected(t *testing.T) {
	// Relative paths resolve against the process working directory (same as
	// Electron's path.resolve) — never against home — so a relative path that
	// escapes the boundary is rejected outright.
	home := t.TempDir()
	if _, err := ReadPrivateKeyFile("keys/id_ed25519", home); err == nil {
		t.Fatal("relative path resolving outside home must be rejected")
	}
}

func TestReadPrivateKeyOutsideHomeRejected(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "key"), "SECRET")
	_, err := ReadPrivateKeyFile(filepath.Join(outside, "key"), home)
	if err == nil {
		t.Fatal("path outside home must be rejected")
	}
	if err.Error() != ErrPathOutsideHome.Error() {
		t.Fatalf("error = %q, want the outside-home message", err.Error())
	}
}

func TestReadPrivateKeySymlinkEscapeRejected(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	writeFile(t, filepath.Join(outside, "target-key"), "SECRET OUTSIDE")
	link := filepath.Join(home, "escaped-key")
	if err := os.Symlink(filepath.Join(outside, "target-key"), link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable (no privilege): %v", err)
		}
		t.Fatalf("symlink: %v", err)
	}
	_, err := ReadPrivateKeyFile(link, home)
	if err == nil {
		t.Fatal("symlink escaping home must be rejected")
	}
	if err.Error() != ErrPathOutsideHome.Error() {
		t.Fatalf("error = %q, want the outside-home message", err.Error())
	}
}

func TestReadPrivateKeySymlinkInsideHomeAllowed(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "real-key"), "CONTENT")
	link := filepath.Join(home, "alias-key")
	if err := os.Symlink(filepath.Join(home, "real-key"), link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable (no privilege): %v", err)
		}
		t.Fatalf("symlink: %v", err)
	}
	got, err := ReadPrivateKeyFile(link, home)
	if err != nil {
		t.Fatalf("symlink staying inside home must be allowed: %v", err)
	}
	if got != "CONTENT" {
		t.Fatalf("content = %q", got)
	}
}

func TestReadPrivateKeyMissingFileErrors(t *testing.T) {
	home := t.TempDir()
	_, err := ReadPrivateKeyFile(filepath.Join(home, "no-such-key"), home)
	if err == nil {
		t.Fatal("missing file must error")
	}
}

func TestReadPrivateKeyEmptyPathErrors(t *testing.T) {
	home := t.TempDir()
	if _, err := ReadPrivateKeyFile("", home); err == nil {
		t.Fatal("empty path must error")
	}
}

func TestReadPrivateKeyEmptyHomeRejects(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "key"), "CONTENT")
	if _, err := ReadPrivateKeyFile(filepath.Join(home, "key"), ""); err == nil {
		t.Fatal("empty home must reject every path (never an open boundary)")
	}
}

func TestNewHomeReaderSeam(t *testing.T) {
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "key"), "SEAM")
	reader := NewHomeReader(home)
	got, err := reader(filepath.Join(home, "key"))
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	if got != "SEAM" {
		t.Fatalf("content = %q", got)
	}
}

func TestReadPrivateKeyUsesPinnedFileAfterAncestorSwap(t *testing.T) {
	home, outside := t.TempDir(), t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	source := filepath.Join(sshDir, "key")
	if runtime.GOOS == "windows" {
		// Windows refuses to rename a directory containing the pinned open
		// file, so point the ancestor path at an in-home directory through a
		// symlink and switch that link instead of moving the directory.
		writeFile(t, filepath.Join(home, "real-ssh", "key"), "verified inside key")
		if err := os.Symlink("real-ssh", sshDir); err != nil {
			t.Skipf("directory symlink unavailable: %v", err)
		}
	} else {
		writeFile(t, source, "verified inside key")
	}
	writeFile(t, filepath.Join(outside, "key"), "outside secret")
	got, err := readPrivateKeyFile(source, home, func(p, h string) (*os.File, string, os.FileInfo, error) {
		f, name, info, err := localpathguard.OpenExisting(p, h)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		if runtime.GOOS == "windows" {
			if err := os.Remove(sshDir); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Rename(sshDir, filepath.Join(home, "old")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, sshDir); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		return f, name, info, nil
	})
	if err != nil || got != "verified inside key" {
		t.Fatalf("read %q via changed pathname: %v", got, err)
	}
	if _, err := ReadPrivateKeyFile(source, home); err == nil || err.Error() != ErrPathOutsideHome.Error() {
		t.Fatalf("follow-up read: %v", err)
	}
}
