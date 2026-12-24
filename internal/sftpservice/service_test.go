package sftpservice

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshclient"
	"nodeshell/internal/sshtest"
)

// recordSink records emitted progress events.
type recordSink struct {
	mu     sync.Mutex
	events []ProgressEvent
}

func (s *recordSink) Emit(_ string, payload any) {
	s.mu.Lock()
	s.events = append(s.events, payload.(ProgressEvent))
	s.mu.Unlock()
}

func (s *recordSink) all() []ProgressEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ProgressEvent(nil), s.events...)
}

// newTestService connects a real SSH session to an SFTP-enabled test server
// rooted at root and wires a Service over it. home is the local-path
// boundary; sink records progress events.
func newTestService(t testing.TB, root, home string, readOnly bool) (*Service, *recordSink) {
	t.Helper()
	return newTestServiceWrapped(t, root, home, readOnly, nil)
}

// newTestServiceWrapped is newTestService with a client-wrap seam: wrap, when
// non-nil, is applied to every freshly opened SFTP client (used to simulate
// a spec-compliant server, a missing extension, or a truncated download).
func newTestServiceWrapped(t testing.TB, root, home string, readOnly bool, wrap func(sshclient.SFTPClient) sshclient.SFTPClient) (*Service, *recordSink) {
	t.Helper()
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return user == "user" && pass == "secret" })
	srv.EnableSFTP(root, readOnly)
	host, port := splitAddr(t, srv.Addr)
	k := knownhosts.New(t.TempDir())
	if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember host key: %v", err)
	}
	sess, err := sshclient.Connect(context.Background(), sshclient.Options{
		Host: host, Port: port, Username: "user", AuthMethod: "password",
		Password: "secret", HostKeys: k,
	})
	if err != nil {
		t.Fatalf("ssh connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	sink := &recordSink{}
	svc := New(Deps{Opener: &wrappingOpener{sess: sess, wrap: wrap}, Sink: sink, Home: home})
	return svc, sink
}

// wrappingOpener opens SFTP clients over one real SSH session and, when wrap
// is set, applies it to each fresh client before handing it out.
type wrappingOpener struct {
	sess *sshclient.Session
	wrap func(sshclient.SFTPClient) sshclient.SFTPClient
}

func (o *wrappingOpener) NewSFTPClient(id string) (sshclient.SFTPClient, error) {
	return o.NewSFTPClientContext(context.Background(), id)
}

func (o *wrappingOpener) NewSFTPClientContext(ctx context.Context, _ string) (sshclient.SFTPClient, error) {
	c, err := o.sess.NewSFTPClientContext(ctx)
	if err != nil {
		return nil, err
	}
	if o.wrap != nil {
		return o.wrap(c), nil
	}
	return c, nil
}

// specRenameClient wraps an SFTPClient and simulates a spec-compliant SFTP v3
// server: a plain Rename whose target already exists is rejected (v3 rename
// must not overwrite), while PosixRename replaces atomically. With noPosix
// set, the posix-rename extension is reported absent so the fallback path
// runs. renameFail, when set, makes Rename fail for a matching oldpath.
type specRenameClient struct {
	sshclient.SFTPClient
	noPosix    bool
	renameFail func(oldpath, newpath string) bool
}

func (w *specRenameClient) Rename(oldpath, newpath string) error {
	if w.renameFail != nil && w.renameFail(oldpath, newpath) {
		return errors.New("simulated rename failure")
	}
	if _, err := w.SFTPClient.Lstat(newpath); err == nil {
		return errors.New("rename: target already exists")
	}
	return w.SFTPClient.Rename(oldpath, newpath)
}

func (w *specRenameClient) PosixRename(oldpath, newpath string) error {
	return w.SFTPClient.PosixRename(oldpath, newpath)
}

func (w *specRenameClient) HasExtension(name string) (string, bool) {
	if w.noPosix {
		return "", false
	}
	return w.SFTPClient.HasExtension(name)
}

// truncatedOpenClient wraps an SFTPClient and serves every Open through
// openReader, so a test can deliver fewer or more bytes than Stat reports.
type truncatedOpenClient struct {
	sshclient.SFTPClient
	openReader func() io.ReadCloser
}

func (w *truncatedOpenClient) Open(path string) (io.ReadCloser, error) {
	if w.openReader != nil {
		return w.openReader(), nil
	}
	return w.SFTPClient.Open(path)
}

// lyingStatClient wraps an SFTPClient and reports statSize for every Stat, so
// a test can simulate a server whose size report understates the real stream
// (a file that grows past the read cap after Stat — TOCTOU).
type lyingStatClient struct {
	sshclient.SFTPClient
	statSize int64
}

func (w *lyingStatClient) Stat(path string) (os.FileInfo, error) {
	fi, err := w.SFTPClient.Stat(path)
	if err != nil {
		return nil, err
	}
	return sizeInfo{FileInfo: fi, size: w.statSize}, nil
}

type sizeInfo struct {
	os.FileInfo
	size int64
}

func (s sizeInfo) Size() int64 { return s.size }

// openCountingClient wraps an SFTPClient and counts every Open, so a test can
// assert that an up-front rejection never touched the remote file.
type openCountingClient struct {
	sshclient.SFTPClient
	opens *int
}

func (w *openCountingClient) Open(path string) (io.ReadCloser, error) {
	*w.opens++
	return w.SFTPClient.Open(path)
}

// commitProbeClient wraps an SFTPClient, forces the no-posix-rename fallback
// path and records every Rename. lstatErr, when set, makes Lstat fail with
// that error for every path, so a commitUpload that wrongly falls through to
// a plain Rename is observable even when the real server would refuse it.
type commitProbeClient struct {
	sshclient.SFTPClient
	lstatErr error
	renames  []string
}

func (w *commitProbeClient) Lstat(p string) (os.FileInfo, error) {
	if w.lstatErr != nil {
		return nil, w.lstatErr
	}
	return w.SFTPClient.Lstat(p)
}

func (w *commitProbeClient) Rename(oldpath, newpath string) error {
	w.renames = append(w.renames, oldpath+" -> "+newpath)
	return w.SFTPClient.Rename(oldpath, newpath)
}

func (w *commitProbeClient) HasExtension(name string) (string, bool) { return "", false }

// permProbeClient wraps an SFTPClient and records every Chmod (with the mode
// argument), Rename and PosixRename in call order, so tests can assert that a
// commit chmods the temp with the old target's permissions before any rename.
// chmodFail, when set, makes Chmod fail with an opaque error. noPosix forces
// the no-posix-rename fallback path.
type permProbeClient struct {
	sshclient.SFTPClient
	noPosix   bool
	chmodFail bool
	mu        sync.Mutex
	calls     []string
	chmodPath string // path of the most recent Chmod call
}

func (w *permProbeClient) Chmod(p string, mode os.FileMode) error {
	w.mu.Lock()
	w.calls = append(w.calls, "chmod:"+strconv.FormatUint(uint64(mode.Perm()), 8))
	w.chmodPath = p
	w.mu.Unlock()
	if w.chmodFail {
		return errors.New("simulated chmod failure")
	}
	return w.SFTPClient.Chmod(p, mode)
}

func (w *permProbeClient) Rename(oldpath, newpath string) error {
	w.mu.Lock()
	w.calls = append(w.calls, "rename:"+oldpath+" -> "+newpath)
	w.mu.Unlock()
	return w.SFTPClient.Rename(oldpath, newpath)
}

func (w *permProbeClient) PosixRename(oldpath, newpath string) error {
	w.mu.Lock()
	w.calls = append(w.calls, "posix:"+oldpath+" -> "+newpath)
	w.mu.Unlock()
	return w.SFTPClient.PosixRename(oldpath, newpath)
}

func (w *permProbeClient) HasExtension(name string) (string, bool) {
	if w.noPosix {
		return "", false
	}
	return w.SFTPClient.HasExtension(name)
}

func (w *permProbeClient) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.calls...)
}

