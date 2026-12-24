// Package sshclient establishes a single SSH connection with an interactive
// xterm-256color PTY session. It depends only on a narrow known-hosts
// interface and a dial seam — the Wails event system is wired by the sessions
// package on top of it.
package sshclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
	"nodeshell/internal/knownhosts"
)

// Timeouts mirror the Electron build's SSH_READY_TIMEOUT_MS and
// SSH_HARD_TIMEOUT_MS.
const (
	// DialTimeout is the nominal connection timeout (10s): dial + handshake.
	DialTimeout = 10 * time.Second
	// HardDeadline is the application hard abort slightly above DialTimeout,
	// so a stalled handshake can never hang the caller indefinitely.
	HardDeadline = DialTimeout + 500*time.Millisecond
	// DefaultCols / DefaultRows are the initial PTY size.
	DefaultCols = 80
	DefaultRows = 24
	// DefaultKeepAliveInterval is the default interval between application-level
	// SSH keepalive probes.
	DefaultKeepAliveInterval = 30 * time.Second
	// DefaultKeepAliveTimeout is the default timeout for each keepalive reply.
	DefaultKeepAliveTimeout = 10 * time.Second
	// DefaultKeepAliveMaxMissed is the default consecutive miss threshold
	// before tearing down a half-open session.
	DefaultKeepAliveMaxMissed = 3
)

// Dialer is the TCP dial seam. The production default is
// net.Dialer.DialContext, whose DialContext provides true cancellation of the
// TCP connect; tests inject a fake or a counting dialer.
type Dialer func(ctx context.Context, network, addr string) (net.Conn, error)

// HostKeys is the narrow known-hosts dependency of a connection: a store of
// SHA256 base64 host-key fingerprints keyed by "host:port". The production
// internal/knownhosts.Store satisfies it.
type HostKeys interface {
	Check(host string, port int, fingerprint string) (knownhosts.CheckResult, error)
	Remember(host string, port int, fingerprint string) error
}

// Options configures one connection attempt. Secrets never end up in error
// messages or log lines.
type Options struct {
	Host       string
	Port       int
	Username   string
	AuthMethod string // "password" or "privateKey"
	// Password is offered as a password and keyboard-interactive answer.
	Password string
	// PrivateKey holds key CONTENT (from the OS keyring). When empty and
	// PrivateKeyPath is set, KeyReader reads the path (home-boundary checked).
	PrivateKey          string
	PrivateKeyPath      string
	KeyReader           func(path string) (string, error)
	AcceptHostKey       bool
	ExpectedFingerprint string
	Cols, Rows          int
	HostKeys            HostKeys
	Dialer              Dialer
	// Deadline caps the whole dial+handshake. Zero uses HardDeadline (10.5s);
	// tests shorten it.
	Deadline time.Duration
	// KeepAliveInterval configures application-level keepalive@openssh.com
	// probes. Zero defaults to 30s; negative values disable keepalive.
	KeepAliveInterval time.Duration
	// KeepAliveTimeout caps each keepalive probe reply. Zero defaults to 10s.
	KeepAliveTimeout time.Duration
	// KeepAliveMaxMissed is the number of consecutive keepalive timeouts or
	// errors before closing the session. Zero or negative defaults to 3.
	KeepAliveMaxMissed int
	// NoShell skips opening an interactive PTY/shell session. The resulting
	// Session supports Exec, ExecDetailed, NewSFTPClient, Dial, Wait, and
	// Close; Write and Resize return an error.
	NoShell bool
}

// Session is an established interactive SSH session with a PTY and shell.
// Close is idempotent; the reader streams (Stdout/Stderr) unblock with an
// error once the connection is closed.
type Session struct {
	client      *ssh.Client
	sshSess     *ssh.Session
	stdin       io.WriteCloser
	stdout      io.Reader
	stderr      io.Reader
	fingerprint string

	mu            sync.Mutex
	closed        bool
	noShell       bool
	stopKeepAlive chan struct{}
	stopOnce      sync.Once
	sftpSlots     chan struct{}
	execSlots     chan struct{}
}

