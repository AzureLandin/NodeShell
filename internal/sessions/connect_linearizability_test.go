package sessions

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/credentials"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshclient"
)

// linearTestHostConfig is the host returned by linearHosts without touching
// any real store.
func linearTestHostConfig() hosts.HostConfig {
	return hosts.HostConfig{Host: "127.0.0.1", Port: 22, Username: "user", AuthMethod: "password"}
}

// linearHosts blocks GetByID on release after signalling entered, so a test
// can cancel/dispose while the connect is still in its host lookup.
type linearHosts struct {
	cfg     hosts.HostConfig
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu    sync.Mutex
	calls int
}

func (h *linearHosts) GetByID(string) (hosts.HostConfig, bool, error) {
	h.mu.Lock()
	h.calls++
	h.mu.Unlock()
	if h.entered != nil {
		h.once.Do(func() { close(h.entered) })
	}
	if h.release != nil {
		<-h.release
	}
	return h.cfg, true, nil
}

func (h *linearHosts) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}

// linearCreds blocks Get on release after signalling entered.
type linearCreds struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu    sync.Mutex
	calls int
}

func (c *linearCreds) Get(string) (credentials.Secrets, bool, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	if c.entered != nil {
		c.once.Do(func() { close(c.entered) })
	}
	if c.release != nil {
		<-c.release
	}
	return credentials.Secrets{}, false, nil
}

func (c *linearCreds) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// linearHostKeys records Remember calls without touching disk.
type linearHostKeys struct {
	mu        sync.Mutex
	remembers int
	fp        string
}

func (k *linearHostKeys) Check(string, int, string) (knownhosts.CheckResult, error) {
	return knownhosts.CheckResult{Status: "ok"}, nil
}

func (k *linearHostKeys) Remember(_ string, _ int, fp string) error {
	k.mu.Lock()
	k.remembers++
	k.fp = fp
	k.mu.Unlock()
	return nil
}

func (k *linearHostKeys) rememberCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.remembers
}

// linearConn is a minimal Conn that counts Close calls and blocks Wait until
// closed. A nil Stdout/Stderr makes the session headless unless readers are
// supplied.
type linearConn struct {
	fingerprint string
	closed      chan struct{}
	closeOnce   sync.Once
	closeCalls  atomic.Int32
	stdout      io.Reader
	stderr      io.Reader
}

func newLinearConn(fp string) *linearConn {
	return &linearConn{fingerprint: fp, closed: make(chan struct{})}
}

func (c *linearConn) Write([]byte) (int, error) { return 0, nil }
func (c *linearConn) Resize(int, int) error     { return nil }
func (c *linearConn) Wait() error               { <-c.closed; return nil }
func (c *linearConn) Stdout() io.Reader         { return c.stdout }
func (c *linearConn) Stderr() io.Reader         { return c.stderr }
func (c *linearConn) Fingerprint() string       { return c.fingerprint }
func (c *linearConn) Close() error {
	c.closeCalls.Add(1)
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

// linearLateReader yields a payload only after release. If a rejected connect
// ever started its output pumps, that payload would surface as session:data.
type linearLateReader struct {
	release <-chan struct{}
	mu      sync.Mutex
	data    string
}

func (r *linearLateReader) Read(p []byte) (int, error) {
	<-r.release
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.data == "" {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// linearBlockingConnector records the context it was called with, signals
// entered, and ignores cancellation until release — modelling a conn that
// succeeds late after the attempt was cancelled.
type linearBlockingConnector struct {
	entered chan struct{}
	release chan struct{}
	conn    Conn
	once    sync.Once

	mu    sync.Mutex
	ctxs  []context.Context
	calls int
}

func (c *linearBlockingConnector) Connect(ctx context.Context, _ sshclient.Options) (Conn, error) {
	c.mu.Lock()
	c.calls++
	c.ctxs = append(c.ctxs, ctx)
	c.mu.Unlock()
	if c.entered != nil {
		c.once.Do(func() { close(c.entered) })
	}
	if c.release != nil {
		<-c.release
	}
	return c.conn, nil
}

func (c *linearBlockingConnector) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// linearStagedConnector returns firstConn immediately on call 1, then blocks
// call 2 until secondRelease, letting a test establish one session and cancel
// a second in-flight connect.
type linearStagedConnector struct {
	firstConn     Conn
	secondConn    Conn
	secondEntered chan struct{}
	secondRelease chan struct{}
	secondOnce    sync.Once

	mu    sync.Mutex
	ctxs  []context.Context
	calls int
}

func (c *linearStagedConnector) Connect(ctx context.Context, _ sshclient.Options) (Conn, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.ctxs = append(c.ctxs, ctx)
	c.mu.Unlock()
	if call == 1 {
		return c.firstConn, nil
	}
	c.secondOnce.Do(func() { close(c.secondEntered) })
	<-c.secondRelease
	return c.secondConn, nil
}

func (c *linearStagedConnector) contexts() []context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]context.Context(nil), c.ctxs...)
}

