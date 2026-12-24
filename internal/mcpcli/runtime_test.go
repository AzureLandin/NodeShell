package mcpcli

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
)

// TestConnectHostSuccessAndTitle: a successful connect returns the session id
// and a username@host title, and the metadata is listed.
func TestConnectHostSuccessAndTitle(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)

	res, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{})
	if err != nil {
		t.Fatalf("ConnectHost: %v", err)
	}
	if res.Title != "user@192.0.2.10" {
		t.Fatalf("title = %q, want user@192.0.2.10", res.Title)
	}
	sessionsList := rt.ListSessions()
	if len(sessionsList) != 1 || sessionsList[0].SessionID != res.SessionID {
		t.Fatalf("ListSessions = %+v, want the connected session", sessionsList)
	}
	if sessionsList[0].HostID != "h1" || sessionsList[0].Title != "user@192.0.2.10" {
		t.Fatalf("session metadata = %+v", sessionsList[0])
	}
}

// TestConnectHostPassesCredentialsThrough: the password and acceptHostKey
// options reach the manager untouched and never enter the metadata.
func TestConnectHostPassesCredentialsThrough(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)

	if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{Password: "sekret", AcceptHostKey: true, ExpectedFingerprint: "AbCd="}); err != nil {
		t.Fatalf("ConnectHost: %v", err)
	}
	_, opts, _ := m.snapshot()
	if opts.Password != "sekret" || !opts.AcceptHostKey || opts.ExpectedFingerprint != "AbCd=" {
		t.Fatalf("manager options = %+v, want password+acceptHostKey passed through", opts)
	}
	for _, s := range rt.ListSessions() {
		if s.Title == "" || s.Title != "user@192.0.2.10" {
			t.Fatalf("title metadata must never hold a password, got %+v", s)
		}
	}
}

// TestConnectHostUnknownHost: an unknown host id is a coded HOST_NOT_FOUND.
func TestConnectHostUnknownHost(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	_, err := rt.ConnectHost(context.Background(), "nope", sessions.ConnectOptions{})
	assertErrorCode(t, err, apperror.HostNotFound)
}

// TestConnectHostLimitEstablished: the max-sessions policy is enforced on
// established sessions.
func TestConnectHostLimitEstablished(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	connectOK(t, rt, "h1")
	connectOK(t, rt, "h1")
	_, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{})
	assertErrorCode(t, err, apperror.McpSessionLimit)
}

// TestConnectHostConcurrentReserve: with maxSessions in-flight connects, the
// next concurrent connect is refused with MCP_SESSION_LIMIT before any
// manager call; the in-flight ones complete and the limit then applies to
// established sessions too.
func TestConnectHostConcurrentReserve(t *testing.T) {
	const max = 8
	m := newFakeManager()
	m.connectStart = make(chan struct{}, max)
	m.connectBlock = make(chan struct{})
	rt := newTestRuntime(max, time.Minute, m, &fakeSFTP{}, nil)

	var wg sync.WaitGroup
	for i := 0; i < max; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{}); err != nil {
				t.Errorf("ConnectHost within limit: %v", err)
			}
		}()
	}
	// Wait until all max connects are in-flight (reserved) in the manager.
	for i := 0; i < max; i++ {
		waitChan(t, m.connectStart, "connect start")
	}
	// A 9th concurrent connect must fail on the reserve, before any manager call.
	if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{}); err == nil {
		t.Fatal("9th concurrent connect must be refused")
	} else {
		assertErrorCode(t, err, apperror.McpSessionLimit)
	}
	close(m.connectBlock)
	wg.Wait()

	if got := len(rt.ListSessions()); got != max {
		t.Fatalf("established sessions = %d, want %d", got, max)
	}
	// After establishment the limit applies to the map as well.
	_, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{})
	assertErrorCode(t, err, apperror.McpSessionLimit)
}

// TestConnectHostFailureReleasesReserve: a failed connect frees its pending
// slot so later connects can proceed.
func TestConnectHostFailureReleasesReserve(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)

	connectOK(t, rt, "h1")
	connectOK(t, rt, "h1") // max=2, now full
	_, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{})
	assertErrorCode(t, err, apperror.McpSessionLimit)

	// Disconnect frees the slot.
	rt.DisconnectSession(rt.ListSessions()[0].SessionID)
	connectOK(t, rt, "h1")

	// A connect whose manager fails must also release the reserve: free a
	// slot first, then a manager failure leaves no pending reservation behind.
	rt.DisconnectSession(rt.ListSessions()[0].SessionID)
	m.mu.Lock()
	m.connectErr = &sessions.Error{Code: apperror.AuthFailed, Message: "auth"}
	m.mu.Unlock()
	if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{}); err == nil {
		t.Fatal("connect with manager failure must error")
	}
	m.mu.Lock()
	m.connectErr = nil
	m.mu.Unlock()
	// The slot was released: another connect succeeds.
	connectOK(t, rt, "h1")
}

