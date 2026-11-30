// Package tunnel owns on-demand SSH local port forwards: discover remote
// TCP listeners, bind 127.0.0.1, and copy bytes over direct-tcpip. It never
// touches Wails — the App wires the session execer/dialer.
package tunnel

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"

	"nodeshell/internal/apperror"
)

const discoverTimeout = 12 * time.Second

// defaultDialTimeout bounds one direct-tcpip dial. Without it a half-open
// network leaves a forward goroutine blocked in Dial forever, holding the
// accepted local connection open past Stop.
const defaultDialTimeout = 10 * time.Second

// defaultMaxConns caps concurrent forwarded connections per tunnel so one
// tunnel cannot exhaust the process file-descriptor budget.
const defaultMaxConns = 64

const localHost = "127.0.0.1"

// Tunnel is one live local forward (matches the frontend DTO).
type Tunnel struct {
	ID         string `json:"id"`
	SessionID  string `json:"sessionId"`
	LocalHost  string `json:"localHost"`
	LocalPort  int    `json:"localPort"`
	RemoteAddr string `json:"remoteAddr"`
	RemotePort int    `json:"remotePort"`
}

// Error carries a stable code. Messages never include remote paths.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

func errf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Execer runs one remote command over a session (production: *sessions.Manager).
type Execer interface {
	Exec(sessionID string, ctx context.Context, command string, timeout time.Duration) (string, error)
}

// Dialer opens a TCP connection through the session (direct-tcpip).
type Dialer interface {
	Dial(sessionID, network, addr string) (net.Conn, error)
}

// Ready reports whether the session can accept a forwarded connection.
type Ready interface {
	CanDial(sessionID string) error
}

// ListenFunc is the local bind seam; production is net.Listen.
type ListenFunc func(network, address string) (net.Listener, error)

// Deps wires a Service. Listen/UUID default to net.Listen and uuid.NewString;
// DialTimeout defaults to 10s and MaxConnsPerTunnel to 64.
type Deps struct {
	Execer Execer
	Dialer Dialer
	Ready  Ready
	Listen ListenFunc
	UUID   func() string
	// DialTimeout bounds each outbound forward dial; zero means the default.
	DialTimeout time.Duration
	// MaxConnsPerTunnel caps concurrently forwarded connections per tunnel;
	// zero means the default. Excess connections are closed immediately.
	MaxConnsPerTunnel int
}

// Service tracks per-session local listeners.
//
// Lifetime model (mirrors internal/sessions): every tunnel carries the
// session generation captured at Start time. Dispose bumps the session's
// generation, so an in-flight Start that bound its listener after the
// session went away aborts instead of resurrecting a dead session, and
// accept/forward callbacks re-validate their generation before and after
// dialling — a stale callback can never touch a new session's tunnel.
// Concurrent Starts for the same session+endpoint collapse onto one
// in-flight call under the mutex, so only one listener is ever bound.
//
// Connection model: closing a listener does not tear down the forwards it
// already accepted, so every tunnel also tracks its live net.Conns under mu.
// Stop/Dispose/DisposeAll close the listener and then the tracked conns, which
// unblocks both io.Copy legs immediately instead of leaking goroutines and
// file descriptors until the peer notices.
type Service struct {
	execer Execer
	dialer Dialer
	ready  Ready
	listen ListenFunc
	uuid   func() string

	dialTimeout time.Duration
	maxConns    int

	mu      sync.Mutex
	tunnels map[string]*live
	// sessGen is the per-session lifetime revision, bumped by Dispose.
	sessGen map[string]uint64
	// starting collapses concurrent Starts for the same endpoint onto a
	// single bind. Guarded by mu: check-and-set is synchronous, so a
	// duplicate Start can never slip through and bind a second listener.
	starting map[string]*startCall
	// nextGen mints tunnel generations; a stale callback's generation
	// never matches a re-created tunnel.
	nextGen uint64
	closed  bool
}

type live struct {
	info Tunnel
	ln   net.Listener
	// gen identifies this tunnel incarnation; sessGen is the session
	// lifetime revision captured when it was started.
	gen     uint64
	sessGen uint64
	// conns holds every accepted/dialled connection of this tunnel so a
	// teardown can close them; active counts admitted forwards against the
	// per-tunnel cap. Both are guarded by Service.mu.
	conns  map[net.Conn]struct{}
	active int
}

