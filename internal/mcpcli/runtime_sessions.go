package mcpcli

import (
	"context"
	"fmt"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sshclient"
)

// ListSessions returns the session array in insertion order (TS Map
// semantics), deterministic under concurrency.
func (r *Runtime) ListSessions() []SessionDTO {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SessionDTO, 0, len(r.order))
	for _, id := range r.order {
		m, ok := r.meta[id]
		if !ok {
			continue
		}
		out = append(out, SessionDTO{SessionID: m.sessionID, HostID: m.hostID, Title: m.title})
	}
	return out
}

// ConnectHost reserves a session slot, connects through the manager and
// records the metadata. The password/acceptHostKey options reach the manager
// verbatim (which resolves saved credentials itself); the runtime never reads
// or stores plaintext credentials.
func (r *Runtime) ConnectHost(ctx context.Context, hostID string, opts sessions.ConnectOptions) (ConnectResult, error) {
	if (opts.AcceptHostKey || opts.ExpectedFingerprint != "") && sshclient.NormalizeFingerprint(opts.ExpectedFingerprint) == "" {
		return ConnectResult{}, toolArgError("connect_host", fmt.Errorf("expectedFingerprint must contain a verified fingerprint"))
	}
	if r.hosts == nil {
		return ConnectResult{}, &Error{Code: apperror.Unknown, Message: "Host store is not initialised"}
	}
	if r.manager == nil {
		return ConnectResult{}, &Error{Code: apperror.Unknown, Message: "Session manager is not initialised"}
	}
	if err := r.reserve(); err != nil {
		return ConnectResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			r.releaseReserve()
		}
	}()

	host, ok, err := r.hosts.GetByID(hostID)
	if err != nil {
		return ConnectResult{}, err
	}
	if !ok {
		return ConnectResult{}, &Error{Code: apperror.HostNotFound, Message: fmt.Sprintf("Host not found: %s", hostID)}
	}
	var res sessions.ConnectResult
	if hm, ok := r.manager.(HeadlessSessionManager); ok {
		res, err = hm.ConnectHeadless(ctx, hostID, opts)
	} else {
		res, err = r.manager.Connect(ctx, hostID, opts)
	}
	if err != nil {
		return ConnectResult{}, err
	}
	title := host.Username + "@" + host.Host
	now := r.clock()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		r.discardLateConnect(res.SessionID)
		return ConnectResult{}, &Error{Code: apperror.Cancelled, Message: "Runtime is shut down"}
	}
	if r.tombstones[res.SessionID] {
		delete(r.tombstones, res.SessionID)
		r.mu.Unlock()
		r.discardLateConnect(res.SessionID)
		return ConnectResult{}, &Error{Code: apperror.Unknown, Message: "Connection closed during setup"}
	}
	r.meta[res.SessionID] = &sessionMeta{
		sessionID: res.SessionID,
		hostID:    hostID,
		title:     title,
		lastUsed:  now,
	}
	r.order = append(r.order, res.SessionID)
	r.pending--
	committed = true
	r.mu.Unlock()
	return ConnectResult{SessionID: res.SessionID, Title: title}, nil
}

// discardLateConnect tears down a session whose metadata was never inserted
// (runtime closed or closed during setup): the manager connection is closed
// and any SFTP handle disposed, never under mu. The session is marked as a
// locally closing session first so the synchronous session:closed emitted by
// Disconnect is not tombstoned (the metadata was never inserted and ids are
// never reused).
func (r *Runtime) discardLateConnect(sessionID string) {
	r.sftpDispose(sessionID)
	if r.manager == nil {
		return
	}
	r.mu.Lock()
	r.localClosing[sessionID] = true
	r.mu.Unlock()
	r.manager.Disconnect(sessionID)
	r.mu.Lock()
	delete(r.localClosing, sessionID)
	r.mu.Unlock()
}

// reserve atomically books one session slot; the limit counts both
// established sessions and in-flight connects, so concurrent connects can
// never overshoot. A closed runtime (DisposeAll) refuses every connect.
func (r *Runtime) reserve() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return &Error{Code: apperror.Cancelled, Message: "Runtime is shut down"}
	}
	if len(r.meta)+r.pending >= r.maxSess {
		return &Error{Code: apperror.McpSessionLimit, Message: fmt.Sprintf("Too many MCP sessions (max %d); disconnect one first", r.maxSess)}
	}
	r.pending++
	return nil
}

// releaseReserve frees a pending slot after a failed connect.
func (r *Runtime) releaseReserve() {
	r.mu.Lock()
	if r.pending > 0 {
		r.pending--
	}
	r.mu.Unlock()
}

// DisconnectSession ends the session; unknown ids are a silent no-op.
func (r *Runtime) DisconnectSession(sessionID string) {
	r.disconnectSession(sessionID)
}

// disconnectSession removes the metadata and tears the session down. The
// session is marked as a locally closing session before the manager call, so
// the manager's synchronous session:closed event is never tombstoned (ids are
// never reused); if the manager emits no event, the mark is cleaned up right
// after Disconnect returns. No lock is held across the manager call.
func (r *Runtime) disconnectSession(sessionID string) {
	r.mu.Lock()
	_, ok := r.meta[sessionID]
	if ok {
		r.dropLocked(sessionID)
		r.localClosing[sessionID] = true
	}
	r.mu.Unlock()
	if !ok {
		return
	}
	r.sftpDispose(sessionID)
	if r.manager != nil {
		r.manager.Disconnect(sessionID)
	}
	r.mu.Lock()
	delete(r.localClosing, sessionID)
	r.mu.Unlock()
}

