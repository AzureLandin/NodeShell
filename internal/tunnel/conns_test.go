package tunnel

import (
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"
)

// pipeDialer hands every forward a net.Pipe half and keeps the far half, so a
// test can prove both io.Copy legs exit when the tunnel is torn down. It never
// touches the network: it is the same seam style as gateDialer in
// lifetime_test.go, only not gated.
type pipeDialer struct {
	entered chan struct{}

	mu    sync.Mutex
	calls int
	fars  []net.Conn
}

func newPipeDialer() *pipeDialer {
	return &pipeDialer{entered: make(chan struct{}, 64)}
}

func (d *pipeDialer) Dial(string, string, string) (net.Conn, error) {
	near, far := net.Pipe()
	d.mu.Lock()
	d.calls++
	d.fars = append(d.fars, far)
	d.mu.Unlock()
	select {
	case d.entered <- struct{}{}:
	default:
	}
	return near, nil
}

func (d *pipeDialer) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *pipeDialer) far(i int) net.Conn {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.fars[i]
}

func (d *pipeDialer) closeFars() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, c := range d.fars {
		_ = c.Close()
	}
}

// forwardFixture is one tunnel with one fully established forward: a byte has
// travelled both ways, so both io.Copy legs are running when it is returned.
type forwardFixture struct {
	svc    *Service
	dialer *pipeDialer
	tun    Tunnel
	entry  *live
	client net.Conn
	far    net.Conn
}

func newForwardFixture(t *testing.T) *forwardFixture {
	t.Helper()
	dialer := newPipeDialer()
	svc := New(Deps{Dialer: dialer, Ready: readyOK{}})
	tun, err := svc.Start("s1", "127.0.0.1", 19701)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := net.JoinHostPort(tun.LocalHost, strconv.Itoa(tun.LocalPort))
	client, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	t.Cleanup(func() {
		svc.DisposeAll()
		dialer.closeFars()
		_ = client.Close()
	})

	waitFor(t, 2*time.Second, "forward to dial", func() bool { return dialer.count() == 1 })
	far := dialer.far(0)

	// Pump one byte client -> far so the local->remote copy leg is proven
	// live, then one byte far -> client for the remote->local leg.
	writeDone := make(chan error, 1)
	go func() {
		_, err := client.Write([]byte{'x'})
		writeDone <- err
	}()
	_ = far.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if _, err := io.ReadFull(far, buf); err != nil {
		t.Fatalf("forwarded byte never reached the remote side: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("client write: %v", err)
	}
	_ = far.SetReadDeadline(time.Time{})
	go func() { _, _ = far.Write([]byte{'y'}) }()
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(client, buf); err != nil {
		t.Fatalf("forwarded byte never reached the client: %v", err)
	}
	_ = client.SetReadDeadline(time.Time{})

	svc.mu.Lock()
	entry := svc.tunnels[tun.ID]
	svc.mu.Unlock()
	if entry == nil {
		t.Fatal("tunnel missing from the registry")
	}
	return &forwardFixture{svc: svc, dialer: dialer, tun: tun, entry: entry, client: client, far: far}
}

// requireClosed asserts that c was actively closed (not merely idle) within
// the bound: a read must fail with something other than a deadline timeout.
func requireClosed(t *testing.T, c net.Conn, what string) {
	t.Helper()
	if err := c.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		// net.Pipe reports a closed end here; that is the closure we want.
		return
	}
	n, err := c.Read(make([]byte, 1))
	if n != 0 {
		t.Fatalf("%s: read %d unexpected bytes", what, n)
	}
	if err == nil {
		t.Fatalf("%s: read succeeded, connection still open", what)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("%s: connection still open after 2s", what)
	}
}

func (f *forwardFixture) requireTornDown(t *testing.T) {
	t.Helper()
	requireClosed(t, f.client, "local client")
	requireClosed(t, f.far, "remote side")
	// active is decremented by forward's last deferred release, so reaching
	// zero proves the forward goroutine (and both io.Copy legs) exited.
	waitFor(t, 2*time.Second, "forward goroutine to exit", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return f.entry.active == 0 && len(f.entry.conns) == 0
	})
}

