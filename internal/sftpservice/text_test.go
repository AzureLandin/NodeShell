package sftpservice

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sshclient"
)

// TestWriteTextReadTextRoundtrip writes text through WriteText, verifies the
// remote file byte-for-byte and that no temp remains, then reads it back with
// ReadText and checks the content plus the resolved POSIX-absolute path.
func TestWriteTextReadTextRoundtrip(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	content := "hello sftp\nsecond line\n"
	if _, err := svc.WriteText(sid, "notes.txt", content, 1<<20); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	gotRemote, err := os.ReadFile(filepath.Join(root, "notes.txt"))
	if err != nil {
		t.Fatalf("read remote: %v", err)
	}
	if string(gotRemote) != content {
		t.Fatalf("remote content = %q, want %q", gotRemote, content)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
	if len(leftover) != 0 {
		t.Fatalf("write temp files left behind: %v", leftover)
	}

	resolved, got, err := svc.ReadText(sid, "notes.txt", 1<<20)
	if err != nil {
		t.Fatalf("ReadText: %v", err)
	}
	if got != content {
		t.Fatalf("ReadText content = %q, want %q", got, content)
	}
	if !strings.HasPrefix(resolved, "/") || !strings.HasSuffix(resolved, "/notes.txt") {
		t.Fatalf("ReadText resolved path = %q, want a POSIX-absolute path ending /notes.txt", resolved)
	}
}

// TestReadTextCapExactAndOver: a file of exactly maxBytes reads back in full;
// one byte more is rejected by the Stat size check before any data is read,
// with a coded UNKNOWN error that never names the remote path.
func TestReadTextCapExactAndOver(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"
	const cap = 32

	exact := strings.Repeat("x", cap)
	writeLocal(t, filepath.Join(root, "exact.txt"), exact)
	if _, got, err := svc.ReadText(sid, "exact.txt", cap); err != nil || got != exact {
		t.Fatalf("ReadText(exact cap) = (_, %d bytes, %v), want the full %d bytes", len(got), err, cap)
	}

	writeLocal(t, filepath.Join(root, "over.txt"), strings.Repeat("x", cap+1))
	err := func() error {
		_, _, err := svc.ReadText(sid, "over.txt", cap)
		return err
	}()
	if err == nil {
		t.Fatal("ReadText of a file over the cap must be rejected")
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != apperror.Unknown {
		t.Fatalf("ReadText error = %v, want a coded UNKNOWN error", err)
	}
	if msg := err.Error(); strings.Contains(msg, "over.txt") {
		t.Fatalf("ReadText error %q leaks the remote path", msg)
	}
}

// TestReadTextNonPositiveCapRejected: maxBytes <= 0 is refused outright.
func TestReadTextNonPositiveCapRejected(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"
	writeLocal(t, filepath.Join(root, "f.txt"), "data")

	for _, cap := range []int64{0, -1} {
		if _, _, err := svc.ReadText(sid, "f.txt", cap); err == nil {
			t.Fatalf("ReadText with maxBytes=%d must be rejected", cap)
		}
	}
}

// TestReadTextMaxInt64CapRejected: maxBytes == math.MaxInt64 is a meaningless
// cap — the stream-copy sentinel (maxBytes+1) would overflow to a negative
// count and io.CopyN would stop at once, silently returning empty content for
// any real file. It is refused up front (before any session or network
// action) with a coded UNKNOWN error that never names the remote path, and
// the remote file is never opened.
func TestReadTextMaxInt64CapRejected(t *testing.T) {
	root := t.TempDir()
	opened := 0
	svc, _ := newTestServiceWrapped(t, root, t.TempDir(), false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &openCountingClient{SFTPClient: c, opens: &opened}
	})
	const sid = "s1"
	writeLocal(t, filepath.Join(root, "f.txt"), "small content")

	_, got, err := svc.ReadText(sid, "f.txt", math.MaxInt64)
	if err == nil {
		t.Fatalf("ReadText with maxBytes=math.MaxInt64 must be rejected, got success with content %q", got)
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != apperror.Unknown {
		t.Fatalf("ReadText error = %v, want a coded UNKNOWN error", err)
	}
	if msg := err.Error(); strings.Contains(msg, "f.txt") {
		t.Fatalf("ReadText error %q leaks the remote path", msg)
	}
	if opened != 0 {
		t.Fatalf("ReadText opened the remote file %d time(s), want 0", opened)
	}
}

// TestReadTextDirectoryRejected: a directory target is refused before any
// data is read.
func TestReadTextDirectoryRejected(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if err := svc.Mkdir(sid, "adir"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, _, err := svc.ReadText(sid, "adir", 1<<20); err == nil {
		t.Fatal("ReadText of a directory must be rejected")
	}
}

// TestReadTextStreamGrowsPastCapRejected: when Stat under-reports the size
// (TOCTOU growth) or the stream itself delivers more than the cap, the
// streaming hard cap must reject instead of returning oversized content.
func TestReadTextStreamGrowsPastCapRejected(t *testing.T) {
	cases := []struct {
		name string
		seed string
		wrap func(sshclient.SFTPClient) sshclient.SFTPClient
	}{
		{
			name: "stat-undersizes",
			seed: strings.Repeat("x", 48), // real content > cap
			wrap: func(c sshclient.SFTPClient) sshclient.SFTPClient {
				return &lyingStatClient{SFTPClient: c, statSize: 4}
			},
		},
		{
			name: "stream-grows",
			seed: strings.Repeat("x", 16), // real content fits, stream lies
			wrap: func(c sshclient.SFTPClient) sshclient.SFTPClient {
				return &truncatedOpenClient{SFTPClient: c, openReader: func() io.ReadCloser {
					return io.NopCloser(strings.NewReader(strings.Repeat("x", 40)))
				}}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			home := t.TempDir()
			const cap = 32
			writeLocal(t, filepath.Join(root, "data.txt"), c.seed)
			svc, _ := newTestServiceWrapped(t, root, home, false, c.wrap)
			const sid = "s1"
			if _, _, err := svc.ReadText(sid, "data.txt", cap); err == nil {
				t.Fatal("ReadText must reject a stream that exceeds the cap")
			}
		})
	}
}

// TestReadTextInvalidUTF8Preserved: invalid UTF-8 bytes come back verbatim in
// the Go string (JSON marshal downstream replaces them with U+FFFD, matching
// Buffer.toString("utf8") in the Electron tool).
func TestReadTextInvalidUTF8Preserved(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	raw := []byte{0xff, 0xfe, 'a', 0xc3, 0x28, 'b'}
	if err := os.WriteFile(filepath.Join(root, "bad.txt"), raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	_, got, err := svc.ReadText(sid, "bad.txt", 1<<20)
	if err != nil {
		t.Fatalf("ReadText: %v", err)
	}
	if !bytes.Equal([]byte(got), raw) {
		t.Fatalf("ReadText content = %x, want the raw bytes %x", []byte(got), raw)
	}
}

// TestReadTextFollowsSymlink: reading through a symlink returns the target's
// content (RealPath + Stat/Open follow links, matching the Electron
// resolveExistingPath; the pkg/sftp test server's realpath does not itself
// resolve links, so only the content is pinned).
func TestReadTextFollowsSymlink(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	writeLocal(t, filepath.Join(root, "real.txt"), "target content")
	makeLocalSymlink(t, filepath.Join(root, "real.txt"), filepath.Join(root, "link.txt"))
	resolved, got, err := svc.ReadText(sid, "link.txt", 1<<20)
	if err != nil {
		t.Fatalf("ReadText via symlink: %v", err)
	}
	if got != "target content" {
		t.Fatalf("content = %q, want the symlink target content", got)
	}
	if !strings.HasPrefix(resolved, "/") {
		t.Fatalf("resolved path = %q, want POSIX-absolute", resolved)
	}
}

// TestWriteTextCapUTF8Bytes: the cap counts UTF-8 bytes, not runes. Content
// whose byte length equals maxBytes writes; one extra byte is rejected before
// anything is transferred, an existing target is left untouched and no temp
// remains.
func TestWriteTextCapUTF8Bytes(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"
	const cap = 10

	exact := strings.Repeat("é", 5) // 10 UTF-8 bytes
	if _, err := svc.WriteText(sid, "exact.txt", exact, cap); err != nil {
		t.Fatalf("WriteText(exact byte cap): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "exact.txt"))
	if err != nil || string(got) != exact {
		t.Fatalf("exact-cap content = %q (err %v), want %q", got, err, exact)
	}

	// A target that would have been replaced survives the rejected write.
	writeLocal(t, filepath.Join(root, "keep.txt"), "old content")
	over := strings.Repeat("é", 5) + "a" // 11 UTF-8 bytes, one over the cap
	if _, err := svc.WriteText(sid, "keep.txt", over, cap); err == nil {
		t.Fatal("WriteText over the byte cap must be rejected")
	}
	kept, err := os.ReadFile(filepath.Join(root, "keep.txt"))
	if err != nil || string(kept) != "old content" {
		t.Fatalf("kept target = %q (err %v), want the untouched old content", kept, err)
	}
	if _, err := os.Stat(filepath.Join(root, "exact.txt")); err != nil {
		t.Fatalf("exact-cap write lost after the rejected write: %v", err)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
	if len(leftover) != 0 {
		t.Fatalf("write temp left behind: %v", leftover)
	}
}

// TestWriteTextNonPositiveCapRejected: maxBytes <= 0 is refused outright.
func TestWriteTextNonPositiveCapRejected(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	for _, cap := range []int64{0, -1} {
		if _, err := svc.WriteText(sid, "f.txt", "data", cap); err == nil {
			t.Fatalf("WriteText with maxBytes=%d must be rejected", cap)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "f.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected write created the target: %v", err)
	}
}

// TestWriteTextZeroLengthContent: the cap only bounds content, so an empty
// payload is a valid write that leaves a zero-byte remote file and no temp.
// Coverage for the existing contract, not a new behaviour.
func TestWriteTextZeroLengthContent(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if _, err := svc.WriteText(sid, "empty.txt", "", 1<<20); err != nil {
		t.Fatalf("WriteText(empty content): %v", err)
	}
	fi, err := os.Stat(filepath.Join(root, "empty.txt"))
	if err != nil {
		t.Fatalf("stat remote: %v", err)
	}
	if fi.Size() != 0 {
		t.Fatalf("remote size = %d, want 0", fi.Size())
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
	if len(leftover) != 0 {
		t.Fatalf("write temp left behind: %v", leftover)
	}
}

// TestWriteTextOverwritePreservesMode: overwriting an existing remote target
// keeps its permissions on the new content (the temp is chmod'd to the old
// mode before the commit rename). Asserted only where the OS honours mode
// bits.
func TestWriteTextOverwritePreservesMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o755} {
		t.Run(fmt.Sprintf("mode-%o", mode), func(t *testing.T) {
			root := t.TempDir()
			svc, _ := newTestService(t, root, t.TempDir(), false)
			const sid = "s1"

			remotePath := filepath.Join(root, "data.txt")
			if err := os.WriteFile(remotePath, []byte("old content"), mode); err != nil {
				t.Fatalf("seed remote target: %v", err)
			}
			seeded, err := os.Stat(remotePath)
			if err != nil {
				t.Fatalf("stat seeded target: %v", err)
			}
			if _, err := svc.WriteText(sid, "data.txt", "new content", 1<<20); err != nil {
				t.Fatalf("WriteText overwrite: %v", err)
			}
			got, err := os.ReadFile(remotePath)
			if err != nil || string(got) != "new content" {
				t.Fatalf("remote content = %q (err %v), want the new content", got, err)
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
			leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
			if len(leftover) != 0 {
				t.Fatalf("write temp left behind: %v", leftover)
			}
		})
	}
}

// TestWriteTextFreshTargetSafeMode: a brand-new target never ends up with
// broadened permissions — it keeps the server's umask-constrained create
// default (never wider than 0644, owner-readable). Asserted only where the OS
// honours mode bits.
func TestWriteTextFreshTargetSafeMode(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if _, err := svc.WriteText(sid, "fresh.txt", "content", 1<<20); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(root, "fresh.txt"))
		if err != nil {
			t.Fatalf("stat fresh target: %v", err)
		}
		perm := fi.Mode().Perm()
		if perm&^0o644 != 0 || perm&0o400 == 0 {
			t.Fatalf("fresh target mode = %o, want a safe default (owner-readable, no wider than 0644)", perm)
		}
	}
}

// TestWriteTextToReadOnlyServerKeepsOldTarget: a server that refuses the write
// must leave the previous target intact, create nothing and clean the temp.
func TestWriteTextToReadOnlyServerKeepsOldTarget(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), true)
	const sid = "s1"

	writeLocal(t, filepath.Join(root, "keep.txt"), "previous")
	if _, err := svc.WriteText(sid, "keep.txt", "new", 1<<20); err == nil {
		t.Fatal("write to a read-only server must fail")
	}
	got, err := os.ReadFile(filepath.Join(root, "keep.txt"))
	if err != nil || string(got) != "previous" {
		t.Fatalf("target content = %q (err %v), want the untouched previous", got, err)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
	if len(leftover) != 0 {
		t.Fatalf("write temp left behind: %v", leftover)
	}
}

// TestWriteTextCommitFailureKeepsOldTarget forces the no-posix-rename fallback
// and fails the temp->target commit rename after the old target was moved
// aside: the write must error, the previous target must be rolled back, and
// neither the temp nor the backup may remain.
func TestWriteTextCommitFailureKeepsOldTarget(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	writeLocal(t, filepath.Join(root, "keep.txt"), "previous")
	svc, _ := newTestServiceWrapped(t, root, home, false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		var commits int
		return &specRenameClient{
			SFTPClient: c,
			noPosix:    true,
			renameFail: func(oldpath, _ string) bool {
				if !strings.HasPrefix(path.Base(oldpath), ".nodeshell-write-") {
					return false
				}
				commits++
				return commits == 1
			},
		}
	})
	const sid = "s1"

	_, err := svc.WriteText(sid, "keep.txt", "new content", 1<<20)
	if err == nil {
		t.Fatal("write with a failing commit must error")
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != apperror.Unknown {
		t.Fatalf("error = %v, want a coded UNKNOWN error", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "keep.txt"))
	if err != nil || string(got) != "previous" {
		t.Fatalf("target content = %q (err %v), want the rolled-back previous", got, err)
	}
	leftover, _ := filepath.Glob(filepath.Join(root, ".nodeshell-write-*"))
	if len(leftover) != 0 {
		t.Fatalf("write temp left behind: %v", leftover)
	}
	backups, _ := filepath.Glob(filepath.Join(root, ".nodeshell-backup-*"))
	if len(backups) != 0 {
		t.Fatalf("write backup left behind: %v", backups)
	}
}

// TestReadWriteTextPosixPathSemantics: a relative path resolves under the
// session's current remote directory; an absolute path is used verbatim,
// never re-joined under cwd a second time.
func TestReadWriteTextPosixPathSemantics(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if err := svc.Mkdir(sid, "sub"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := svc.WriteText(sid, "sub/notes.txt", "relative write", 1<<20); err != nil {
		t.Fatalf("WriteText relative: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "sub", "notes.txt")); err != nil {
		t.Fatalf("relative write landed outside cwd: %v", err)
	}

	cwd, err := svc.Cwd(sid)
	if err != nil {
		t.Fatalf("Cwd: %v", err)
	}
	// The absolute form of the same file is the POSIX join of cwd and the
	// relative name; it must resolve verbatim.
	abs := JoinRemote(cwd, "sub/notes.txt")
	absPath, got, err := svc.ReadText(sid, abs, 1<<20)
	if err != nil {
		t.Fatalf("ReadText absolute: %v", err)
	}
	if got != "relative write" {
		t.Fatalf("absolute read content = %q, want %q", got, "relative write")
	}
	if absPath != abs {
		t.Fatalf("resolved path = %q, want %q", absPath, abs)
	}

	relPath, got, err := svc.ReadText(sid, "sub/notes.txt", 1<<20)
	if err != nil {
		t.Fatalf("ReadText relative: %v", err)
	}
	if got != "relative write" || relPath != abs {
		t.Fatalf("relative read = (%q, %q), want (%q, %q)", relPath, got, abs, "relative write")
	}

	absWrite := JoinRemote(cwd, "sub/abs.txt")
	if _, err := svc.WriteText(sid, absWrite, "absolute write", 1<<20); err != nil {
		t.Fatalf("WriteText absolute: %v", err)
	}
	gotAbs, err := os.ReadFile(filepath.Join(root, "sub", "abs.txt"))
	if err != nil || string(gotAbs) != "absolute write" {
		t.Fatalf("absolute write landed elsewhere: %q (err %v)", gotAbs, err)
	}
}

func TestReadTextRangePagingAndFallbacks(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	writeLocal(t, filepath.Join(root, "doc.txt"), "0123456789")

	// Page 1: [0, 4)
	p1, err := svc.ReadTextRange(sid, "doc.txt", 0, 4)
	if err != nil {
		t.Fatalf("ReadTextRange p1: %v", err)
	}
	if p1.Content != "0123" || p1.Offset != 0 || p1.End != 4 || p1.TotalSize != 10 || p1.EOF || p1.NextOffset == nil || *p1.NextOffset != 4 {
		t.Fatalf("p1 = %+v", p1)
	}

	// Page 2: [4, 10) exact end
	p2, err := svc.ReadTextRange(sid, "doc.txt", *p1.NextOffset, 6)
	if err != nil {
		t.Fatalf("ReadTextRange p2: %v", err)
	}
	if p2.Content != "456789" || p2.Offset != 4 || p2.End != 10 || !p2.EOF || p2.NextOffset != nil {
		t.Fatalf("p2 = %+v", p2)
	}

	// Offset past EOF clamps to totalSize and returns empty + EOF.
	p3, err := svc.ReadTextRange(sid, "doc.txt", 99, 10)
	if err != nil {
		t.Fatalf("ReadTextRange p3: %v", err)
	}
	if p3.Content != "" || p3.Offset != 10 || p3.End != 10 || !p3.EOF || p3.NextOffset != nil {
		t.Fatalf("p3 = %+v", p3)
	}

	// Invalid offset/length and directory target.
	if _, err := svc.ReadTextRange(sid, "doc.txt", -1, 4); err == nil {
		t.Fatal("negative offset must fail")
	}
	if _, err := svc.ReadTextRange(sid, "doc.txt", 0, 0); err == nil {
		t.Fatal("zero length must fail")
	}
	if err := svc.Mkdir(sid, "sub"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if _, err := svc.ReadTextRange(sid, "sub", 0, 10); err == nil {
		t.Fatal("directory target must fail")
	}

	// Fallback reader without Seek or ReaderAt (uses io.CopyN discard).
	svcFallback, _ := newTestServiceWrapped(t, root, t.TempDir(), false, func(c sshclient.SFTPClient) sshclient.SFTPClient {
		return &truncatedOpenClient{
			SFTPClient: c,
			openReader: func() io.ReadCloser {
				return io.NopCloser(strings.NewReader("0123456789"))
			},
		}
	})
	pf, err := svcFallback.ReadTextRange(sid, "doc.txt", 3, 4)
	if err != nil {
		t.Fatalf("ReadTextRange fallback: %v", err)
	}
	if pf.Content != "3456" || pf.Offset != 3 || pf.End != 7 || pf.EOF {
		t.Fatalf("fallback result = %+v", pf)
	}
}

func TestReadTextRangeUTF8PageCutAndBinaryRejection(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	// Valid multi-byte UTF-8 text (each Chinese rune is 3 bytes).
	utf8Text := strings.Repeat("你好世界", 20)
	writeLocal(t, filepath.Join(root, "utf8.txt"), utf8Text)
	// Slice starting and ending mid-rune: offset=1, length=20.
	res, err := svc.ReadTextRange(sid, "utf8.txt", 1, 20)
	if err != nil {
		t.Fatalf("ReadTextRange mid-rune UTF-8 cut must not be rejected as binary: %v", err)
	}
	if len(res.Content) != 20 || res.EOF {
		t.Fatalf("res = %+v", res)
	}

	// NUL byte triggers binary rejection.
	if err := os.WriteFile(filepath.Join(root, "nul.bin"), []byte("hello\x00world"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReadTextRange(sid, "nul.bin", 0, 100)
	if err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("nul.bin err = %v, want binary rejection", err)
	}

	// >5% invalid UTF-8 without NUL triggers binary rejection.
	badBytes := bytes.Repeat([]byte{0xff, 0xfe, 0x80, 0x81}, 10)
	if err := os.WriteFile(filepath.Join(root, "bad.bin"), badBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = svc.ReadTextRange(sid, "bad.bin", 0, 100)
	if err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("bad.bin err = %v, want binary rejection", err)
	}
}

func TestWriteTextWithOptionsAppendAndMode(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	execMode := os.FileMode(0o755)
	if _, err := svc.WriteTextWithOptions(sid, "script.sh", "#!/bin/sh\n", 1<<20, WriteTextOptions{Mode: &execMode}); err != nil {
		t.Fatalf("WriteTextWithOptions create with mode: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(root, "script.sh"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("created mode = %o, want 755", fi.Mode().Perm())
		}
	}

	// Append twice: creates if missing, then appends.
	logMode := os.FileMode(0o640)
	if _, err := svc.WriteTextWithOptions(sid, "app.log", "line1\n", 1<<20, WriteTextOptions{Append: true, Mode: &logMode}); err != nil {
		t.Fatalf("WriteTextWithOptions append create: %v", err)
	}
	if _, err := svc.WriteTextWithOptions(sid, "app.log", "line2\n", 1<<20, WriteTextOptions{Append: true}); err != nil {
		t.Fatalf("WriteTextWithOptions append second: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "app.log"))
	if err != nil || string(got) != "line1\nline2\n" {
		t.Fatalf("appended content = %q (err=%v)", got, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(root, "app.log"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o640 {
			t.Fatalf("append-created mode = %o, want 640", fi.Mode().Perm())
		}
	}

	// Append to directory rejected; out-of-range mode rejected.
	if err := svc.Mkdir(sid, "adir"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.WriteTextWithOptions(sid, "adir", "x", 1<<20, WriteTextOptions{Append: true}); err == nil {
		t.Fatal("append to directory must fail")
	}
	badMode := os.FileMode(0o10000)
	if _, err := svc.WriteTextWithOptions(sid, "bad.txt", "x", 1<<20, WriteTextOptions{Mode: &badMode}); err == nil {
		t.Fatal("mode > 07777 must fail")
	}
}

func TestReadTextRangeReassemblesAcrossUTF8Boundaries(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const text = "aé界🙂zaé界🙂z"
	writeLocal(t, filepath.Join(root, "utf8.txt"), text)
	for width := int64(4); width <= 10; width++ {
		var output strings.Builder
		for offset := int64(0); ; {
			page, err := svc.ReadTextRange("s1", "utf8.txt", offset, width)
			if err != nil || !utf8.ValidString(page.Content) || page.Offset != offset || page.End != offset+int64(len(page.Content)) {
				t.Fatalf("width %d offset %d: page %+v, error %v", width, offset, page, err)
			}
			output.WriteString(page.Content)
			if page.EOF {
				break
			}
			if page.NextOffset == nil || *page.NextOffset != page.End || page.End <= offset {
				t.Fatalf("page did not advance: %+v", page)
			}
			offset = *page.NextOffset
		}
		if output.String() != text {
			t.Fatalf("width %d: got %q, want %q", width, output.String(), text)
		}
	}
	for width := int64(1); width <= 3; width++ {
		if page, err := svc.ReadTextRange("s1", "utf8.txt", 6, width); err == nil || !strings.Contains(err.Error(), "too small") || page.NextOffset != nil {
			t.Fatalf("tiny width %d: page %+v, error %v", width, page, err)
		}
	}
}