// TestListSessionsInsertionOrder: the session array follows insertion order
// (TS Map semantics) and stays deterministic after removals.
func TestListSessionsInsertionOrder(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(8, time.Minute, m, &fakeSFTP{}, nil)
	a := connectOK(t, rt, "h1")
	b := connectOK(t, rt, "h1")
	c := connectOK(t, rt, "h1")

	got := rt.ListSessions()
	if len(got) != 3 || got[0].SessionID != a || got[1].SessionID != b || got[2].SessionID != c {
		t.Fatalf("ListSessions order = %+v, want [%s %s %s]", got, a, b, c)
	}
	rt.DisconnectSession(b)
	got = rt.ListSessions()
	if len(got) != 2 || got[0].SessionID != a || got[1].SessionID != c {
		t.Fatalf("ListSessions after removal = %+v, want [%s %s]", got, a, c)
	}
}

// TestDisconnectUnknownNoOp: disconnecting an unknown id is a silent no-op.
func TestDisconnectUnknownNoOp(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	rt.DisconnectSession("nope")
	if len(rt.ListSessions()) != 0 {
		t.Fatal("disconnect of unknown id must not create sessions")
	}
}

// TestPolicyClamps: zero policy values fall back to the product defaults
// (max 8 sessions, 10 minute idle timeout).
func TestPolicyClamps(t *testing.T) {
	clk := newSettableClock()
	m := newFakeManager()
	rt := New(Deps{Hosts: newFakeHostStore(testHost("h1", "lab")), Manager: m, SFTP: &fakeSFTP{}, Clock: clk.now})

	// maxSessions defaulted to 8: 8 connects succeed, the 9th is refused.
	for i := 0; i < 8; i++ {
		connectOK(t, rt, "h1")
	}
	if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{}); err == nil {
		t.Fatal("9th session must be refused with the default max")
	} else {
		assertErrorCode(t, err, apperror.McpSessionLimit)
	}

	// idleTimeout defaulted to 10 minutes: 9 minutes is not idle, 10 is.
	// (DisposeAll permanently closes the runtime, so free the slots by
	// disconnecting each session instead.)
	for _, s := range rt.ListSessions() {
		rt.DisconnectSession(s.SessionID)
	}
	clk.advance(time.Minute) // ensure the clock has moved past the connects above
	sid := connectOK(t, rt, "h1")
	clk.advance(9 * time.Minute)
	if closed := rt.Reap(clk.now()); len(closed) != 0 {
		t.Fatalf("session reaped below the default 10m timeout: %v", closed)
	}
	clk.advance(time.Minute)
	if closed := rt.Reap(clk.now()); len(closed) != 1 || closed[0] != sid {
		t.Fatalf("Reap at 10m = %v, want %s", closed, sid)
	}
}

// TestListHostsDTO: list_hosts returns exactly the seven DTO fields, never a
// secret (private key path or credentials).
func TestListHostsDTO(t *testing.T) {
	store := newFakeHostStore(hosts.HostConfig{
		Id: "h1", Name: "lab", Host: "192.0.2.10", Port: 2222,
		Username: "user", AuthMethod: "privateKey",
		PrivateKeyPath: "C:\\secrets\\id_rsa", CredentialsSaved: true,
	})
	m := newFakeManager()
	rt := New(Deps{Hosts: store, Manager: m, SFTP: &fakeSFTP{}, MaxSessions: 2, IdleTimeout: time.Minute})

	got, err := rt.ListHosts()
	if err != nil {
		t.Fatalf("ListHosts: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListHosts = %+v", got)
	}
	want := HostDTO{ID: "h1", Name: "lab", Host: "192.0.2.10", Port: 2222, Username: "user", AuthMethod: "privateKey", CredentialsSaved: true}
	if got[0] != want {
		t.Fatalf("ListHosts[0] = %+v, want %+v (no secrets)", got[0], want)
	}
}

// TestGuestSessionsBeginAllowsUnregisteredId: GuestSessions lets RunCommand
// proceed on a session the runtime never ConnectHost'd; the manager then
// accepts or rejects the id. Without the flag, begin still returns
// SESSION_NOT_FOUND before any Exec.
func TestGuestSessionsBeginAllowsUnregisteredId(t *testing.T) {
	m := newFakeManager()
	m.live["gui-1"] = true
	m.execOut = "up 4 days"
	rt := New(Deps{
		Hosts: newFakeHostStore(testHost("h1", "lab")), Manager: m, SFTP: &fakeSFTP{},
		MaxSessions: 2, IdleTimeout: time.Minute, GuestSessions: true,
	})

	out, err := rt.RunCommand(context.Background(), "gui-1", "uptime", 0)
	if err != nil {
		t.Fatalf("guest RunCommand: %v", err)
	}
	if out != "up 4 days" {
		t.Fatalf("output = %q", out)
	}
	if len(m.execSessions) != 1 || m.execSessions[0] != "gui-1" {
		t.Fatalf("exec sessions = %v, want [gui-1]", m.execSessions)
	}

	locked := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	_, err = locked.RunCommand(context.Background(), "gui-1", "uptime", 0)
	assertErrorCode(t, err, apperror.SessionNotFound)
}

