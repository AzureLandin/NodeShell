package sessions

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sshclient"
	"nodeshell/internal/sshtest"
)

// lockingObserver proves the callback runs without manager or batcher locks held.
func lockingObserver(t *testing.T, m **Manager, observe func(OutputSummary)) OutputObserver {
	t.Helper()
	return func(s OutputSummary) {
		done := make(chan bool, 1)
		go func() {
			mg := *m
			mg.HostID("missing")
			done <- true
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Errorf("observer ran with a manager lock held")
		}
		if observe != nil {
			observe(s)
		}
	}
}

func TestTerminalOutputSummaryOnceAndPrivacy(t *testing.T) {
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	const secret = "PRIVACY_TERMINAL_OUTPUT_SECRET"
	sink := &recordSink{}
	h := hosts.New(t.TempDir())
	k := knownhosts.New(t.TempDir())
	summaries := make(chan OutputSummary, 4)
	var m *Manager
	m = New(Deps{
		Hosts: h, HostKeys: k, Sink: sink,
		OutputObserver: lockingObserver(t, &m, func(s OutputSummary) { summaries <- s }),
	})
	hostID := addHost(t, h, "lab", srv.Addr, "user")
	host, port := splitHostPort(t, srv.Addr)
	if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	res, err := m.Connect(context.Background(), hostID, ConnectOptions{Password: secret})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if err := m.Write(res.SessionID, secret+"-data\n"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	waitFor(t, 3*time.Second, "echo data", func() bool {
		return strings.Contains(sink.dataJoined(), secret+"-data")
	})
	if err := m.Disconnect(res.SessionID); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if err := m.Disconnect(res.SessionID); err != nil {
		t.Fatalf("second Disconnect: %v", err)
	}
	m.DisposeAll()
	waitFor(t, 3*time.Second, "session closed", func() bool { return sink.count(EventSessionClosed) == 1 })
	var summary OutputSummary
	select {
	case summary = <-summaries:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for output summary")
	}
	select {
	case extra := <-summaries:
		t.Fatalf("duplicate output summary: %+v", extra)
	case <-time.After(30 * time.Millisecond):
	}
	if summary.Discarded || summary.ErrorCode != "" {
		t.Fatalf("normal summary outcome = %+v, want ok and not discarded", summary)
	}
	if summary.Duration < 0 || summary.Wait < 0 || summary.Sink < 0 ||
		summary.RecvBytes <= 0 || summary.EmitBytes <= 0 || summary.EmitBatches <= 0 ||
		summary.QueuePeak <= 0 || summary.QueueWaits < 0 {
		t.Fatalf("unexpected summary counters: %+v", summary)
	}
	rendered := fmt.Sprintf("%+v", summary)
	if strings.Contains(rendered, secret) || strings.Contains(rendered, res.SessionID) {
		t.Fatalf("summary leaked id or payload: %q", rendered)
	}
}

func TestTerminalOutputSummaryFaultAndQuietDiscard(t *testing.T) {
	t.Run("fault", func(t *testing.T) {
		const secret = "PRIVACY_TERMINAL_FAULT_SECRET"
		sink := &recordSink{}
		h := hosts.New(t.TempDir())
		hostID := addHost(t, h, "lab", "127.0.0.1:22", "user")
		summaries := make(chan OutputSummary, 1)
		conn := &secretFaultConn{secret: secret, done: make(chan struct{})}
		var m *Manager
		m = New(Deps{
			Hosts: h, Sink: sink,
			Connector: ConnectorFunc(func(context.Context, sshclient.Options) (Conn, error) {
				return conn, nil
			}),
			OutputObserver: lockingObserver(t, &m, func(s OutputSummary) { summaries <- s }),
		})
		if _, err := m.Connect(context.Background(), hostID, ConnectOptions{Password: "x"}); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		waitFor(t, 3*time.Second, "fault summary", func() bool { return len(summaries) == 1 })
		summary := <-summaries
		if summary.ErrorCode != apperror.Unknown || summary.Discarded {
			t.Fatalf("fault summary = %+v, want UNKNOWN error and not discarded", summary)
		}
		if strings.Contains(fmt.Sprintf("%+v", summary), secret) {
			t.Fatalf("fault summary leaked raw error: %+v", summary)
		}
	})

	t.Run("quiet discard", func(t *testing.T) {
		sink := &recordSink{}
		h := hosts.New(t.TempDir())
		hostID := addHost(t, h, "lab", "127.0.0.1:22", "user")
		summaries := make(chan OutputSummary, 2)
		conn := newGateTailConn("discarded-tail")
		var m *Manager
		m = New(Deps{
			Hosts: h, Sink: sink,
			Connector: ConnectorFunc(func(context.Context, sshclient.Options) (Conn, error) {
				return conn, nil
			}),
			OutputObserver: lockingObserver(t, &m, func(s OutputSummary) { summaries <- s }),
		})
		if _, err := m.Connect(context.Background(), hostID, ConnectOptions{Password: "x"}); err != nil {
			t.Fatalf("Connect: %v", err)
		}
		m.DisposeAll()
		m.DisposeAll()
		select {
		case summary := <-summaries:
			if !summary.Discarded || summary.ErrorCode != "" {
				t.Fatalf("quiet summary = %+v, want discarded without error", summary)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for quiet summary")
		}
		select {
		case extra := <-summaries:
			t.Fatalf("duplicate quiet summary: %+v", extra)
		case <-time.After(30 * time.Millisecond):
		}
		if got := sink.total(); got != 0 {
			t.Fatalf("quiet dispose emitted %d events, want 0", got)
		}
	})
}

func TestTerminalOutputSummaryDisabledAndHeadless(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		sink := &recordSink{}
		m, h, _ := newTestManager(t, t.TempDir(), sink)
		hostID := addHost(t, h, "lab", "127.0.0.1:22", "user")
		conn := newGateTailConn("disabled")
		m.connector = ConnectorFunc(func(context.Context, sshclient.Options) (Conn, error) { return conn, nil })
		res, err := m.Connect(context.Background(), hostID, ConnectOptions{Password: "x"})
		if err != nil {
			t.Fatalf("Connect: %v", err)
		}
		if sess := m.get(res.SessionID); sess == nil || !sess.outputStarted.IsZero() {
			t.Fatalf("disabled session must not record a start time: %+v", sess)
		}
		m.DisposeAll()
		if got := sink.total(); got != 0 {
			t.Fatalf("disabled quiet dispose emitted %d events, want 0", got)
		}
	})

	t.Run("headless", func(t *testing.T) {
		var called atomic.Int32
		h := hosts.New(t.TempDir())
		hostID := addHost(t, h, "lab", "127.0.0.1:22", "user")
		sink := &recordSink{}
		conn := &waitClosedConn{done: make(chan struct{})}
		m := New(Deps{
			Hosts: h, Sink: sink,
			Connector: ConnectorFunc(func(context.Context, sshclient.Options) (Conn, error) {
				return conn, nil
			}),
			OutputObserver: func(OutputSummary) { called.Add(1) },
		})
		if _, err := m.ConnectHeadless(context.Background(), hostID, ConnectOptions{Password: "x"}); err != nil {
			t.Fatalf("ConnectHeadless: %v", err)
		}
		m.DisposeAll()
		if got := called.Load(); got != 0 {
			t.Fatalf("headless session emitted %d summaries, want 0", got)
		}
	})
}