func splitAddr(t testing.TB, addr string) (string, int) {
	t.Helper()
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		t.Fatalf("bad addr %q", addr)
	}
	var port int
	for _, c := range addr[idx+1:] {
		port = port*10 + int(c-'0')
	}
	return addr[:idx], port
}

func remoteAbs(t *testing.T, root string) string {
	t.Helper()
	p, err := filepath.Abs(root)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	return filepath.ToSlash(p)
}

// fakeClient is a controllable SFTPClient fake for lifecycle tests.
type fakeClient struct {
	mu      sync.Mutex
	id      int
	closed  bool
	onClose func(int)
}

func (f *fakeClient) RealPath(string) (string, error) { return "/", nil }

func (f *fakeClient) ReadDir(string) ([]os.FileInfo, error) { return nil, nil }

func (f *fakeClient) Stat(string) (os.FileInfo, error) { return fakeInfo{dir: true}, nil }

func (f *fakeClient) Lstat(string) (os.FileInfo, error) { return fakeInfo{dir: true}, nil }

func (f *fakeClient) Open(string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeClient) Create(string) (io.WriteCloser, error) { return nopWriteCloser{}, nil }

func (f *fakeClient) Mkdir(string) error { return nil }

func (f *fakeClient) Remove(string) error { return nil }