// startCall is the singleflight record for one in-flight Start.
type startCall struct {
	done chan struct{}
	info Tunnel
	err  error
}

// startKey is the Start dedup identity: one tunnel per session+endpoint.
func startKey(sessionID, remoteAddr string, remotePort int) string {
	return sessionID + "\x00" + remoteAddr + "\x00" + strconv.Itoa(remotePort)
}

// New constructs a Service. Execer and Dialer are required for Discover/Start.
func New(d Deps) *Service {
	listen := d.Listen
	if listen == nil {
		listen = net.Listen
	}
	id := d.UUID
	if id == nil {
		id = uuid.NewString
	}
	return &Service{
		execer:      d.Execer,
		dialer:      d.Dialer,
		ready:       d.Ready,
		listen:      listen,
		uuid:        id,
		dialTimeout: durationOrDefault(d.DialTimeout, defaultDialTimeout),
		maxConns:    connLimitOrDefault(d.MaxConnsPerTunnel),
		tunnels:     make(map[string]*live),
		sessGen:     make(map[string]uint64),
		starting:    make(map[string]*startCall),
	}
}

func durationOrDefault(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

func connLimitOrDefault(n int) int {
	if n <= 0 {
		return defaultMaxConns
	}
	return n
}

// Discover lists remote TCP listeners for the session.
func (s *Service) Discover(ctx context.Context, sessionID string) ([]Listener, error) {
	if s.execer == nil {
		return nil, errf(apperror.Unknown, "Port discovery is not initialised")
	}
	out, err := s.execer.Exec(sessionID, ctx, DiscoverCommand, discoverTimeout)
	if err != nil {
		return nil, err
	}
	list := ParseListeners(out)
	if list == nil {
		list = []Listener{}
	}
	return list, nil
}

// Start binds 127.0.0.1 (preferring the remote port, else an ephemeral port)
// and forwards accepted connections to remoteAddr:remotePort over SSH.
//
// Dedup is synchronous: an identical live tunnel is returned as-is, and a
// concurrent Start for the same session+endpoint joins the in-flight bind
// instead of binding a second listener. A bind that finishes after its
// session was disposed never resurrects the session — the listener is
// closed and a SESSION_NOT_FOUND error is returned.
func (s *Service) Start(sessionID, remoteAddr string, remotePort int) (Tunnel, error) {
	if err := s.validateStart(sessionID, remotePort); err != nil {
		return Tunnel{}, err
	}
	key := startKey(sessionID, remoteAddr, remotePort)
	call, bindGen, done, info, err := s.claimStart(sessionID, remoteAddr, remotePort, key)
	if done {
		return info, err
	}

	info, entry, bindErr := s.bind(sessionID, remoteAddr, remotePort)
	info, owned, err := s.publishStart(sessionID, key, call, bindGen, info, entry, bindErr)
	if err != nil || owned == nil {
		return info, err
	}
	go s.acceptLoop(owned)
	return info, nil
}

// validateStart runs the checks that need no shared state. It is split out of
// Start to keep the coordination path readable (and gocyclo bounded).
func (s *Service) validateStart(sessionID string, remotePort int) error {
	if remotePort <= 0 || remotePort > 65535 {
		return errf(apperror.Unknown, "Invalid remote port")
	}
	if s.dialer == nil {
		return errf(apperror.Unknown, "Port forwarding is not initialised")
	}
	if s.ready != nil {
		if err := s.ready.CanDial(sessionID); err != nil {
			return err
		}
	}
	return nil
}

// claimStart resolves the synchronous dedup guard under the mutex: a live hit
// or an in-flight Start for the same endpoint completes immediately (done),
// otherwise the caller owns the singleflight record and bind generation.
func (s *Service) claimStart(sessionID, remoteAddr string, remotePort int, key string) (call *startCall, bindGen uint64, done bool, info Tunnel, err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, 0, true, Tunnel{}, errf(apperror.Cancelled, "Port forwarding is shutting down")
	}
	if dup := s.findLiveLocked(sessionID, remoteAddr, remotePort); dup != nil {
		out := dup.info
		s.mu.Unlock()
		return nil, 0, true, out, nil
	}
	if inFlight, ok := s.starting[key]; ok {
		s.mu.Unlock()
		<-inFlight.done
		return nil, 0, true, inFlight.info, inFlight.err
	}
	call = &startCall{done: make(chan struct{})}
	s.starting[key] = call
	bindGen = s.sessGen[sessionID]
	s.mu.Unlock()
	return call, bindGen, false, Tunnel{}, nil
}