// Connect establishes an SSH connection: TCP dial, host-key verification
// before any credential exchange, authentication, PTY request and shell
// start. The whole dial+handshake+auth+pty+shell sequence is bounded by the
// hard deadline; cancelling ctx aborts it for real by closing the underlying
// net.Conn (x/crypto/ssh has no context-aware handshake).
func Connect(ctx context.Context, opts Options) (*Session, error) {
	if opts.HostKeys == nil {
		return nil, &Error{Code: apperror.Unknown, Message: "Host key store is unavailable"}
	}
	deadline := opts.Deadline
	if deadline <= 0 {
		deadline = HardDeadline
	}
	ctx, cancel := context.WithDeadline(ctx, time.Now().Add(deadline))
	defer cancel()

	addr := net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
	dialer := opts.Dialer
	if dialer == nil {
		dialer = (&net.Dialer{Timeout: DialTimeout}).DialContext
	}
	conn, err := dialer(ctx, "tcp", addr)
	if err != nil {
		return nil, mapDialError(ctx, err)
	}

	auth, err := authMethods(opts)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var acceptedFingerprint string
	config := &ssh.ClientConfig{
		User:    opts.Username,
		Auth:    auth,
		Timeout: DialTimeout,
		// HostKeyCallback is mandatory: the library refuses a nil callback,
		// and InsecureIgnoreHostKey is never used. The callback runs during
		// key exchange, before any credential is sent.
		HostKeyCallback: hostKeyCallback(opts, &acceptedFingerprint),
	}
	// x/crypto v0.51 only negotiates the "none" compression algorithm, so
	// compression is off by construction; SetDefaults still applies the
	// remaining defaults (ciphers, KEX, MACs, random source).
	config.Config.SetDefaults()

	client, err := runAbortable(ctx, func() { _ = conn.Close() }, func() (*ssh.Client, error) {
		sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
		if err != nil {
			return nil, err
		}
		return ssh.NewClient(sshConn, chans, reqs), nil
	})
	if err != nil {
		return nil, mapHandshakeError(ctx, err)
	}

	if opts.NoShell {
		sess := &Session{client: client, fingerprint: acceptedFingerprint, noShell: true}
		sess.startKeepAlive(opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxMissed)
		return sess, nil
	}

	cols, rows := opts.Cols, opts.Rows
	if cols <= 0 {
		cols = DefaultCols
	}
	if rows <= 0 {
		rows = DefaultRows
	}
	// The deadline covers the PTY+shell phase too: openShell runs in a
	// goroutine so a stalled NewSession/RequestPty is aborted for real by
	// closing the client (x/crypto has no context-aware entry points), then
	// the goroutine is joined so nothing leaks.
	sess, err := runAbortable(ctx, func() { _ = client.Close() }, func() (*Session, error) {
		return openShell(client, cols, rows)
	})
	if err != nil {
		_ = client.Close()
		return nil, err
	}
	sess.fingerprint = acceptedFingerprint
	sess.startKeepAlive(opts.KeepAliveInterval, opts.KeepAliveTimeout, opts.KeepAliveMaxMissed)
	return sess, nil
}

// runAbortable runs fn in a goroutine and aborts it via abort if ctx settles
// first, joining the goroutine before returning so nothing leaks.
func runAbortable[T any](ctx context.Context, abort func(), fn func() (T, error)) (T, error) {
	type result struct {
		val T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		val, err := fn()
		ch <- result{val: val, err: err}
	}()
	select {
	case <-ctx.Done():
		abort()
		<-ch
		var zero T
		return zero, codedCtxError(ctx, "Connection cancelled", "Connection timed out")
	case res := <-ch:
		return res.val, res.err
	}
}

// openShell requests the PTY and starts the interactive shell. Both stdout
// and stderr pipes are created so callers can safely merge the two streams
// while preserving per-stream order.
func openShell(client *ssh.Client, cols, rows int) (*Session, error) {
	sshSess, err := client.NewSession()
	if err != nil {
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to open session channel"}
	}
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sshSess.RequestPty("xterm-256color", rows, cols, modes); err != nil {
		_ = sshSess.Close()
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to request terminal"}
	}
	stdin, err := sshSess.StdinPipe()
	if err != nil {
		_ = sshSess.Close()
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to open stdin channel"}
	}
	stdout, err := sshSess.StdoutPipe()
	if err != nil {
		_ = sshSess.Close()
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to open stdout channel"}
	}
	stderr, err := sshSess.StderrPipe()
	if err != nil {
		_ = sshSess.Close()
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to open stderr channel"}
	}
	if err := sshSess.Shell(); err != nil {
		_ = sshSess.Close()
		return nil, &Error{Code: apperror.Unknown, Message: "Failed to start shell"}
	}
	return &Session{client: client, sshSess: sshSess, stdin: stdin, stdout: stdout, stderr: stderr}, nil
}