func linearAssertManagerEmpty(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	sessions, inflight := len(m.sessions), len(m.inflight)
	m.mu.Unlock()
	if sessions != 0 || inflight != 0 {
		t.Fatalf("manager state = %d sessions, %d inflight, want 0/0", sessions, inflight)
	}
}

func waitLinearSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitLinearResult(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// TestLinearConnectCancelDuringHostLookup: the attempt is registered before
// the blocking host lookup, and CancelConnect aborts it without ever invoking
// the connector.
func TestLinearConnectCancelDuringHostLookup(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{
		cfg:     linearTestHostConfig(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	connector := &linearBlockingConnector{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		conn:    newLinearConn("fp"),
	}
	m := New(Deps{Hosts: h, Sink: sink, Connector: connector})
	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw"})
		done <- err
	}()

	waitLinearSignal(t, h.entered, "host lookup")
	m.mu.Lock()
	inflight := len(m.inflight)
	m.mu.Unlock()
	if inflight != 1 {
		t.Fatalf("inflight during host lookup = %d, want 1", inflight)
	}
	m.CancelConnect()
	close(h.release)

	err := waitLinearResult(t, done, "cancelled host lookup connect")
	assertErrorCode(t, err, apperror.Cancelled)
	if got := connector.callCount(); got != 0 {
		t.Fatalf("connector called %d times after cancellation during host lookup, want 0", got)
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("cancelled host lookup emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}

// TestLinearConnectCallerCancelDuringCredentialLookup: caller cancellation is
// observed after the blocking credential lookup and prevents connecting.
func TestLinearConnectCallerCancelDuringCredentialLookup(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{cfg: linearTestHostConfig()}
	creds := &linearCreds{entered: make(chan struct{}), release: make(chan struct{})}
	connector := &linearBlockingConnector{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		conn:    newLinearConn("fp"),
	}
	m := New(Deps{Hosts: h, Creds: creds, Sink: sink, Connector: connector})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(ctx, "host-1", ConnectOptions{Password: "pw"})
		done <- err
	}()

	waitLinearSignal(t, creds.entered, "credential lookup")
	cancel()
	close(creds.release)

	err := waitLinearResult(t, done, "cancelled credential lookup connect")
	assertErrorCode(t, err, apperror.Cancelled)
	if got := connector.callCount(); got != 0 {
		t.Fatalf("connector called %d times after caller cancellation, want 0", got)
	}
	if got := creds.count(); got != 1 {
		t.Fatalf("credential lookup count = %d, want 1", got)
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("cancelled credential lookup emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}

// TestLinearConnectDisposeAllDuringLookupRaisesGate: DisposeAll during a
// blocked lookup cancels the connect and closes the gate in one step; the gate
// also rejects later connects before any lookup or connector call.
func TestLinearConnectDisposeAllDuringLookupRaisesGate(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{
		cfg:     linearTestHostConfig(),
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	connector := &linearBlockingConnector{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		conn:    newLinearConn("fp"),
	}
	m := New(Deps{Hosts: h, Sink: sink, Connector: connector})
	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw"})
		done <- err
	}()

	waitLinearSignal(t, h.entered, "host lookup")
	disposed := make(chan struct{})
	go func() {
		m.DisposeAll()
		close(disposed)
	}()
	waitLinearSignal(t, disposed, "DisposeAll during lookup")
	close(h.release)

	err := waitLinearResult(t, done, "disposed lookup connect")
	assertErrorCode(t, err, apperror.Cancelled)
	if got := connector.callCount(); got != 0 {
		t.Fatalf("connector called %d times after DisposeAll, want 0", got)
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("DisposeAll path emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)

	// The closing gate rejects before any blocking lookup or dial.
	_, err = m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw"})
	assertErrorCode(t, err, apperror.Cancelled)
	if got := h.count(); got != 1 {
		t.Fatalf("host lookup count after closed gate = %d, want 1 (no new lookup)", got)
	}
	if got := connector.callCount(); got != 0 {
		t.Fatalf("connector called %d times through closed gate, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}

// TestLinearConnectLateSuccessAfterCancel: a connector that ignores its
// cancelled context and returns a live connection after CancelConnect, caller
// cancellation, or DisposeAll must be rejected: conn closed exactly once, host
// key not remembered, no session, no events.
func TestLinearConnectLateSuccessAfterCancel(t *testing.T) {
	cases := []struct {
		name string
		act  func(m *Manager, callerCancel context.CancelFunc)
	}{
		{"CancelConnect", func(m *Manager, _ context.CancelFunc) { m.CancelConnect() }},
		{"CallerCancel", func(_ *Manager, callerCancel context.CancelFunc) { callerCancel() }},
		{"DisposeAll", func(m *Manager, _ context.CancelFunc) { m.DisposeAll() }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &recordSink{}
			h := &linearHosts{cfg: linearTestHostConfig()}
			keys := &linearHostKeys{}
			conn := newLinearConn("late-fp")
			// Non-nil streams make this a non-headless connect, so a rejected
			// attempt must not leave pumps or a batcher behind.
			conn.stdout = &linearLateReader{release: conn.closed, data: "late-data\n"}
			conn.stderr = &linearLateReader{release: conn.closed}
			connector := &linearBlockingConnector{
				entered: make(chan struct{}),
				release: make(chan struct{}),
				conn:    conn,
			}
			m := New(Deps{Hosts: h, HostKeys: keys, Sink: sink, Connector: connector})
			ctx, callerCancel := context.WithCancel(context.Background())
			defer callerCancel()
			done := make(chan error, 1)
			go func() {
				_, err := m.Connect(ctx, "host-1", ConnectOptions{Password: "pw", AcceptHostKey: true})
				done <- err
			}()

			waitLinearSignal(t, connector.entered, "blocked connector")
			tc.act(m, callerCancel)
			close(connector.release)

			err := waitLinearResult(t, done, "late-success connect")
			assertErrorCode(t, err, apperror.Cancelled)
			if got := conn.closeCalls.Load(); got != 1 {
				t.Fatalf("late connection Close called %d times, want exactly 1", got)
			}
			if got := keys.rememberCount(); got != 0 {
				t.Fatalf("late rejected connect remembered host key %d times, want 0", got)
			}
			if got := sink.total(); got != 0 {
				t.Fatalf("late rejected connect emitted %d events, want 0", got)
			}
			linearAssertManagerEmpty(t, m)
		})
	}
}

// blockingRememberHostKeys blocks Remember after signalling entered, letting a
// test cancel while the trust-store write (disk IO) is already dispatched.
type blockingRememberHostKeys struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu        sync.Mutex
	remembers int
	fp        string
}

func (k *blockingRememberHostKeys) Check(string, int, string) (knownhosts.CheckResult, error) {
	return knownhosts.CheckResult{Status: "ok"}, nil
}

func (k *blockingRememberHostKeys) Remember(_ string, _ int, fp string) error {
	k.mu.Lock()
	k.remembers++
	k.fp = fp
	k.mu.Unlock()
	k.once.Do(func() { close(k.entered) })
	<-k.release
	return nil
}

func (k *blockingRememberHostKeys) snapshot() (int, string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.remembers, k.fp
}

// TestLinearConnectCancelDuringBlockingRemember: Remember runs outside the
// manager lock, so CancelConnect returns promptly while the store is blocked.
// The already-dispatched write finishes (not undone), but publication is
// suppressed and the live connection is closed exactly once.
func TestLinearConnectCancelDuringBlockingRemember(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{cfg: linearTestHostConfig()}
	keys := &blockingRememberHostKeys{entered: make(chan struct{}), release: make(chan struct{})}
	conn := newLinearConn("fp")
	conn.stdout = &linearLateReader{release: conn.closed, data: "late-data\n"}
	conn.stderr = &linearLateReader{release: conn.closed}
	connector := &linearBlockingConnector{conn: conn}
	m := New(Deps{Hosts: h, HostKeys: keys, Sink: sink, Connector: connector})

	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw", AcceptHostKey: true})
		done <- err
	}()

	waitLinearSignal(t, keys.entered, "blocking Remember")
	cancelled := make(chan struct{})
	go func() {
		m.CancelConnect()
		close(cancelled)
	}()
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("CancelConnect blocked on Remember disk IO")
	}
	select {
	case err := <-done:
		t.Fatalf("Connect returned while Remember was still blocked: %v", err)
	default:
	}
	close(keys.release)

	err := waitLinearResult(t, done, "cancelled connect after Remember")
	assertErrorCode(t, err, apperror.Cancelled)
	if got := conn.closeCalls.Load(); got != 1 {
		t.Fatalf("late connection Close called %d times, want exactly 1", got)
	}
	if got, fp := keys.snapshot(); got != 1 || fp != "fp" {
		t.Fatalf("Remember calls/fp = %d/%q, want 1/%q (dispatched write must finish once)", got, fp, "fp")
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("rejected connect emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}

// manualDeadlineContext expires with DeadlineExceeded on demand.
type manualDeadlineContext struct {
	done chan struct{}
	once sync.Once
}

func newManualDeadlineContext() *manualDeadlineContext {
	return &manualDeadlineContext{done: make(chan struct{})}
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *manualDeadlineContext) Done() <-chan struct{}       { return c.done }
func (c *manualDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
func (c *manualDeadlineContext) Value(any) any { return nil }
func (c *manualDeadlineContext) expire()       { c.once.Do(func() { close(c.done) }) }

// TestLinearConnectDeadlineDuringBlockingRemember: caller deadline expiry while
// Remember is blocked is rechecked before publication, returns TIMEOUT, and
// closes the live connection exactly once without creating a session.
func TestLinearConnectDeadlineDuringBlockingRemember(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{cfg: linearTestHostConfig()}
	keys := &blockingRememberHostKeys{entered: make(chan struct{}), release: make(chan struct{})}
	conn := newLinearConn("fp")
	connector := &linearBlockingConnector{conn: conn}
	m := New(Deps{Hosts: h, HostKeys: keys, Sink: sink, Connector: connector})
	callerCtx := newManualDeadlineContext()

	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(callerCtx, "host-1", ConnectOptions{Password: "pw", AcceptHostKey: true})
		done <- err
	}()
	waitLinearSignal(t, keys.entered, "blocking Remember")
	callerCtx.expire()
	close(keys.release)

	err := waitLinearResult(t, done, "timed-out connect after Remember")
	assertErrorCode(t, err, apperror.Timeout)
	if got := conn.closeCalls.Load(); got != 1 {
		t.Fatalf("late connection Close called %d times, want exactly 1", got)
	}
	if got, fp := keys.snapshot(); got != 1 || fp != "fp" {
		t.Fatalf("Remember calls/fp = %d/%q, want 1/%q", got, fp, "fp")
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("timed-out connect emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}

// TestLinearConnectCancelOnlyCurrentInflight: CancelConnect cancels current
// in-flight attempts only; an established session remains usable, its connect
// context was already released on success, and the session stays registered.
func TestLinearConnectCancelOnlyCurrentInflight(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{cfg: linearTestHostConfig()}
	first := newLinearConn("first-fp")
	second := newLinearConn("second-fp")
	connector := &linearStagedConnector{
		firstConn:     first,
		secondConn:    second,
		secondEntered: make(chan struct{}),
		secondRelease: make(chan struct{}),
	}
	m := New(Deps{Hosts: h, Sink: sink, Connector: connector})
	t.Cleanup(m.DisposeAll)

	established, err := m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw"})
	if err != nil {
		t.Fatalf("established Connect: %v", err)
	}
	if established.SessionID == "" {
		t.Fatal("established Connect returned empty session id")
	}
	firstCtx := connector.contexts()
	if len(firstCtx) != 1 {
		t.Fatalf("connector contexts after first connect = %d, want 1", len(firstCtx))
	}
	if err := firstCtx[0].Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("successful attempt context err = %v, want released (context.Canceled)", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "host-1", ConnectOptions{Password: "pw"})
		done <- err
	}()
	waitLinearSignal(t, connector.secondEntered, "second blocked connector")
	ctxs := connector.contexts()
	if len(ctxs) != 2 {
		t.Fatalf("connector contexts during second connect = %d, want 2", len(ctxs))
	}
	secondCtx := ctxs[1]
	if err := secondCtx.Err(); err != nil {
		t.Fatalf("second attempt context already cancelled before CancelConnect: %v", err)
	}

	m.CancelConnect()
	if err := secondCtx.Err(); err == nil {
		t.Fatal("CancelConnect did not cancel current in-flight context")
	}
	close(connector.secondRelease)

	err = waitLinearResult(t, done, "cancelled second connect")
	assertErrorCode(t, err, apperror.Cancelled)
	if got := second.closeCalls.Load(); got != 1 {
		t.Fatalf("rejected second connection Close called %d times, want exactly 1", got)
	}
	if got := first.closeCalls.Load(); got != 0 {
		t.Fatalf("established connection Close called %d times by CancelConnect, want 0", got)
	}

	m.mu.Lock()
	_, firstPresent := m.sessions[established.SessionID]
	totalSessions := len(m.sessions)
	inflight := len(m.inflight)
	m.mu.Unlock()
	if totalSessions != 1 || !firstPresent {
		t.Fatalf("sessions after cancelling second = %d (first present %t), want 1/true", totalSessions, firstPresent)
	}
	if inflight != 0 {
		t.Fatalf("inflight after cancelled second connect = %d, want 0", inflight)
	}
	if err := m.Write(established.SessionID, "hi\n"); err != nil {
		t.Fatalf("Write to established session after CancelConnect: %v", err)
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("CancelConnect path emitted %d events, want 0", got)
	}
}

// TestLinearConnectAlreadyCancelledSkipsAllWork: a cancelled caller context
// rejects before any lookup or connector call.
func TestLinearConnectAlreadyCancelledSkipsAllWork(t *testing.T) {
	sink := &recordSink{}
	h := &linearHosts{cfg: linearTestHostConfig()}
	connector := &linearBlockingConnector{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		conn:    newLinearConn("fp"),
	}
	m := New(Deps{Hosts: h, Sink: sink, Connector: connector})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := m.Connect(ctx, "host-1", ConnectOptions{Password: "pw"})
	assertErrorCode(t, err, apperror.Cancelled)
	if got := h.count(); got != 0 {
		t.Fatalf("host lookups with cancelled context = %d, want 0", got)
	}
	if got := connector.callCount(); got != 0 {
		t.Fatalf("connector calls with cancelled context = %d, want 0", got)
	}
	if got := sink.total(); got != 0 {
		t.Fatalf("already-cancelled connect emitted %d events, want 0", got)
	}
	linearAssertManagerEmpty(t, m)
}