// secretFaultConn fails its output pump with a secret error and can be closed.
type secretFaultConn struct {
	secret string
	done   chan struct{}
}

func (c *secretFaultConn) Write([]byte) (int, error) { return 0, nil }
func (c *secretFaultConn) Resize(int, int) error     { return nil }
func (c *secretFaultConn) Wait() error               { <-c.done; return nil }
func (c *secretFaultConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return nil
}
func (c *secretFaultConn) Stdout() io.Reader   { return secretErrReader{secret: c.secret} }
func (c *secretFaultConn) Stderr() io.Reader   { return strings.NewReader("") }
func (c *secretFaultConn) Fingerprint() string { return "" }

type secretErrReader struct{ secret string }

func (r secretErrReader) Read([]byte) (int, error) { return 0, errors.New(r.secret) }

// waitClosedConn is a minimal headless connection whose Wait parks until Close.
type waitClosedConn struct{ done chan struct{} }

func (c *waitClosedConn) Write([]byte) (int, error) { return 0, nil }
func (c *waitClosedConn) Resize(int, int) error     { return nil }
func (c *waitClosedConn) Wait() error               { <-c.done; return nil }
func (c *waitClosedConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return nil
}
func (c *waitClosedConn) Stdout() io.Reader   { return nil }
func (c *waitClosedConn) Stderr() io.Reader   { return nil }
func (c *waitClosedConn) Fingerprint() string { return "" }
