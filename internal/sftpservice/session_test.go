package sftpservice

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"nodeshell/internal/apperror"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshclient"
	"nodeshell/internal/sshtest"
)

// TestLazyOnceReuse: several operations on one session reuse a single SFTP
// client; Dispose closes it; the next operation opens a fresh one.
func TestLazyOnceReuse(t *testing.T) {
	opener := &countingOpener{}
	svc := New(Deps{Opener: opener, Home: t.TempDir()})
	const sid = "s1"

	if _, err := svc.Cwd(sid); err != nil {
		t.Fatalf("Cwd: %v", err)
	}
	if _, err := svc.List(sid, ""); err != nil {
		t.Fatalf("List: %v", err)
	}
	if err := svc.Mkdir(sid, "x"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	open, closed := opener.snapshot()
	if len(open) != 1 || len(closed) != 0 {
		t.Fatalf("after 3 ops: open=%v closed=%v, want one client open and none closed", open, closed)
	}

	svc.Dispose(sid)
	open, closed = opener.snapshot()
	if len(closed) != 1 || closed[0] != open[0] {
		t.Fatalf("after Dispose: closed=%v want the single opened client closed", closed)
	}

	if _, err := svc.Cwd(sid); err != nil {
		t.Fatalf("Cwd after dispose: %v", err)
	}
	open2, closed2 := opener.snapshot()
	if len(open2) != 2 || len(closed2) != 1 {
		t.Fatalf("after reopen: open=%v closed=%v, want a fresh client", open2, closed2)
	}
}

// TestInterruptKeepsCwd: Interrupt closes the cached client but must not drop
// the session handle or its pinned cwd. A later Cwd/List reopens a client at
// the same directory — the GUI panel's path after an Agent cancel.
func TestInterruptKeepsCwd(t *testing.T) {
	opener := &cwdOpener{}
	svc := New(Deps{Opener: opener, Home: t.TempDir()})
	const sid = "s1"

	home, err := svc.Cwd(sid)
	if err != nil || home != "/home/user" {
		t.Fatalf("Cwd = %q (%v), want /home/user", home, err)
	}
	want, err := svc.Chdir(sid, "/var/log")
	if err != nil || want != "/var/log" {
		t.Fatalf("Chdir = %q (%v), want /var/log", want, err)
	}

	svc.Interrupt(sid)
	open, closed := opener.snapshot()
	if len(open) != 1 || len(closed) != 1 {
		t.Fatalf("after Interrupt: open=%v closed=%v, want the first client closed", open, closed)
	}

	got, err := svc.Cwd(sid)
	if err != nil || got != "/var/log" {
		t.Fatalf("Cwd after Interrupt = %q (%v), want /var/log (not remote home)", got, err)
	}
	if _, err := svc.List(sid, ""); err != nil {
		t.Fatalf("List after Interrupt: %v", err)
	}
	open2, closed2 := opener.snapshot()
	if len(open2) != 2 || len(closed2) != 1 {
		t.Fatalf("after reopen: open=%v closed=%v, want a fresh client at the kept cwd", open2, closed2)
	}
}

// TestInterruptKeepsCwdOnLiveServer: a real SFTP chdir, then Interrupt, then
// Cwd/List still see the subdirectory — the GUI panel regression.
func TestInterruptKeepsCwdOnLiveServer(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"
	if err := svc.Mkdir(sid, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	want, err := svc.Chdir(sid, "docs")
	if err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	svc.Interrupt(sid)
	got, err := svc.Cwd(sid)
	if err != nil || got != want {
		t.Fatalf("Cwd after Interrupt = %q (%v), want %q", got, err, want)
	}
	if _, err := svc.List(sid, ""); err != nil {
		t.Fatalf("List after Interrupt: %v", err)
	}
}

// TestConcurrentOpsShareOneClient: concurrent operations on one session never
// open more than one client.
func TestConcurrentOpsShareOneClient(t *testing.T) {
	opener := &countingOpener{}
	svc := New(Deps{Opener: opener, Home: t.TempDir()})
	const sid = "s1"

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.List(sid, "")
			_, _ = svc.Cwd(sid)
		}()
	}
	wg.Wait()
	open, _ := opener.snapshot()
	if len(open) != 1 {
		t.Fatalf("concurrent ops opened %d clients, want 1 (lazy once)", len(open))
	}
}

// TestDisposeAllClosesEverything: shutdown-style disposal closes every
// session client once.
func TestDisposeAllClosesEverything(t *testing.T) {
	opener := &countingOpener{}
	svc := New(Deps{Opener: opener, Home: t.TempDir()})
	for _, sid := range []string{"a", "b"} {
		if _, err := svc.Cwd(sid); err != nil {
			t.Fatalf("Cwd(%s): %v", sid, err)
		}
	}
	svc.DisposeAll()
	open, closed := opener.snapshot()
	if len(closed) != 2 {
		t.Fatalf("DisposeAll closed %d clients, want 2 (open=%v closed=%v)", len(closed), open, closed)
	}
}