// TestGuestSessionsRefuseAfterDisposeAll: a closed guest runtime must not
// run tools against leftover GUI session ids.
func TestGuestSessionsRefuseAfterDisposeAll(t *testing.T) {
	m := newFakeManager()
	m.live["gui-1"] = true
	rt := New(Deps{
		Hosts: newFakeHostStore(testHost("h1", "lab")), Manager: m, SFTP: &fakeSFTP{},
		GuestSessions: true,
	})
	rt.DisposeAll()
	_, err := rt.RunCommand(context.Background(), "gui-1", "uptime", 0)
	assertErrorCode(t, err, apperror.SessionNotFound)
}

func TestGuestSessionsNilHostsReturnsCodedError(t *testing.T) {
	rt := New(Deps{GuestSessions: true})
	if _, err := rt.ListHosts(); err == nil {
		t.Fatal("ListHosts with nil Hosts must fail")
	} else {
		assertErrorCode(t, err, apperror.Unknown)
	}
	if _, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{}); err == nil {
		t.Fatal("ConnectHost with nil Hosts must fail")
	} else {
		assertErrorCode(t, err, apperror.Unknown)
	}
}

type blockingPermGate struct {
	entered chan struct{}
	release chan struct{}
}

func (g blockingPermGate) Ask(_ context.Context, _ permission.Request) (permission.Decision, error) {
	close(g.entered)
	<-g.release
	return permission.DecisionAllowOnce, nil
}

func TestAuthorizeProtectsSessionFromIdleReap(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	gate := blockingPermGate{entered: make(chan struct{}), release: make(chan struct{})}
	auth := permission.NewService(permission.ServiceDeps{Gate: gate})
	m := newFakeManager()
	m.execOut = "ok"
	rt := New(Deps{
		Hosts:       newFakeHostStore(testHost("h1", "lab")),
		Manager:     m,
		SFTP:        &fakeSFTP{},
		MaxSessions: 2,
		IdleTimeout: 5 * time.Minute,
		Clock:       func() time.Time { return now },
		Auth:        auth,
	})
	sid := connectOK(t, rt, "h1")

	errCh := make(chan error, 1)
	go func() {
		_, err := rt.Call(context.Background(), "run_command", map[string]any{
			"sessionId": sid, "command": "id",
		})
		errCh <- err
	}()
	<-gate.entered

	// Advance clock well past IdleTimeout; Reap must not close the session while
	// blocked in authorize().
	reaped := rt.Reap(now.Add(10 * time.Minute))
	if len(reaped) != 0 {
		close(gate.release)
		t.Fatalf("session reaped while blocked in authorize: %v", reaped)
	}
	close(gate.release)
	if err := <-errCh; err != nil {
		t.Fatalf("Call after authorize: %v", err)
	}
}

type headlessSpyManager struct {
	*fakeManager
	headlessCalls int
	connectCalls  int
}

func (m *headlessSpyManager) Connect(ctx context.Context, hostID string, opts sessions.ConnectOptions) (sessions.ConnectResult, error) {
	m.connectCalls++
	return m.fakeManager.Connect(ctx, hostID, opts)
}

func (m *headlessSpyManager) ConnectHeadless(ctx context.Context, hostID string, opts sessions.ConnectOptions) (sessions.ConnectResult, error) {
	m.headlessCalls++
	return m.fakeManager.Connect(ctx, hostID, opts)
}

func TestConnectHostUsesHeadlessManagerWhenSupported(t *testing.T) {
	m := &headlessSpyManager{fakeManager: newFakeManager()}
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)

	res, err := rt.ConnectHost(context.Background(), "h1", sessions.ConnectOptions{})
	if err != nil {
		t.Fatalf("ConnectHost: %v", err)
	}
	if res.SessionID == "" {
		t.Fatal("expected non-empty session id")
	}
	if m.headlessCalls != 1 || m.connectCalls != 0 {
		t.Fatalf("headlessCalls=%d connectCalls=%d, want 1 and 0", m.headlessCalls, m.connectCalls)
	}
}

func TestRuntimeConnectRejectsBlindTrust(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	for _, opts := range []sessions.ConnectOptions{{AcceptHostKey: true}, {AcceptHostKey: true, ExpectedFingerprint: "SHA256:  "}, {ExpectedFingerprint: "  "}} {
		if _, err := rt.ConnectHost(context.Background(), "h1", opts); err == nil || !strings.Contains(err.Error(), "expectedFingerprint") {
			t.Fatalf("opts %+v: %v", opts, err)
		}
	}
	if _, opts, _ := m.snapshot(); opts != (sessions.ConnectOptions{}) {
		t.Fatal("reached connection manager")
	}
}