// publishStart validates a finished bind against the session lifetime and
// publishes the tunnel (or discards it as a duplicate). It returns the
// entry the caller must serve only when this Start owns the new tunnel;
// owned is nil for a duplicate or a rejected bind.
func (s *Service) publishStart(sessionID, key string, call *startCall, bindGen uint64, info Tunnel, entry *live, bindErr error) (Tunnel, *live, error) {
	duplicate := false
	s.mu.Lock()
	err := bindErr
	if err == nil {
		switch {
		case s.closed:
			err = errf(apperror.Cancelled, "Port forwarding is shutting down")
		case s.sessGen[sessionID] != bindGen:
			err = errf(apperror.SessionNotFound, "Session not found: %s", sessionID)
		default:
			if dup := s.findLiveLocked(sessionID, info.RemoteAddr, info.RemotePort); dup != nil {
				// Another Start published the same endpoint while we were
				// binding: keep the existing tunnel and discard ours.
				info, duplicate = dup.info, true
			}
		}
	}
	if err != nil {
		delete(s.starting, key)
		call.err = err
		close(call.done)
		s.mu.Unlock()
		if entry != nil {
			_ = entry.ln.Close()
		}
		return Tunnel{}, nil, err
	}
	if duplicate {
		call.info = info
		delete(s.starting, key)
		close(call.done)
		s.mu.Unlock()
		_ = entry.ln.Close()
		return info, nil, nil
	}
	s.nextGen++
	entry.gen = s.nextGen
	entry.sessGen = bindGen
	entry.info = info
	s.tunnels[info.ID] = entry
	call.info = info
	delete(s.starting, key)
	close(call.done)
	s.mu.Unlock()
	return info, entry, nil
}

// bind does the blocking listener setup outside the mutex: it never touches
// shared state, so a session switch mid-bind is detected by the caller via
// the captured generation.
func (s *Service) bind(sessionID, remoteAddr string, remotePort int) (Tunnel, *live, error) {
	ln, err := s.listen("tcp", net.JoinHostPort(localHost, strconv.Itoa(remotePort)))
	if err != nil {
		ln, err = s.listen("tcp", net.JoinHostPort(localHost, "0"))
		if err != nil {
			return Tunnel{}, nil, errf(apperror.Unknown, "Failed to listen on a local port")
		}
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return Tunnel{}, nil, errf(apperror.Unknown, "Failed to listen on a local port")
	}

	info := Tunnel{
		ID:         s.uuid(),
		SessionID:  sessionID,
		LocalHost:  localHost,
		LocalPort:  tcpAddr.Port,
		RemoteAddr: remoteAddr,
		RemotePort: remotePort,
	}
	return info, &live{info: info, ln: ln, conns: map[net.Conn]struct{}{}}, nil
}

// findLiveLocked returns the live tunnel bound to session+endpoint, or nil.
// Callers must hold mu.
func (s *Service) findLiveLocked(sessionID, remoteAddr string, remotePort int) *live {
	for _, l := range s.tunnels {
		if l.info.SessionID == sessionID && l.info.RemoteAddr == remoteAddr && l.info.RemotePort == remotePort {
			return l
		}
	}
	return nil
}

// isLive reports whether the tunnel incarnation is still the registered one
// under its session generation. Stale accept/forward callbacks check this
// before and after dialling so they can never observe or affect a new
// session's tunnel.
func (s *Service) isLive(entry *live) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isLiveLocked(entry)
}

// isLiveLocked is isLive for callers already holding mu.
func (s *Service) isLiveLocked(entry *live) bool {
	if s.closed || s.sessGen[entry.info.SessionID] != entry.sessGen {
		return false
	}
	cur, ok := s.tunnels[entry.info.ID]
	return ok && cur == entry && cur.gen == entry.gen
}

// admit registers an accepted local connection and takes one concurrency
// slot. current is false when the tunnel incarnation is gone, in which case
// the caller must stop accepting; a live tunnel at its cap refuses the
// connection while staying open.
func (s *Service) admit(entry *live, local net.Conn) (admitted, current bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isLiveLocked(entry) {
		return false, false
	}
	if entry.active >= s.maxConns {
		return false, true
	}
	entry.active++
	entry.conns[local] = struct{}{}
	return true, true
}