// TestSessionNotFound: the opener error (SESSION_NOT_FOUND from the sessions
// manager) surfaces unchanged.
func TestSessionNotFound(t *testing.T) {
	svc := New(Deps{
		Opener: openerFunc(func(string) (sshclient.SFTPClient, error) {
			return nil, &Error{Code: "SESSION_NOT_FOUND", Message: "Session not found: nope"}
		}),
		Home: t.TempDir(),
	})
	_, err := svc.Cwd("nope")
	var coded interface{ ErrorCode() string }
	if err == nil || !errors.As(err, &coded) || coded.ErrorCode() != "SESSION_NOT_FOUND" {
		t.Fatalf("error = %v, want SESSION_NOT_FOUND", err)
	}
}

// TestWriteTextReturnsResolvedPath: WriteText returns the resolved remote
// path of the written target (realpath of the parent re-attached to the
// leaf), POSIX-absolute, so the MCP sftp_write tool can echo the true path.
func TestWriteTextReturnsResolvedPath(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	resolved, err := svc.WriteText(sid, "notes.txt", "content", 1<<20)
	if err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	if !strings.HasPrefix(resolved, "/") || !strings.HasSuffix(resolved, "/notes.txt") {
		t.Fatalf("WriteText resolved path = %q, want a POSIX-absolute path ending /notes.txt", resolved)
	}
	// The returned path must be the actual target: reading it back yields the
	// same resolved path.
	readPath, _, err := svc.ReadText(sid, "notes.txt", 1<<20)
	if err != nil {
		t.Fatalf("ReadText: %v", err)
	}
	if readPath != resolved {
		t.Fatalf("WriteText path %q != ReadText path %q", resolved, readPath)
	}
}

type blockingOpener struct {
	entered chan struct{}
	release chan struct{}
	client  sshclient.SFTPClient
}

func (o *blockingOpener) NewSFTPClient(string) (sshclient.SFTPClient, error) {
	close(o.entered)
	<-o.release
	return o.client, nil
}

type closeTrackingClient struct {
	sshclient.SFTPClient
	closed atomic.Bool
}

func (c *closeTrackingClient) Close() error {
	c.closed.Store(true)
	return c.SFTPClient.Close()
}

// Regression: Dispose() while NewSFTPClient is blocked must return immediately
// without deadlocking on ss.mu, and the late opened client must be closed.
func TestDisposeWhileOpeningDoesNotDeadlockAndClosesLateClient(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	realSvc, _ := newTestService(t, root, home, false)
	realClient, err := realSvc.opener.NewSFTPClient("s1")
	if err != nil {
		t.Fatalf("NewSFTPClient: %v", err)
	}
	tracked := &closeTrackingClient{SFTPClient: realClient}

	opener := &blockingOpener{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		client:  tracked,
	}
	svc := New(Deps{Opener: opener, Home: home})

	listErrCh := make(chan error, 1)
	go func() {
		_, err := svc.List("s1", "")
		listErrCh <- err
	}()
	<-opener.entered

	disposeDone := make(chan struct{})
	go func() {
		svc.Dispose("s1")
		close(disposeDone)
	}()

	select {
	case <-disposeDone:
	case <-time.After(time.Second):
		close(opener.release)
		t.Fatal("Dispose deadlocked while NewSFTPClient was blocked")
	}

	close(opener.release)
	if err := <-listErrCh; err == nil {
		t.Fatal("expected List to fail after Dispose")
	}
	if !tracked.closed.Load() {
		t.Fatal("late opened SFTP client was not closed after Dispose")
	}
}

type brokenOnceClient struct {
	sshclient.SFTPClient
	failReadDir atomic.Bool
	closed      atomic.Bool
}

func (c *brokenOnceClient) ReadDir(p string) ([]os.FileInfo, error) {
	if c.failReadDir.Load() {
		return nil, sftp.ErrSSHFxConnectionLost
	}
	return c.SFTPClient.ReadDir(p)
}

func (c *brokenOnceClient) Close() error {
	c.closed.Store(true)
	return c.SFTPClient.Close()
}

type swapOpener struct {
	mu      sync.Mutex
	clients []sshclient.SFTPClient
	calls   int
}

func (o *swapOpener) NewSFTPClient(string) (sshclient.SFTPClient, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	c := o.clients[o.calls]
	o.calls++
	return c, nil
}

