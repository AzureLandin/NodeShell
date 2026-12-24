package sftpservice

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"nodeshell/internal/sshclient"
)

func TestUploadAndDownloadPathTree(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	outside := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	// Build local directory tree with a nested file, an empty subdir, and a
	// symlink escaping home (must be skipped, never followed or erroring).
	srcDir := filepath.Join(home, "bundle")
	writeLocal(t, filepath.Join(srcDir, "a.txt"), "alpha")
	writeLocal(t, filepath.Join(srcDir, "sub", "b.txt"), "beta")
	if err := os.MkdirAll(filepath.Join(srcDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	writeLocal(t, secret, "nope")
	makeLocalSymlink(t, secret, filepath.Join(srcDir, "escape-link.txt"))

	upRes, err := svc.UploadPathTree(context.Background(), sid, srcDir, "remote-bundle")
	if err != nil {
		t.Fatalf("UploadPathTree: %v", err)
	}
	if !upRes.IsDirectory || upRes.FilesTransferred != 2 || upRes.Skipped != 1 {
		t.Fatalf("UploadPathTree result = %+v, want IsDirectory=true FilesTransferred=2 Skipped=1", upRes)
	}
	if got, err := os.ReadFile(filepath.Join(root, "remote-bundle", "sub", "b.txt")); err != nil || string(got) != "beta" {
		t.Fatalf("remote sub/b.txt = %q (err=%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "remote-bundle", "escape-link.txt")); !os.IsNotExist(err) {
		t.Fatalf("symlink must not be uploaded: %v", err)
	}

	// Add a remote symlink inside remote-bundle and download back to home.
	makeLocalSymlink(t, filepath.Join(root, "remote-bundle", "a.txt"), filepath.Join(root, "remote-bundle", "remote-link.txt"))
	dlDir := filepath.Join(home, "dl-bundle")
	dlRes, err := svc.DownloadPathTree(context.Background(), sid, "remote-bundle", dlDir)
	if err != nil {
		t.Fatalf("DownloadPathTree: %v", err)
	}
	if !dlRes.IsDirectory || dlRes.FilesTransferred != 2 || dlRes.Skipped != 1 {
		t.Fatalf("DownloadPathTree result = %+v, want IsDirectory=true FilesTransferred=2 Skipped=1", dlRes)
	}
	if got, err := os.ReadFile(filepath.Join(dlDir, "sub", "b.txt")); err != nil || string(got) != "beta" {
		t.Fatalf("downloaded sub/b.txt = %q (err=%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(dlDir, "remote-link.txt")); !os.IsNotExist(err) {
		t.Fatalf("remote symlink must not be downloaded: %v", err)
	}

	// Home-escape rejection on upload and download.
	if _, err := svc.UploadPathTree(context.Background(), sid, outside, "x"); err == nil {
		t.Fatal("UploadPathTree outside home must fail")
	}
	if _, err := svc.DownloadPathTree(context.Background(), sid, "remote-bundle", filepath.Join(outside, "dl")); err == nil {
		t.Fatal("DownloadPathTree outside home must fail")
	}
}

func TestPathTreeMaxFilesLimit(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	svc, _ := newTestService(t, root, home, false)
	const sid = "s1"

	manyLocal := filepath.Join(home, "many-up")
	if err := os.MkdirAll(manyLocal, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= MaxDirectoryTransferFiles; i++ {
		if err := os.WriteFile(filepath.Join(manyLocal, fmt.Sprintf("f-%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.UploadPathTree(context.Background(), sid, manyLocal, "many-remote"); err == nil {
		t.Fatal("UploadPathTree > 2000 files must fail")
	}
	if _, err := os.Stat(filepath.Join(root, "many-remote")); !os.IsNotExist(err) {
		t.Fatalf("rejected UploadPathTree created remote dir: %v", err)
	}

	manyRemote := filepath.Join(root, "many-down")
	if err := os.MkdirAll(manyRemote, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= MaxDirectoryTransferFiles; i++ {
		if err := os.WriteFile(filepath.Join(manyRemote, fmt.Sprintf("f-%04d", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	dlTarget := filepath.Join(home, "many-dl")
	if _, err := svc.DownloadPathTree(context.Background(), sid, "many-down", dlTarget); err == nil {
		t.Fatal("DownloadPathTree > 2000 files must fail")
	}
	if _, err := os.Stat(dlTarget); !os.IsNotExist(err) {
		t.Fatalf("rejected DownloadPathTree created local dir: %v", err)
	}
}

func TestDownloadPathTreeRejectsUnsafeEntryNames(t *testing.T) {
	home := t.TempDir()
	for _, bad := range []string{"a/b", `a\b`, "a\x00b"} {
		opener := openerFunc(func(string) (sshclient.SFTPClient, error) {
			return &badNameDirClient{fakeClient: &fakeClient{id: 1}, entryName: bad}, nil
		})
		svc := New(Deps{Opener: opener, Home: home})
		if _, err := svc.DownloadPathTree(context.Background(), "s1", "/rem", filepath.Join(home, "out")); err == nil {
			t.Fatalf("DownloadPathTree must reject entry name %q", bad)
		}
	}
}

func BenchmarkUploadDownloadLargeFile(b *testing.B) {
	root := b.TempDir()
	home := b.TempDir()
	svc, _ := newTestService(b, root, home, false)
	const sid = "s1"

	const fileSize = 4 << 20 // 4 MiB
	payload := bytes.Repeat([]byte("nodeshell-sftp-pipeline-bench\n"), fileSize/30+1)[:fileSize]
	src := filepath.Join(home, "payload.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		b.Fatalf("write payload: %v", err)
	}
	dst := filepath.Join(home, "downloaded.bin")

	b.ReportAllocs()
	b.SetBytes(int64(len(payload) * 2))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := svc.UploadAs(sid, src, "remote.bin"); err != nil {
			b.Fatalf("UploadAs: %v", err)
		}
		if err := svc.Download(sid, "remote.bin", dst); err != nil {
			b.Fatalf("Download: %v", err)
		}
	}
	b.StopTimer()
}
