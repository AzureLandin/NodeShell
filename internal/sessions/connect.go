package sessions

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/sshclient"
)

// Connect establishes a session for the host, returning once the SSH
// connection, PTY and shell are fully usable. The connect is registered
// in-flight so CancelConnect can abort it; a session that has already
// completed is never affected.
func (m *Manager) Connect(ctx context.Context, hostID string, opts ConnectOptions) (ConnectResult, error) {
	return m.connect(ctx, hostID, opts, false)
}

// ConnectHeadless establishes a headless SSH session without opening an
// interactive PTY or shell, suitable for non-interactive exec and SFTP.
func (m *Manager) ConnectHeadless(ctx context.Context, hostID string, opts ConnectOptions) (ConnectResult, error) {
	return m.connect(ctx, hostID, opts, true)
}

func (m *Manager) connect(ctx context.Context, hostID string, opts ConnectOptions, noShell bool) (ConnectResult, error) {
	connectCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	connectID := m.uuid()

	// Register in-flight before any blocking host/credential lookup so
	// CancelConnect and DisposeAll can abort the attempt from its first step.
	// The closing gate and registration share one critical section with
	// DisposeAll.
	m.mu.Lock()
	if rejectErr := m.connectRejectedLocked(ctx, connectCtx); rejectErr != nil {
		m.mu.Unlock()
		return ConnectResult{}, rejectErr
	}
	m.inflight[connectID] = cancel
	m.mu.Unlock()

	// published records that the attempt won the publish gate; successful
	// attempts leave their entry deleted and are detached from CancelConnect.
	// Failed/rejected attempts always unregister; cancel always releases the
	// attempt context (including on success).
	published := false
	defer func() {
		if published {
			return
		}
		m.mu.Lock()
		delete(m.inflight, connectID)
		m.mu.Unlock()
	}()

	host, sshOpts, err := m.resolveConnectOptions(ctx, connectCtx, hostID, opts, noShell)
	if err != nil {
		return ConnectResult{}, err
	}

	conn, err := m.connector.Connect(connectCtx, sshOpts)
	if err != nil {
		// An erroneous connector result is not ours to close (Go convention);
		// cancellation still wins if the attempt was aborted mid-dial.
		if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
			return ConnectResult{}, ctxErr
		}
		return ConnectResult{}, err
	}
	if isNilConn(conn) {
		if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
			return ConnectResult{}, ctxErr
		}
		return ConnectResult{}, &Error{Code: apperror.Unknown, Message: "Connection failed"}
	}
	// A connector that ignores cancellation can still return a live conn; the
	// local cleanup closes it exactly once unless publication transfers
	// ownership to the session.
	defer func() {
		if !published {
			_ = conn.Close()
		}
	}()
	if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
		return ConnectResult{}, ctxErr
	}

	fp := conn.Fingerprint()
	if err := checkHostKeyFingerprint(opts, fp); err != nil {
		return ConnectResult{}, err
	}
	headless := noShell || (conn.Stdout() == nil && conn.Stderr() == nil)
	sessionID := m.uuid()

	// acceptHostKey is remembered only now that the SSH connection AND the
	// PTY shell succeeded — an auth failure never pollutes the trust store. A
	// failed remember is an observable connect failure: the accepted key was
	// not persisted, so the session must not be handed out. Remember does disk
	// IO, so it runs outside the manager lock; cancellation before it starts is
	// rejected up front, and cancellation after it was dispatched lets the
	// write finish but suppresses publication below.
	if err := m.rememberAcceptedHostKey(ctx, connectCtx, host, fp, opts); err != nil {
		return ConnectResult{}, err
	}

	// Commit session publication under the same lock as the closing gate and
	// cancellation checks: CancelConnect/DisposeAll either wins first (this
	// attempt is rejected before publish) or sees no in-flight entry because
	// the session was already established. A rejected attempt never constructs
	// a batcher, so none can survive it.
	m.mu.Lock()
	if rejectErr := m.connectRejectedLocked(ctx, connectCtx); rejectErr != nil {
		m.mu.Unlock()
		return ConnectResult{}, rejectErr
	}
	var outputStarted time.Time
	if !headless && m.outputObserver != nil {
		outputStarted = m.startOutputClock()
	}
	sess := &Session{
		manager:       m,
		ID:            sessionID,
		hostID:        hostID,
		conn:          conn,
		outputStarted: outputStarted,
	}
	if !headless {
		sess.batcher = newSessionBatcher(func(data []byte) {
			m.sink.Emit(EventSessionData, DataEvent{SessionID: sess.ID, Data: string(data)})
		})
	}
	delete(m.inflight, connectID)
	published = true
	m.sessions[sess.ID] = sess
	m.mu.Unlock()

	startSessionPumps(m, sess, conn, headless)

	// Wait pump: a remote close or transport failure ends the session once.
	// Wait can return (exit-status received) while the tail of the stream is
	// still in flight, so the end path drains the pumps before it closes the
	// batcher.
	go func() {
		err := conn.Wait()
		sess.pumps.Wait() // never close the batcher ahead of the output pumps
		m.waitEnd(sess, err)
	}()

	return ConnectResult{SessionID: sess.ID}, nil
}

