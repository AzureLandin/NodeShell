package sftpservice

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"nodeshell/internal/apperror"
	"nodeshell/internal/sshclient"
)

// Session is one session's SFTP handle: a lazily-created, reused client plus
// the pinned current working directory. ensure() is the lazy-once seam; the
// client is replaced only by Dispose, Interrupt, or broken-client recovery.
type Session struct {
	sessionID   string
	opener      SFTPOpener
	mu          sync.Mutex
	client      sshclient.SFTPClient
	cwd         string
	opening     *sftpOpening
	openTimeout time.Duration
	leases      map[*Session]struct{}
	cwdChanged  bool
	disposed    bool
}

// session returns (creating if needed) the handle for a session id.
func (s *Service) session(id string) (*Session, error) {
	if s.opener == nil {
		return nil, errf(apperror.Unknown, "SFTP is not initialised")
	}
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		ss = &Session{sessionID: id, opener: s.opener, openTimeout: s.openTimeout}
		s.sessions[id] = ss
	}
	s.mu.Unlock()
	return ss, nil
}

// dropIfUnused removes an empty never-opened Session from s.sessions so calls
// with invalid or closed session IDs do not leak map entries.
func (s *Service) dropIfUnused(id string, ss *Session) {
	if s.requestCtx != nil {
		return
	}
	ss.mu.Lock()
	unused := ss.client == nil && ss.cwd == "" && ss.opening == nil && len(ss.leases) == 0
	ss.mu.Unlock()
	if !unused {
		return
	}
	s.mu.Lock()
	if s.sessions[id] == ss {
		delete(s.sessions, id)
	}
	s.mu.Unlock()
}

// ensureSession resolves the session handle and ensures an active SFTP client.
// If ensure fails on a fresh never-opened handle, the ghost entry is removed.
func (s *Service) ensureSession(id string) (*Session, sshclient.SFTPClient, string, error) {
	ss, err := s.session(id)
	if err != nil {
		return nil, nil, "", err
	}
	ctx := s.requestCtx
	if ctx == nil {
		ctx = context.Background()
	}
	client, cwd, err := ss.ensureCtx(ctx)
	if err != nil {
		s.dropIfUnused(id, ss)
		return nil, nil, "", err
	}
	return ss, client, cwd, nil
}

type sftpOpening struct {
	done   chan struct{}
	cancel context.CancelFunc
}

type contextSFTPOpener interface {
	NewSFTPClientContext(context.Context, string) (sshclient.SFTPClient, error)
}

func (ss *Session) ensure() (sshclient.SFTPClient, string, error) {
	return ss.ensureCtx(context.Background())
}

// ensureCtx singleflights shared setup without holding ss.mu across network
// calls. The opening cancellation owns the not-yet-published client.
func (ss *Session) ensureCtx(ctx context.Context) (sshclient.SFTPClient, string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		ss.mu.Lock()
		if ss.disposed {
			ss.mu.Unlock()
			return nil, "", errf(apperror.SessionNotFound, "Session not found")
		}
		if ss.client != nil {
			c, cwd := ss.client, ss.cwd
			ss.mu.Unlock()
			return c, cwd, nil
		}
		if opening := ss.opening; opening != nil {
			ss.mu.Unlock()
			select {
			case <-opening.done:
			case <-ctx.Done():
				return nil, "", ctx.Err()
			}
			continue
		}
		timeout := ss.openTimeout
		if timeout <= 0 {
			timeout = 15 * time.Second
		}
		setupCtx, cancel := context.WithTimeout(ctx, timeout)
		opening := &sftpOpening{done: make(chan struct{}), cancel: cancel}
		ss.opening = opening
		needCwd := ss.cwd == ""
		ss.mu.Unlock()

		var client sshclient.SFTPClient
		var err error
		if opener, ok := ss.opener.(contextSFTPOpener); ok {
			client, err = opener.NewSFTPClientContext(setupCtx, ss.sessionID)
		} else {
			client, err = ss.opener.NewSFTPClient(ss.sessionID)
		}
		var cwd string
		var closeOnce sync.Once
		closeOpening := func() { closeOnce.Do(func() { _ = client.Close() }) }
		stop := func() bool { return true }
		if client != nil {
			stop = context.AfterFunc(setupCtx, closeOpening)
		}
		if err == nil && setupCtx.Err() == nil && needCwd {
			cwd, err = client.RealPath(".")
			if err != nil {
				err = errf(apperror.Unknown, "Failed to resolve remote home directory")
			}
		}

		ss.mu.Lock()
		ss.opening = nil
		close(opening.done)
		stop()
		if setupErr := setupCtx.Err(); setupErr != nil {
			err = setupErr
		}
		cancel()
		if ss.disposed {
			err = errf(apperror.SessionNotFound, "Session not found")
		}
		if err != nil {
			ss.mu.Unlock()
			if client != nil {
				closeOpening()
			}
			return nil, "", err
		}
		ss.client = client
		if ss.cwd == "" {
			ss.cwd = cwd
		}
		resCwd := ss.cwd
		ss.mu.Unlock()
		return client, resCwd, nil
	}
}