// track adds the dialled remote side to the tunnel's connection set. It
// reports false when the tunnel died while Dial was in flight; the caller
// then closes the connection without copying.
func (s *Service) track(entry *live, remote net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.isLiveLocked(entry) {
		return false
	}
	entry.conns[remote] = struct{}{}
	return true
}

// releaseConn unregisters one connection; endSlot also frees the forward's
// concurrency slot once the whole forward has finished.
func (s *Service) releaseConn(entry *live, c net.Conn, endSlot bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(entry.conns, c)
	if endSlot && entry.active > 0 {
		entry.active--
	}
}

func (s *Service) acceptLoop(entry *live) {
	dialTo := DialAddr(entry.info.RemoteAddr, entry.info.RemotePort)
	for {
		local, err := entry.ln.Accept()
		if err != nil {
			return
		}
		admitted, current := s.admit(entry, local)
		if !current {
			_ = local.Close()
			return
		}
		if !admitted {
			// Per-tunnel cap reached: refuse the new connection without
			// touching the established ones.
			_ = local.Close()
			continue
		}
		go s.forward(entry, local, dialTo)
	}
}

func (s *Service) forward(entry *live, local net.Conn, dialTo string) {
	defer func() {
		_ = local.Close()
		s.releaseConn(entry, local, true)
	}()
	if !s.isLive(entry) {
		return
	}
	remote, err := s.dial(entry.info.SessionID, dialTo)
	if err != nil {
		return
	}
	defer func() {
		_ = remote.Close()
		s.releaseConn(entry, remote, false)
	}()
	if !s.track(entry, remote) {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(local, remote)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(remote, local)
		done <- struct{}{}
	}()
	<-done
	_ = local.Close()
	_ = remote.Close()
	<-done
}

// dial opens the remote side under a bounded timeout. Dialer has no context,
// so the timeout cannot abort the in-flight dial itself; it makes forward
// stop waiting and releases the accepted local connection, and a late
// arrival is closed rather than leaked.
func (s *Service) dial(sessionID, addr string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := s.dialer.Dial(sessionID, "tcp", addr)
		ch <- result{conn: conn, err: err}
	}()
	timer := time.NewTimer(s.dialTimeout)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-timer.C:
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, errf(apperror.Timeout, "Port forward dial timed out")
	}
}

// Stop closes one tunnel and every connection forwarded through it. Unknown
// ids are a no-op success.
func (s *Service) Stop(sessionID, tunnelID string) error {
	s.mu.Lock()
	l := s.tunnels[tunnelID]
	if l == nil || l.info.SessionID != sessionID {
		s.mu.Unlock()
		return nil
	}
	delete(s.tunnels, tunnelID)
	s.mu.Unlock()
	s.closeLive(l)
	return nil
}

// List returns the live tunnels for the session.
func (s *Service) List(sessionID string) []Tunnel {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Tunnel, 0)
	for _, l := range s.tunnels {
		if l.info.SessionID == sessionID {
			out = append(out, l.info)
		}
	}
	return out
}

// Dispose closes every tunnel for the session (session:closed). Only
// tunnels bound to sessionID are touched: a new session reusing the same
// endpoint keeps its own tunnel. The session generation is bumped first, so
// an in-flight Start or forward for the old incarnation aborts instead of
// polluting whatever comes next.
func (s *Service) Dispose(sessionID string) {
	s.mu.Lock()
	s.sessGen[sessionID]++
	var closeList []*live
	for id, l := range s.tunnels {
		if l.info.SessionID == sessionID {
			closeList = append(closeList, l)
			delete(s.tunnels, id)
		}
	}
	s.mu.Unlock()
	for _, l := range closeList {
		s.closeLive(l)
	}
}

// DisposeAll closes every tunnel and every forwarded connection (app
// shutdown).
func (s *Service) DisposeAll() {
	s.mu.Lock()
	s.closed = true
	all := s.tunnels
	s.tunnels = make(map[string]*live)
	s.mu.Unlock()
	for _, l := range all {
		s.closeLive(l)
	}
}

// closeLive tears down one tunnel: it drops the tracked connections under mu
// (so no new one can slip in — the entry is already out of the registry), then
// closes the listener and each connection outside the lock. Closing both
// io.Copy legs makes the forward goroutines return immediately instead of
// leaking until the peer notices.
func (s *Service) closeLive(l *live) {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(l.conns))
	for c := range l.conns {
		conns = append(conns, c)
	}
	clear(l.conns)
	s.mu.Unlock()
	_ = l.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}