// Write sends data to the remote stdin.
func (s *Session) Write(p []byte) (int, error) {
	if s.stdin == nil {
		return 0, &Error{Code: apperror.Unknown, Message: "Interactive shell is disabled for this session"}
	}
	return s.stdin.Write(p)
}

// Resize sends an SSH window-change request. cols/rows must be positive.
func (s *Session) Resize(cols, rows int) error {
	if s.sshSess == nil {
		return &Error{Code: apperror.Unknown, Message: "Interactive shell is disabled for this session"}
	}
	if cols <= 0 || rows <= 0 {
		return &Error{Code: apperror.Unknown, Message: "Invalid terminal size"}
	}
	return s.sshSess.WindowChange(rows, cols)
}

// Wait blocks until the remote session ends (remote close, exit, or a
// transport failure). It returns the remote exit status on a clean end and a
// transport error when the connection drops.
func (s *Session) Wait() error {
	if s.sshSess == nil {
		return s.client.Wait()
	}
	return s.sshSess.Wait()
}

// Close tears down the connection. Idempotent and safe from any goroutine;
// concurrent callers all return once.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	if s.stopKeepAlive != nil {
		s.stopOnce.Do(func() { close(s.stopKeepAlive) })
	}
	s.mu.Unlock()
	return s.client.Close()
}