// Stop must close the connections it already accepted, not only its listener:
// both copy legs return immediately instead of leaking until the peer notices.
func TestStopClosesForwardedConnections(t *testing.T) {
	f := newForwardFixture(t)
	if err := f.svc.Stop("s1", f.tun.ID); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if n := len(f.svc.List("s1")); n != 0 {
		t.Fatalf("List after Stop = %d, want 0", n)
	}
	f.requireTornDown(t)
}

// Dispose (session close) tears down the session's forwarded connections too.
func TestDisposeClosesForwardedConnections(t *testing.T) {
	f := newForwardFixture(t)
	f.svc.Dispose("s1")
	if n := len(f.svc.List("s1")); n != 0 {
		t.Fatalf("List after Dispose = %d, want 0", n)
	}
	f.requireTornDown(t)
}

// DisposeAll (app shutdown) tears down every forwarded connection.
func TestDisposeAllClosesForwardedConnections(t *testing.T) {
	f := newForwardFixture(t)
	f.svc.DisposeAll()
	f.requireTornDown(t)
	if err := f.svc.Stop("s1", f.tun.ID); err != nil {
		t.Fatalf("Stop after DisposeAll: %v", err)
	}
}

// A tunnel at its concurrency cap refuses new connections immediately and
// leaves the established ones untouched.
func TestTunnelConnectionLimitRefusesExcess(t *testing.T) {
	dialer := newPipeDialer()
	svc := New(Deps{Dialer: dialer, Ready: readyOK{}, MaxConnsPerTunnel: 2})
	defer func() {
		svc.DisposeAll()
		dialer.closeFars()
	}()

	tun, err := svc.Start("s1", "127.0.0.1", 19711)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := net.JoinHostPort(tun.LocalHost, strconv.Itoa(tun.LocalPort))

	var established []net.Conn
	for i := 1; i <= 2; i++ {
		c, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		established = append(established, c)
		waitFor(t, 2*time.Second, "forward to dial", func() bool { return dialer.count() == i })
	}
	defer func() {
		for _, c := range established {
			_ = c.Close()
		}
	}()

	excess, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial excess: %v", err)
	}
	defer excess.Close()
	requireClosed(t, excess, "excess connection")
	if got := dialer.count(); got != 2 {
		t.Fatalf("dial calls = %d, want 2 (over-limit connection must not be forwarded)", got)
	}

	// The two established forwards are still live.
	for i, c := range established {
		if _, err := c.Write([]byte{'z'}); err != nil {
			t.Fatalf("established connection %d write: %v", i, err)
		}
		far := dialer.far(i)
		_ = far.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 1)
		if _, err := io.ReadFull(far, buf); err != nil {
			t.Fatalf("established connection %d no longer forwards: %v", i, err)
		}
	}
	svc.mu.Lock()
	active := svc.tunnels[tun.ID].active
	svc.mu.Unlock()
	if active != 2 {
		t.Fatalf("active forwards = %d, want 2", active)
	}
}

// blockingDialer parks Dial until released, modelling a half-open network.
type blockingDialer struct {
	entered chan struct{}
	release chan struct{}
}

func newBlockingDialer() *blockingDialer {
	return &blockingDialer{entered: make(chan struct{}, 8), release: make(chan struct{})}
}

func (d *blockingDialer) Dial(string, string, string) (net.Conn, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-d.release
	return nil, errors.New("dial released")
}

// A dial that never completes must not keep the forward (and the accepted
// local connection) alive past the injected timeout.
func TestForwardDialTimeoutReleasesConnection(t *testing.T) {
	dialer := newBlockingDialer()
	svc := New(Deps{
		Dialer:      dialer,
		Ready:       readyOK{},
		DialTimeout: 100 * time.Millisecond,
	})
	defer func() {
		svc.DisposeAll()
		close(dialer.release)
	}()

	tun, err := svc.Start("s1", "127.0.0.1", 19721)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	client, err := net.DialTimeout("tcp", net.JoinHostPort(tun.LocalHost, strconv.Itoa(tun.LocalPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial tunnel: %v", err)
	}
	defer client.Close()

	select {
	case <-dialer.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("forward never reached Dial")
	}
	// The client read returning (EOF, not a deadline) proves forward dropped
	// the local side after the dial timeout.
	requireClosed(t, client, "timed-out forward")
}