// WithIsolated runs one request against a private channel and a snapshot of
// the session cwd. Existing methods on the scoped service reuse that channel.
// A successful explicit Chdir is published; cancellation never resets cwd.
func (s *Service) WithIsolated(ctx context.Context, id string, run func(*Service) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parent, err := s.session(id)
	if err != nil {
		return err
	}
	parent.mu.Lock()
	if parent.disposed {
		parent.mu.Unlock()
		return errf(apperror.SessionNotFound, "Session not found")
	}
	lease := &Session{sessionID: id, opener: s.opener, cwd: parent.cwd, openTimeout: s.openTimeout}
	if parent.leases == nil {
		parent.leases = make(map[*Session]struct{})
	}
	parent.leases[lease] = struct{}{}
	parent.mu.Unlock()
	scoped := &Service{opener: s.opener, sink: s.sink, home: s.home, uuid: s.uuid, sessions: map[string]*Session{id: lease}, openTimeout: s.openTimeout, requestCtx: ctx}
	stop := context.AfterFunc(ctx, func() { lease.release(true) })
	defer func() {
		stop()
		lease.release(true)
		parent.mu.Lock()
		delete(parent.leases, lease)
		parent.mu.Unlock()
		s.dropIfUnused(id, parent)
	}()
	err = run(scoped)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		lease.mu.Lock()
		cwd, changed, disposed := lease.cwd, lease.cwdChanged, lease.disposed
		lease.mu.Unlock()
		parent.mu.Lock()
		if !disposed && !parent.disposed && ctx.Err() == nil && (changed || parent.cwd == "") {
			parent.cwd = cwd
		}
		parent.mu.Unlock()
	}
	return err
}

func isBrokenClientError(err error) bool {
	return errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed)
}

// invalidateIfBroken clears ss.client (preserving ss.cwd) when err indicates
// the underlying SFTP transport died, so the next operation transparently
// reopens a fresh client.
func (ss *Session) invalidateIfBroken(client sshclient.SFTPClient, err error) {
	if client == nil || !isBrokenClientError(err) {
		return
	}
	ss.mu.Lock()
	var toClose sshclient.SFTPClient
	if ss.client == client {
		toClose = client
		ss.client = nil
	}
	ss.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (ss *Session) mapErr(client sshclient.SFTPClient, err error) error {
	if err == nil {
		return nil
	}
	ss.invalidateIfBroken(client, err)
	return mapRemoteErr(err)
}

// setCwd updates the pinned cwd after a successful chdir.
func (ss *Session) setCwd(cwd string) {
	ss.mu.Lock()
	if !ss.disposed {
		ss.cwd, ss.cwdChanged = cwd, true
	}
	ss.mu.Unlock()
}

// release cancels setup before closing published clients, without holding
// the state lock across Close. Explicit lifecycle teardown also ends leases.
func (ss *Session) release(dispose bool) {
	ss.mu.Lock()
	if dispose {
		ss.disposed = true
	}
	if ss.opening != nil {
		ss.opening.cancel()
	}
	client := ss.client
	ss.client = nil
	leases := make([]*Session, 0, len(ss.leases))
	for lease := range ss.leases {
		leases = append(leases, lease)
	}
	ss.mu.Unlock()
	for _, lease := range leases {
		lease.release(true)
	}
	if client != nil {
		_ = client.Close()
	}
}

// Dispose releases the cached channel and outstanding leases and forgets cwd.
func (s *Service) Dispose(sessionID string) {
	s.mu.Lock()
	ss := s.sessions[sessionID]
	delete(s.sessions, sessionID)
	s.mu.Unlock()
	if ss != nil {
		ss.release(true)
	}
}

// Interrupt ends SFTP work but keeps the session working directory.
func (s *Service) Interrupt(sessionID string) {
	s.mu.Lock()
	ss := s.sessions[sessionID]
	s.mu.Unlock()
	if ss != nil {
		ss.release(false)
	}
}

// DisposeAll releases every session handle (app shutdown).
func (s *Service) DisposeAll() {
	s.mu.Lock()
	all := s.sessions
	s.sessions = map[string]*Session{}
	s.mu.Unlock()
	for _, ss := range all {
		ss.release(true)
	}
}
