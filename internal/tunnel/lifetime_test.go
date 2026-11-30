package tunnel

import (
	"context"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshclient"
	"nodeshell/internal/sshtest"
)

// trustAllHostKeys accepts any host key; the sshtest server is already the
// trust anchor in these tests (loopback + fresh key per test).
type trustAllHostKeys struct{}

func (trustAllHostKeys) Check(host string, port int, fingerprint string) (knownhosts.CheckResult, error) {
	return knownhosts.CheckResult{Status: "ok"}, nil
}

func (trustAllHostKeys) Remember(host string, port int, fingerprint string) error { return nil }

// sshAdapters wires a real *sshclient.Session (connected to an sshtest
// server) into the tunnel seams.
type sshAdapters struct{ sess *sshclient.Session }

func (a sshAdapters) Exec(sessionID string, ctx context.Context, command string, timeout time.Duration) (string, error) {
	return a.sess.Exec(ctx, command, timeout)
}

func (a sshAdapters) Dial(sessionID, network, addr string) (net.Conn, error) {
	return a.sess.Dial(network, addr)
}

func dialTestSession(t *testing.T, srv *sshtest.Server) *sshclient.Session {
	t.Helper()
	host, portStr, err := net.SplitHostPort(srv.Addr)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("port: %v", err)
	}
	sess, err := sshclient.Connect(context.Background(), sshclient.Options{
		Host:       host,
		Port:       port,
		Username:   "user",
		AuthMethod: "password",
		Password:   "secret",
		HostKeys:   trustAllHostKeys{},
		Deadline:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

// waitFor polls cond until it is true or the bound elapses.
func waitFor(t *testing.T, bound time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func localDialable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// TestDiscoverOverRealSSH runs Discover's exec over a real SSH wire
// (in-process sshtest server + real sshclient session).
func TestDiscoverOverRealSSH(t *testing.T) {
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	const canned = "LISTEN 0 128 0.0.0.0:18080 0.0.0.0:*\n" +
		"LISTEN 0 128 127.0.0.1:15432 0.0.0.0:*\n"
	srv.SetOnExec(func(ch ssh.Channel, reqs <-chan *ssh.Request, command string) {
		go func() {
			for range reqs {
			}
		}()
		_, _ = ch.Write([]byte(canned))
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		_ = ch.Close()
	})

	sess := dialTestSession(t, srv)
	svc := New(Deps{Execer: sshAdapters{sess: sess}, Ready: readyOK{}})
	defer svc.DisposeAll()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := svc.Discover(ctx, "s1")
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	// ParseListeners sorts by port.
	want := []Listener{{Bind: "127.0.0.1", Port: 15432}, {Bind: "0.0.0.0", Port: 18080}}
	if len(got) != len(want) {
		t.Fatalf("Discover = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Discover[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestConcurrentStartDeduped fires N racing Starts for the same endpoint:
// exactly one listener is bound and every caller gets the same tunnel.
func TestConcurrentStartDeduped(t *testing.T) {
	var mu sync.Mutex
	listenCalls := 0
	listen := func(network, address string) (net.Listener, error) {
		mu.Lock()
		listenCalls++
		mu.Unlock()
		return net.Listen(network, address)
	}
	var uuidCalls atomic.Int64
	svc := New(Deps{
		Dialer: errDialer{err: errf(apperror.Unknown, "unused")},
		Ready:  readyOK{},
		Listen: listen,
		UUID:   func() string { uuidCalls.Add(1); return "tun-dedup" },
	})
	defer svc.DisposeAll()

	const racers = 16
	fire := make(chan struct{})
	var wg sync.WaitGroup
	infos := make([]Tunnel, racers)
	errs := make([]error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-fire
			info, err := svc.Start("s1", "127.0.0.1", 19444)
			infos[i], errs[i] = info, err
		}(i)
	}
	close(fire)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for concurrent Starts")
	}
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("Start[%d]: %v", i, errs[i])
		}
		if infos[i].ID != infos[0].ID || infos[i].LocalPort != infos[0].LocalPort {
			t.Fatalf("Start[%d] = %+v, want %+v", i, infos[i], infos[0])
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if listenCalls != 1 {
		t.Fatalf("listen calls = %d, want 1 (duplicate Start bound a second listener)", listenCalls)
	}
	if n := len(svc.List("s1")); n != 1 {
		t.Fatalf("List = %d, want 1", n)
	}
}

// TestSessionSwitchKeepsNewTunnel proves session scoping: stopping or
// disposing the old session never closes a new session's same-endpoint
// tunnel, and a wrong-session Stop is a no-op.
func TestSessionSwitchKeepsNewTunnel(t *testing.T) {
	svc := New(Deps{
		Dialer: errDialer{err: errf(apperror.Unknown, "unused")},
		Ready:  readyOK{},
	})
	defer svc.DisposeAll()

	old, err := svc.Start("s1", "127.0.0.1", 19551)
	if err != nil {
		t.Fatalf("Start s1: %v", err)
	}
	svc.Dispose("s1")

	next, err := svc.Start("s2", "127.0.0.1", 19551)
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}
	nextAddr := net.JoinHostPort(next.LocalHost, strconv.Itoa(next.LocalPort))

	// A Stop naming the dead session must not touch the new tunnel,
	// even when it names the old (now unknown) id.
	if err := svc.Stop("s1", old.ID); err != nil {
		t.Fatalf("Stop s1: %v", err)
	}
	// A Stop for the new session but the stale id is also a no-op.
	if err := svc.Stop("s2", old.ID); err != nil {
		t.Fatalf("Stop s2 stale id: %v", err)
	}
	if got := svc.List("s2"); len(got) != 1 || got[0].ID != next.ID {
		t.Fatalf("List(s2) = %+v, want [%+v]", got, next)
	}
	if !localDialable(nextAddr) {
		t.Fatal("new session listener not accepting after old-session Stop")
	}

	// Disposing the old session again is a no-op for the new tunnel.
	svc.Dispose("s1")
	if got := svc.List("s2"); len(got) != 1 {
		t.Fatalf("List(s2) after Dispose(s1) = %d, want 1", len(got))
	}
	if !localDialable(nextAddr) {
		t.Fatal("new session listener not accepting after Dispose(s1)")
	}

	// The new session's own Stop cleans up thoroughly.
	if err := svc.Stop("s2", next.ID); err != nil {
		t.Fatalf("Stop s2: %v", err)
	}
	if got := svc.List("s2"); len(got) != 0 {
		t.Fatalf("List(s2) after Stop = %d, want 0", len(got))
	}
	waitFor(t, 2*time.Second, "new listener to close", func() bool { return !localDialable(nextAddr) })
	if got := svc.List("s1"); len(got) != 0 {
		t.Fatalf("List(s1) = %d, want 0", len(got))
	}
}

// TestInFlightStartAbortedOnDispose blocks a Start inside its bind, disposes
// the session mid-bind, then proves the bind aborts (SESSION_NOT_FOUND) and
// never resurrects the session — while a later Start works again.
func TestInFlightStartAbortedOnDispose(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var mu sync.Mutex
	var bound net.Listener
	listen := func(network, address string) (net.Listener, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		mu.Lock()
		bound = ln
		mu.Unlock()
		return ln, nil
	}
	svc := New(Deps{
		Dialer: errDialer{err: errf(apperror.Unknown, "unused")},
		Ready:  readyOK{},
		Listen: listen,
	})
	defer svc.DisposeAll()

	resCh := make(chan error, 1)
	go func() {
		_, err := svc.Start("s1", "127.0.0.1", 19561)
		resCh <- err
	}()
	waitFor(t, 2*time.Second, "Start to enter bind", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	svc.Dispose("s1")
	close(release)

	select {
	case err := <-resCh:
		if apperror.CodeOf(err) != apperror.SessionNotFound {
			t.Fatalf("in-flight Start err = %v, want SESSION_NOT_FOUND", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for aborted Start")
	}
	if got := svc.List("s1"); len(got) != 0 {
		t.Fatalf("List(s1) = %d, want 0 (aborted bind resurrected the session)", len(got))
	}
	mu.Lock()
	abandoned := bound
	mu.Unlock()
	if abandoned != nil {
		addr := abandoned.Addr().String()
		waitFor(t, 2*time.Second, "abandoned listener to close", func() bool { return !localDialable(addr) })
	}

	// A later Start for the session works: the registry is not poisoned.
	if _, err := svc.Start("s1", "127.0.0.1", 19562); err != nil {
		t.Fatalf("Start after abort: %v", err)
	}
	if n := len(svc.List("s1")); n != 1 {
		t.Fatalf("List(s1) = %d, want 1", n)
	}
}

// gateDialer blocks Dial until release is closed so tests can dispose the
// session mid-forward. The far pipe ends are retained for cleanup.
type gateDialer struct {
	enter   chan string
	release chan struct{}

	mu    sync.Mutex
	calls []string
	far   []net.Conn
}

func newGateDialer() *gateDialer {
	return &gateDialer{enter: make(chan string, 64), release: make(chan struct{})}
}

func (d *gateDialer) Dial(sessionID, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	d.calls = append(d.calls, sessionID)
	d.mu.Unlock()
	select {
	case d.enter <- sessionID:
	default:
	}
	<-d.release
	a, b := net.Pipe()
	d.mu.Lock()
	d.far = append(d.far, b)
	d.mu.Unlock()
	return a, nil
}

func (d *gateDialer) sessionCalls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.calls...)
}

func (d *gateDialer) closeFar() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.far {
		_ = c.Close()
	}
}

// TestForwardStaleAfterDispose proves old callbacks cannot pollute a new
// session: a forward blocked in Dial for s1 is disposed, a new session s2
// starts the same endpoint, and when the old Dial finally returns the stale
// forward exits without touching s2.
func TestForwardStaleAfterDispose(t *testing.T) {
	dialer := newGateDialer()
	svc := New(Deps{Dialer: dialer, Ready: readyOK{}})
	defer func() {
		svc.DisposeAll()
		dialer.closeFar()
	}()

	old, err := svc.Start("s1", "127.0.0.1", 19571)
	if err != nil {
		t.Fatalf("Start s1: %v", err)
	}
	oldAddr := net.JoinHostPort(old.LocalHost, strconv.Itoa(old.LocalPort))

	local, err := net.DialTimeout("tcp", oldAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial old tunnel: %v", err)
	}
	defer local.Close()
	waitFor(t, 2*time.Second, "forward to reach Dial", func() bool { return len(dialer.sessionCalls()) == 1 })

	svc.Dispose("s1")

	next, err := svc.Start("s2", "127.0.0.1", 19571)
	if err != nil {
		t.Fatalf("Start s2: %v", err)
	}
	if got := dialer.sessionCalls(); len(got) != 1 || got[0] != "s1" {
		t.Fatalf("dial calls before release = %v, want [s1]", got)
	}

	close(dialer.release)
	// The stale local side is torn down by the aborted forward.
	_ = local.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := local.Read(buf); err == nil {
		t.Fatal("stale forward still alive after Dispose")
	}

	if got := svc.List("s2"); len(got) != 1 || got[0].ID != next.ID {
		t.Fatalf("List(s2) = %+v, want [%+v]", got, next)
	}
	nextAddr := net.JoinHostPort(next.LocalHost, strconv.Itoa(next.LocalPort))
	if !localDialable(nextAddr) {
		t.Fatal("new session listener not accepting after stale forward settled")
	}
	if got := svc.List("s1"); len(got) != 0 {
		t.Fatalf("List(s1) = %d, want 0", len(got))
	}
}

// TestStopCleansUpCompletely starts several tunnels and proves every Stop
// removes exactly its own tunnel and closes its listener.
func TestStopCleansUpCompletely(t *testing.T) {
	svc := New(Deps{
		Dialer: errDialer{err: errf(apperror.Unknown, "unused")},
		Ready:  readyOK{},
	})
	defer svc.DisposeAll()

	var addrs []string
	var ids []string
	for i, port := range []int{19581, 19582, 19583} {
		tun, err := svc.Start("s1", "127.0.0.1", port)
		if err != nil {
			t.Fatalf("Start %d: %v", i, err)
		}
		addrs = append(addrs, net.JoinHostPort(tun.LocalHost, strconv.Itoa(tun.LocalPort)))
		ids = append(ids, tun.ID)
	}
	if n := len(svc.List("s1")); n != 3 {
		t.Fatalf("List = %d, want 3", n)
	}
	for i, id := range ids {
		if err := svc.Stop("s1", id); err != nil {
			t.Fatalf("Stop %d: %v", i, err)
		}
		if want := 2 - i; len(svc.List("s1")) != want {
			t.Fatalf("List after Stop %d = %d, want %d", i, len(svc.List("s1")), want)
		}
		addr := addrs[i]
		waitFor(t, 2*time.Second, "stopped listener to close", func() bool { return !localDialable(addr) })
	}
	// Unknown ids stay a no-op success.
	if err := svc.Stop("s1", "missing"); err != nil {
		t.Fatalf("Stop unknown: %v", err)
	}
}