// resolveConnectOptions reads the host config and stored credentials, applying
// cancellation gates after each blocking lookup before producing the SSH
// dial options.
func (m *Manager) resolveConnectOptions(ctx, connectCtx context.Context, hostID string, opts ConnectOptions, noShell bool) (hosts.HostConfig, sshclient.Options, error) {
	host, ok, err := m.hostsByID(hostID)
	if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
		return hosts.HostConfig{}, sshclient.Options{}, ctxErr
	}
	if err != nil {
		return hosts.HostConfig{}, sshclient.Options{}, err
	}
	if !ok {
		return hosts.HostConfig{}, sshclient.Options{}, &Error{Code: apperror.HostNotFound, Message: fmt.Sprintf("Host not found: %s", hostID)}
	}

	sshOpts := sshclient.Options{
		Host:                host.Host,
		Port:                host.Port,
		Username:            host.Username,
		AuthMethod:          host.AuthMethod,
		Password:            opts.Password,
		PrivateKeyPath:      host.PrivateKeyPath,
		AcceptHostKey:       opts.AcceptHostKey,
		ExpectedFingerprint: opts.ExpectedFingerprint,
		HostKeys:            m.hostKeys,
		NoShell:             noShell,
	}
	// Credentials: only an actual keyring hit is used; the persisted
	// credentialsSaved flag is ignored (a stale flag must never decide the
	// lookup). Options password wins over the stored one.
	if m.creds != nil {
		secrets, found, err := m.creds.Get(hostID)
		if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
			return hosts.HostConfig{}, sshclient.Options{}, ctxErr
		}
		if err != nil {
			return hosts.HostConfig{}, sshclient.Options{}, err
		}
		if found {
			if sshOpts.Password == "" {
				sshOpts.Password = secrets.Password
			}
			sshOpts.PrivateKey = secrets.PrivateKey
		}
	}
	if sshOpts.PrivateKey == "" && sshOpts.PrivateKeyPath != "" {
		sshOpts.KeyReader = m.readKey
	}
	if ctxErr := connectAttemptError(ctx, connectCtx); ctxErr != nil {
		return hosts.HostConfig{}, sshclient.Options{}, ctxErr
	}
	return host, sshOpts, nil
}

// checkHostKeyFingerprint enforces an explicit expected fingerprint when the
// caller supplied one.
func checkHostKeyFingerprint(opts ConnectOptions, fp string) error {
	if opts.ExpectedFingerprint == "" {
		return nil
	}
	want := sshclient.NormalizeFingerprint(opts.ExpectedFingerprint)
	if want == "" || fp != want {
		return &sshclient.Error{Code: apperror.HostKeyUnknown, Message: "Host key does not match the expected fingerprint", Fingerprint: fp}
	}
	return nil
}

// rememberAcceptedHostKey persists a newly accepted host key under the closing
// gate before Remember does disk IO; the caller's cleanup closes the live
// connection on any error.
func (m *Manager) rememberAcceptedHostKey(ctx, connectCtx context.Context, host hosts.HostConfig, fp string, opts ConnectOptions) error {
	if !opts.AcceptHostKey || fp == "" {
		return nil
	}
	m.mu.Lock()
	rejectErr := m.connectRejectedLocked(ctx, connectCtx)
	m.mu.Unlock()
	if rejectErr != nil {
		return rejectErr
	}
	return m.hostKeys.Remember(host.Host, host.Port, fp)
}

// startSessionPumps launches one reader goroutine per non-nil output stream;
// both feed the session batcher, whose mutex preserves per-stream order.
func startSessionPumps(m *Manager, sess *Session, conn Conn, headless bool) {
	if headless {
		return
	}
	if r := conn.Stdout(); r != nil {
		sess.pumps.Add(1)
		go m.pump(sess, r)
	}
	if r := conn.Stderr(); r != nil {
		sess.pumps.Add(1)
		go m.pump(sess, r)
	}
}

// connectRejectedLocked maps the manager gate and attempt context onto the
// stable coded error rejecting this attempt, or nil when it may proceed.
// Callers hold m.mu so the closing gate and publication share one lock.
func (m *Manager) connectRejectedLocked(callerCtx, connectCtx context.Context) error {
	if m.closing {
		return &Error{Code: apperror.Cancelled, Message: "Connection cancelled"}
	}
	return connectAttemptError(callerCtx, connectCtx)
}

// isNilConn reports whether conn is nil, including a typed nil concrete
// pointer wrapped in a non-nil Conn interface (the ConnectorFunc signature
// can produce one when a concrete Connect returns a nil *Session on error).
func isNilConn(conn Conn) bool {
	if conn == nil {
		return true
	}
	v := reflect.ValueOf(conn)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// connectAttemptError returns the stable coded error for a cancelled or
// expired attempt context, checking the caller context as well as the
// per-attempt child so a deadline is observed even before propagation lands.
func connectAttemptError(callerCtx, connectCtx context.Context) error {
	if err := connectCtx.Err(); err != nil {
		return connectContextError(err)
	}
	if err := callerCtx.Err(); err != nil {
		return connectContextError(err)
	}
	return nil
}

// connectContextError maps a context error onto the stable coded error
// returned by Connect.
func connectContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &Error{Code: apperror.Timeout, Message: "Connection timed out"}
	}
	return &Error{Code: apperror.Cancelled, Message: "Connection cancelled"}
}

// hostsByID resolves the host config. A nil Hosts dependency (uninitialised
// manager) is an observable error, never fake success.
func (m *Manager) hostsByID(hostID string) (hosts.HostConfig, bool, error) {
	if m.hosts == nil {
		return hosts.HostConfig{}, false, errUnavailable
	}
	return m.hosts.GetByID(hostID)
}

// errUnavailable is returned when the manager was not wired with a hosts
// store (startup failure), so calls fail observably.
var errUnavailable = errors.New("nodeshell: sessions not initialised")