// Regression: a broken SFTP transport error (ErrSSHFxConnectionLost) must
// invalidate the cached client so the next call reopens a fresh one.
func TestBrokenClientInvalidatedAndReopened(t *testing.T) {
	root := t.TempDir()
	home := t.TempDir()
	writeLocal(t, filepath.Join(root, "sub", "hello.txt"), "hi")
	realSvc, _ := newTestService(t, root, home, false)
	c1, err := realSvc.opener.NewSFTPClient("s1")
	if err != nil {
		t.Fatalf("NewSFTPClient 1: %v", err)
	}
	c2, err := realSvc.opener.NewSFTPClient("s1")
	if err != nil {
		t.Fatalf("NewSFTPClient 2: %v", err)
	}
	t.Cleanup(func() { _ = c2.Close() })

	broken := &brokenOnceClient{SFTPClient: c1}
	svc := New(Deps{
		Opener: &swapOpener{clients: []sshclient.SFTPClient{broken, c2}},
		Home:   home,
	})
	if _, err := svc.Chdir("s1", "sub"); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	broken.failReadDir.Store(true)
	if _, err := svc.List("s1", ""); err == nil {
		t.Fatal("expected List to fail on broken client")
	}
	if !broken.closed.Load() {
		t.Fatal("broken client was not closed upon invalidation")
	}
	entries, err := svc.List("s1", "")
	if err != nil {
		t.Fatalf("List after reopen: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "hello.txt" {
		t.Fatalf("entries after reopen = %+v, want [hello.txt]", entries)
	}
}

type errOpener struct{ err error }

func (o errOpener) NewSFTPClient(string) (sshclient.SFTPClient, error) { return nil, o.err }

// Regression: calling SFTP methods with unknown/closed session IDs must not
// leak empty Session entries in s.sessions.
func TestUnknownSessionDoesNotLeakMapEntries(t *testing.T) {
	svc := New(Deps{
		Opener: errOpener{err: errf(apperror.SessionNotFound, "Session not found")},
		Home:   t.TempDir(),
	})
	for i := 0; i < 10; i++ {
		_, _ = svc.List(fmt.Sprintf("unknown-%d", i), "")
	}
	svc.mu.Lock()
	n := len(svc.sessions)
	svc.mu.Unlock()
	if n != 0 {
		t.Fatalf("s.sessions leaked %d entries for unknown sessions", n)
	}
}

func TestSetupCancellationClosesLiveSFTPChannel(t *testing.T) {
	for _, stage := range []string{"subsystem", "version", "realpath"} {
		for _, action := range []string{"dispose", "interrupt", "disposeAll", "timeout"} {
			t.Run(stage+"/"+action, func(t *testing.T) {
				srv := sshtest.New(t)
				entered, closed := make(chan struct{}), make(chan struct{})
				srv.SetPasswordOK(func(_, pass string) bool { return pass == "secret" })
				srv.SetOnShell(func(ch ssh.Channel, requests <-chan *ssh.Request) {
					defer close(closed)
					req, ok := <-requests
					if !ok || req.Type != "subsystem" {
						return
					}
					if stage != "subsystem" {
						_ = req.Reply(true, nil)
						var init [9]byte
						if _, err := io.ReadFull(ch, init[:]); err != nil {
							return
						}
						if stage == "realpath" {
							if _, err := ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3}); err != nil {
								return
							}
							var size [4]byte
							if _, err := io.ReadFull(ch, size[:]); err != nil {
								return
							}
							n := binary.BigEndian.Uint32(size[:])
							if n == 0 || n > 1024 {
								return
							}
							packet := make([]byte, n)
							if _, err := io.ReadFull(ch, packet); err != nil || packet[0] != 16 {
								return
							}
						}
					}
					close(entered)
					// No answer, CloseWrite or voluntary channel close from
					// this peer. Only the client can end the stalled stage.
					_, _ = io.Copy(io.Discard, ch)
				})
				host, port := splitAddr(t, srv.Addr)
				keys := knownhosts.New(t.TempDir())
				sess, err := sshclient.Connect(context.Background(), sshclient.Options{Host: host, Port: port, Username: "user", AuthMethod: "password", Password: "secret", AcceptHostKey: true, HostKeys: keys, NoShell: true})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = sess.Close() })
				timeout := 10 * time.Second
				if action == "timeout" {
					timeout = 300 * time.Millisecond
				}
				svc := New(Deps{Opener: &wrappingOpener{sess: sess}, Home: t.TempDir(), OpenTimeout: timeout})
				done := make(chan error, 1)
				go func() { _, err := svc.Cwd("s1"); done <- err }()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("peer did not reach stall")
				}
				teardown := make(chan struct{})
				go func() {
					defer close(teardown)
					switch action {
					case "dispose":
						svc.Dispose("s1")
					case "interrupt":
						svc.Interrupt("s1")
					case "disposeAll":
						svc.DisposeAll()
					}
				}()
				select {
				case <-teardown:
				case <-time.After(time.Second):
					t.Fatal("lifecycle call blocked")
				}
				select {
				case err := <-done:
					if err == nil || action == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("cwd: %v", err)
					}
				case <-time.After(time.Second):
					t.Fatal("initialization hung")
				}
				select {
				case <-closed:
				case <-time.After(time.Second):
					t.Fatal("SSH channel leaked")
				}
			})
		}
	}
}