func (f *fakeClient) RemoveDirectory(string) error { return nil }

func (f *fakeClient) Rename(string, string) error { return nil }

func (f *fakeClient) PosixRename(string, string) error { return nil }

func (f *fakeClient) Chmod(string, os.FileMode) error { return nil }

func (f *fakeClient) HasExtension(string) (string, bool) { return "", false }

func (f *fakeClient) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	f.closed = true
	if f.onClose != nil {
		f.onClose(f.id)
	}
	return nil
}

type fakeInfo struct{ dir bool }

func (fakeInfo) Name() string { return "f" }

func (f fakeInfo) Size() int64 { return 0 }

func (f fakeInfo) Mode() os.FileMode {
	if f.dir {
		return os.ModeDir | 0o755
	}
	return 0o644
}

func (fakeInfo) ModTime() time.Time { return time.Unix(0, 0) }

func (f fakeInfo) IsDir() bool { return f.dir }

func (fakeInfo) Sys() any { return nil }

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }

func (nopWriteCloser) Close() error { return nil }

// countingOpener hands out numbered fake clients and records open/close
// order.
type countingOpener struct {
	mu     sync.Mutex
	next   int
	open   []int
	closed []int
}

func (o *countingOpener) NewSFTPClient(string) (sshclient.SFTPClient, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.next++
	id := o.next
	o.open = append(o.open, id)
	return &fakeClient{id: id, onClose: func(n int) {
		o.mu.Lock()
		o.closed = append(o.closed, n)
		o.mu.Unlock()
	}}, nil
}

func (o *countingOpener) snapshot() (open, closed []int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]int(nil), o.open...), append([]int(nil), o.closed...)
}

// cwdClient reports a home of /home/user so Chdir can pin a different cwd.
type cwdClient struct{ *fakeClient }

func (c *cwdClient) RealPath(p string) (string, error) {
	if p == "." {
		return "/home/user", nil
	}
	return p, nil
}

type cwdOpener struct {
	mu     sync.Mutex
	next   int
	open   []int
	closed []int
}

func (o *cwdOpener) NewSFTPClient(string) (sshclient.SFTPClient, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.next++
	id := o.next
	o.open = append(o.open, id)
	base := &fakeClient{id: id, onClose: func(n int) {
		o.mu.Lock()
		o.closed = append(o.closed, n)
		o.mu.Unlock()
	}}
	return &cwdClient{fakeClient: base}, nil
}

func (o *cwdOpener) snapshot() (open, closed []int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]int(nil), o.open...), append([]int(nil), o.closed...)
}

type openerFunc func(sessionID string) (sshclient.SFTPClient, error)

func (f openerFunc) NewSFTPClient(sessionID string) (sshclient.SFTPClient, error) {
	return f(sessionID)
}

func writeLocal(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func makeLocalSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable (no privilege): %v", err)
	}
}

// lastDoneEvent returns the last emitted done=true event.
func lastDoneEvent(events []ProgressEvent) (ProgressEvent, bool) {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Done {
			return events[i], true
		}
	}
	return ProgressEvent{}, false
}

// assertChmodPrecedesCommit checks the recorded probe calls: exactly the
// upload temp was chmod'd with wantPerm, and the chmod happened before the
// first commit rename/posix call.
func assertChmodPrecedesCommit(t *testing.T, calls []string, chmodPath string, wantPerm os.FileMode) {
	t.Helper()
	chmodIdx, commitIdx := -1, -1
	for i, c := range calls {
		switch {
		case strings.HasPrefix(c, "chmod:"):
			if chmodIdx >= 0 {
				t.Fatalf("more than one chmod call: %v", calls)
			}
			chmodIdx = i
		case strings.HasPrefix(c, "rename:"), strings.HasPrefix(c, "posix:"):
			if commitIdx < 0 {
				commitIdx = i
			}
		}
	}
	if chmodIdx < 0 {
		t.Fatalf("no chmod call recorded: %v", calls)
	}
	if commitIdx < 0 {
		t.Fatalf("no commit rename recorded: %v", calls)
	}
	if chmodIdx >= commitIdx {
		t.Fatalf("chmod must precede the commit rename (calls=%v)", calls)
	}
	if got := strings.TrimPrefix(calls[chmodIdx], "chmod:"); got != strconv.FormatUint(uint64(wantPerm), 8) {
		t.Fatalf("chmod mode = %s, want %o (calls=%v)", got, wantPerm, calls)
	}
	if base := path.Base(chmodPath); !strings.HasPrefix(base, ".nodeshell-upload-") {
		t.Fatalf("chmod path %q is not the upload temp", chmodPath)
	}
}