// dropLocked removes the metadata. The caller must hold mu.
func (r *Runtime) dropLocked(sessionID string) {
	delete(r.meta, sessionID)
	for i, id := range r.order {
		if id == sessionID {
			r.order = append(r.order[:i], r.order[i+1:]...)
			return
		}
	}
}

// begin marks a session busy for one tool operation and refreshes lastUsed
// (operation start). The returned function ends the operation (busy -1,
// lastUsed refreshed again). A missing session — or one the reaper has
// already selected — is SESSION_NOT_FOUND, so an operation can never start
// on a session whose teardown has been decided.
func (r *Runtime) begin(sessionID string) (func(), error) {
	r.mu.Lock()
	m, ok := r.meta[sessionID]
	if !ok {
		guest := r.guest && !r.closed
		r.mu.Unlock()
		if guest {
			return func() {}, nil
		}
		return nil, &Error{Code: apperror.SessionNotFound, Message: fmt.Sprintf("Session not found: %s", sessionID)}
	}
	if m.reaping {
		r.mu.Unlock()
		return nil, &Error{Code: apperror.SessionNotFound, Message: fmt.Sprintf("Session not found: %s", sessionID)}
	}
	m.busyCount++
	m.lastUsed = r.clock()
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if cur, ok := r.meta[sessionID]; ok {
			cur.busyCount--
			cur.lastUsed = r.clock()
		}
		r.mu.Unlock()
	}, nil
}

// Reap closes every session idle for at least the idle timeout with no
// in-flight operation, returning the closed ids in insertion order. now is
// injectable for tests. Candidates are marked reaping under the lock before
// any teardown: a begin() after the mark is refused, so a busy session is
// never torn down (busy sessions are never marked) and a session is never
// torn down under an operation that starts after the reap decision.
func (r *Runtime) Reap(now time.Time) []string {
	r.mu.Lock()
	var ids []string
	for _, id := range r.order {
		m, ok := r.meta[id]
		if !ok || m.busyCount > 0 || m.reaping {
			continue
		}
		if now.Sub(m.lastUsed) >= r.idleTmo {
			m.reaping = true
			ids = append(ids, id)
		}
	}
	r.mu.Unlock()
	for _, id := range ids {
		r.disconnectSession(id)
	}
	return ids
}

// StartReaper spawns the idle-reap loop at the given interval (default 15s).
// Idempotent: a running loop is never replaced, and a closed runtime (after
// DisposeAll) refuses to start one. The closed check and the generation
// publish both run under reapMu (reapMu before mu), so a DisposeAll cannot
// slip between them: either it sets closed before the publish (StartReaper
// then refuses) or it publishes first (DisposeAll then detaches and joins the
// loop). No reap loop can survive a closed runtime.
func (r *Runtime) StartReaper(interval time.Duration) {
	if interval <= 0 {
		interval = DefaultReapInterval
	}
	r.reapMu.Lock()
	defer r.reapMu.Unlock()
	if r.reap != nil {
		return
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return
	}
	if r.beforeReaperPublish != nil {
		r.beforeReaperPublish()
	}
	gen := &reaperGen{stop: make(chan struct{}), done: make(chan struct{})}
	gen.wg.Add(1)
	r.reap = gen
	go func() {
		defer gen.wg.Done()
		defer close(gen.done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				r.Reap(r.clock())
			case <-gen.stop:
				return
			}
		}
	}()
}

// StopReaper stops and joins the reap loop. Idempotent and safe to call
// concurrently: ownership of the generation (stop/done/wg) is detached
// atomically under reapMu, so exactly one caller closes the stop channel and
// waits; every other caller sees nothing to stop and returns.
func (r *Runtime) StopReaper() {
	r.reapMu.Lock()
	gen := r.reap
	r.reap = nil
	r.reapMu.Unlock()
	if gen == nil {
		return
	}
	close(gen.stop)
	<-gen.done
	gen.wg.Wait()
}

// DisposeAll closes the runtime, stops and joins the reaper, then disconnects
// every session and disposes its SFTP handle. Idempotent and safe to call
// concurrently. The closed gate is set before the snapshot, so an in-flight
// connect that completes afterwards is torn down instead of resurrecting a
// session. The generation detach runs under reapMu (reapMu before mu, same
// order as StartReaper), so a concurrent StartReaper either sees closed and
// refuses to publish or publishes first and is detached and joined here — the
// loop can never be left running after DisposeAll returns.
func (r *Runtime) DisposeAll() {
	r.reapMu.Lock()
	r.mu.Lock()
	r.closed = true
	ids := make([]string, 0, len(r.order))
	ids = append(ids, r.order...)
	r.mu.Unlock()
	gen := r.reap
	r.reap = nil
	r.reapMu.Unlock()
	if gen != nil {
		close(gen.stop)
		<-gen.done
		gen.wg.Wait()
	}
	for _, id := range ids {
		r.disconnectSession(id)
	}
}
