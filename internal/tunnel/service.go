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

// Deps wires a Service. Listen/UUID default to net.Listen and uuid.NewString.
type Deps struct {
	Execer Execer
	Dialer Dialer
	Ready  Ready
	Listen ListenFunc
	UUID   func() string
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
type Service struct {
	execer Execer
	dialer Dialer
	ready  Ready
	listen ListenFunc
	uuid   func() string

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
		execer:   d.Execer,
		dialer:   d.Dialer,
		ready:    d.Ready,
		listen:   listen,
		uuid:     id,
		tunnels:  make(map[string]*live),
		sessGen:  make(map[string]uint64),
		starting: make(map[string]*startCall),
	}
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
	if remotePort <= 0 || remotePort > 65535 {
		return Tunnel{}, errf(apperror.Unknown, "Invalid remote port")
	}
	if s.dialer == nil {
		return Tunnel{}, errf(apperror.Unknown, "Port forwarding is not initialised")
	}
	if s.ready != nil {
		if err := s.ready.CanDial(sessionID); err != nil {
			return Tunnel{}, err
		}
	}
	key := startKey(sessionID, remoteAddr, remotePort)

	// Synchronous guard: live-hit, in-flight join, or in-flight mark all
	// happen under the one mutex, so two racing Starts cannot both bind.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Tunnel{}, errf(apperror.Cancelled, "Port forwarding is shutting down")
	}
	if dup := s.findLiveLocked(sessionID, remoteAddr, remotePort); dup != nil {
		info := dup.info
		s.mu.Unlock()
		return info, nil
	}
	if call, ok := s.starting[key]; ok {
		s.mu.Unlock()
		<-call.done
		if call.err != nil {
			return Tunnel{}, call.err
		}
		return call.info, nil
	}
	call := &startCall{done: make(chan struct{})}
	s.starting[key] = call
	bindGen := s.sessGen[sessionID]
	s.mu.Unlock()

	info, entry, err := s.bind(sessionID, remoteAddr, remotePort)

	// Publish under the mutex: re-validate the session lifetime captured
	// above, so a Dispose that landed mid-bind aborts the insert.
	duplicate := false
	s.mu.Lock()
	if err == nil {
		switch {
		case s.closed:
			err = errf(apperror.Cancelled, "Port forwarding is shutting down")
		case s.sessGen[sessionID] != bindGen:
			err = errf(apperror.SessionNotFound, "Session not found: %s", sessionID)
		default:
			if dup := s.findLiveLocked(sessionID, remoteAddr, remotePort); dup != nil {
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
		return Tunnel{}, err
	}
	if duplicate {
		call.info = info
		delete(s.starting, key)
		close(call.done)
		s.mu.Unlock()
		_ = entry.ln.Close()
		return info, nil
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

	go s.acceptLoop(entry)
	return info, nil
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
	return info, &live{info: info, ln: ln}, nil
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

// isCurrentGen reports whether the tunnel incarnation (id, gen) is still
// live under the session generation it was started with. Stale accept and
// forward callbacks check this before and after dialling so they can never
// observe or affect a new session's tunnel.
func (s *Service) isCurrentGen(sessionID string, sessGen uint64, id string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.sessGen[sessionID] != sessGen {
		return false
	}
	l, ok := s.tunnels[id]
	return ok && l.gen == gen
}

func (s *Service) acceptLoop(entry *live) {
	dialTo := DialAddr(entry.info.RemoteAddr, entry.info.RemotePort)
	for {
		local, err := entry.ln.Accept()
		if err != nil {
			return
		}
		if !s.isCurrentGen(entry.info.SessionID, entry.sessGen, entry.info.ID, entry.gen) {
			_ = local.Close()
			return
		}
		go s.forward(entry.info, entry.gen, entry.sessGen, local, dialTo)
	}
}

func (s *Service) forward(t Tunnel, gen, sessGen uint64, local net.Conn, dialTo string) {
	defer local.Close()
	if !s.isCurrentGen(t.SessionID, sessGen, t.ID, gen) {
		return
	}
	remote, err := s.dialer.Dial(t.SessionID, "tcp", dialTo)
	if err != nil {
		return
	}
	defer remote.Close()
	if !s.isCurrentGen(t.SessionID, sessGen, t.ID, gen) {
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

// Stop closes one tunnel. Unknown ids are a no-op success.
func (s *Service) Stop(sessionID, tunnelID string) error {
	s.mu.Lock()
	l := s.tunnels[tunnelID]
	if l == nil || l.info.SessionID != sessionID {
		s.mu.Unlock()
		return nil
	}
	delete(s.tunnels, tunnelID)
	s.mu.Unlock()
	_ = l.ln.Close()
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
		_ = l.ln.Close()
	}
}

// DisposeAll closes every tunnel (app shutdown).
func (s *Service) DisposeAll() {
	s.mu.Lock()
	s.closed = true
	all := s.tunnels
	s.tunnels = make(map[string]*live)
	s.mu.Unlock()
	for _, l := range all {
		_ = l.ln.Close()
	}
}