func (s *Session) startKeepAlive(interval, timeout time.Duration, maxMissed int) {
	if interval < 0 {
		return
	}
	if interval == 0 {
		interval = DefaultKeepAliveInterval
	}
	if timeout <= 0 {
		timeout = DefaultKeepAliveTimeout
	}
	if maxMissed <= 0 {
		maxMissed = DefaultKeepAliveMaxMissed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.stopKeepAlive = make(chan struct{})
	s.mu.Unlock()
	go s.keepAliveLoop(interval, timeout, maxMissed)
}

func (s *Session) keepAliveLoop(interval, timeout time.Duration, maxMissed int) {
	missed := 0
	for {
		timer := time.NewTimer(interval)
		select {
		case <-s.stopKeepAlive:
			timer.Stop()
			return
		case <-timer.C:
		}

		errCh := make(chan error, 1)
		go func() {
			_, _, err := s.client.SendRequest("keepalive@openssh.com", true, nil)
			errCh <- err
		}()

		probeTimer := time.NewTimer(timeout)
		select {
		case <-s.stopKeepAlive:
			probeTimer.Stop()
			return
		case err := <-errCh:
			probeTimer.Stop()
			if err == nil {
				missed = 0
				continue
			}
		case <-probeTimer.C:
		}

		missed++
		if missed >= maxMissed {
			_ = s.Close()
			return
		}
	}
}

// Stdout returns the PTY stdout stream.
func (s *Session) Stdout() io.Reader { return s.stdout }

// Stderr returns the PTY stderr stream (normally empty once a PTY merges
// both streams server-side, but present for safety).
func (s *Session) Stderr() io.Reader { return s.stderr }

// Fingerprint returns the SHA256 base64 fingerprint of the host key that was
// verified during this connection, or "" when the handshake never completed.
func (s *Session) Fingerprint() string { return s.fingerprint }

// Dial opens a TCP connection through this session (SSH direct-tcpip), used
// for local port forwards. The address is the remote endpoint, typically
// 127.0.0.1:port.
func (s *Session) Dial(network, addr string) (net.Conn, error) {
	s.mu.Lock()
	closed := s.closed
	client := s.client
	s.mu.Unlock()
	if closed || client == nil {
		return nil, &Error{Code: apperror.Unknown, Message: "Session is closed"}
	}
	conn, err := client.Dial(network, addr)
	if err != nil {
		return nil, mapForwardError(err)
	}
	return conn, nil
}

// authMethods builds the ssh.AuthMethod list for the requested auth method.
// Password auth offers both password and keyboard-interactive (servers often
// advertise only the latter); private-key auth parses the key content, never
// a path.
func authMethods(opts Options) ([]ssh.AuthMethod, error) {
	switch opts.AuthMethod {
	case "password":
		var methods []ssh.AuthMethod
		if opts.Password != "" {
			methods = append(methods, ssh.Password(opts.Password))
		}
		methods = append(methods, ssh.KeyboardInteractive(keyboardInteractive(opts.Password)))
		return methods, nil
	case "privateKey":
		content := opts.PrivateKey
		if content == "" && opts.PrivateKeyPath != "" {
			if opts.KeyReader == nil {
				return nil, &Error{Code: apperror.AuthFailed, Message: "Private key reader is unavailable"}
			}
			read, err := opts.KeyReader(opts.PrivateKeyPath)
			if err != nil {
				return nil, &Error{Code: apperror.AuthFailed, Message: "Failed to read private key"}
			}
			content = read
		}
		if content == "" {
			return nil, &Error{Code: apperror.AuthFailed, Message: "Private key is missing"}
		}
		signer, err := ssh.ParsePrivateKey([]byte(content))
		if err != nil {
			var missing *ssh.PassphraseMissingError
			if errors.As(err, &missing) {
				// No passphrase UI exists; a passphrase-protected key is a
				// clear AUTH_FAILED rather than a silent hang or retry.
				return nil, &Error{Code: apperror.AuthFailed, Message: "Encrypted private key requires a passphrase"}
			}
			return nil, &Error{Code: apperror.AuthFailed, Message: "Failed to parse private key"}
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	default:
		return nil, &Error{Code: apperror.AuthFailed, Message: "Unsupported authentication method"}
	}
}

// keyboardInteractive answers with the password whenever the prompt mentions
// a password or is not echoed (the Electron build's rule); every other prompt
// — TOTP, challenge codes, informational — is answered empty, so the
// credential is never sent to an echoed non-password challenge. A short echos
// array never panics: a missing entry counts as not echoed.
func keyboardInteractive(password string) ssh.KeyboardInteractiveChallenge {
	return func(_, _ string, questions []string, echos []bool) ([]string, error) {
		answers := make([]string, len(questions))
		for i, q := range questions {
			echo := i < len(echos) && echos[i]
			if echo && !strings.Contains(strings.ToLower(q), "password") {
				continue
			}
			answers[i] = password
		}
		return answers, nil
	}
}

// hostKeyCallback verifies the host key before authentication and records the
// accepted fingerprint for the post-connect Remember step.
func hostKeyCallback(opts Options, accepted *string) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		fp := Fingerprint(key)
		result, err := opts.HostKeys.Check(opts.Host, opts.Port, fp)
		if err != nil {
			return mapCheckError(err)
		}
		if opts.ExpectedFingerprint != "" {
			want := NormalizeFingerprint(opts.ExpectedFingerprint)
			if want == "" || fp != want {
				code := apperror.HostKeyUnknown
				if result.Status == "changed" {
					code = apperror.HostKeyChanged
				}
				return &Error{Code: code, Message: fmt.Sprintf("Host key SHA256:%s does not match the expected fingerprint", fp), Fingerprint: fp, Previous: result.Previous}
			}
		}
		switch result.Status {
		case "ok":
			*accepted = fp
			return nil
		case "changed":
			if opts.AcceptHostKey {
				*accepted = fp
				return nil
			}
			return &Error{
				Code:        apperror.HostKeyChanged,
				Message:     fmt.Sprintf("Host key has changed (was SHA256:%s, now SHA256:%s)", result.Previous, fp),
				Fingerprint: fp,
				Previous:    result.Previous,
			}
		default:
			if opts.AcceptHostKey {
				*accepted = fp
				return nil
			}
			return &Error{
				Code:        apperror.HostKeyUnknown,
				Message:     fmt.Sprintf("Unknown host key (SHA256:%s)", fp),
				Fingerprint: fp,
			}
		}
	}
}
