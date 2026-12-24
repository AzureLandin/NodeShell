package sshclient

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
)

const (
	// MaxExecBytes is the hard cap on stdout collected from one remote exec
	// (mirrors the Electron build's MAX_EXEC_BYTES = 2 * 1024 * 1024).
	MaxExecBytes = 2 * 1024 * 1024
	// DefaultDetailedMaxExecBytes is the default combined stdout+stderr cap for
	// ExecDetailed (10 MiB).
	DefaultDetailedMaxExecBytes = 10 * 1024 * 1024
	// maxPendingExecOpens caps concurrent/stalled exec channel-open attempts per
	// SSH connection so a peer that stops replying to CHANNEL_OPEN cannot
	// accumulate unbounded waiter goroutines.
	maxPendingExecOpens = 64
)

// ExecOptions configures ExecDetailed.
type ExecOptions struct {
	// Timeout bounds the command when positive; <= 0 relies on ctx.
	Timeout time.Duration
	// MaxOutputBytes caps combined stdout+stderr bytes; <= 0 defaults to
	// DefaultDetailedMaxExecBytes.
	MaxOutputBytes int
}

// ExecResult carries the structured outcome of ExecDetailed. Remote non-zero
// exit codes return a nil error with HasExitCode=true so callers receive
// stdout, stderr, and the exit code together.
type ExecResult struct {
	Stdout      string
	Stderr      string
	ExitCode    int
	HasExitCode bool
	Truncated   bool
}

// execResult carries one legacy Exec outcome.
type execResult struct {
	out string
	err error
}

type execRunConfig struct {
	command       string
	captureStderr bool
	maxBytes      int
}

type execSessionOutcome struct {
	stdout    cappedResult
	stderr    cappedResult
	runErr    error
	truncated bool
}

// Exec runs a non-interactive remote command over a fresh session channel —
// never the interactive PTY session — and returns its stdout. stdout is hard
// capped at MaxExecBytes: an overflow closes the exec channel and returns a
// coded UNKNOWN error without command/stdout/path details. stderr is drained
// with bounded memory; the raw stderr (which may embed secrets) is never
// surfaced, only a generic message. ctx cancellation maps to CANCELLED, the
// timeout to TIMEOUT.
func (s *Session) Exec(ctx context.Context, command string, timeout time.Duration) (string, error) {
	if err := s.checkExecReady(ctx); err != nil {
		return "", err
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	outcome, err := s.runExecSession(execCtx, execRunConfig{
		command:  command,
		maxBytes: MaxExecBytes,
	})
	if err != nil {
		return "", err
	}
	res := classifyExecOutcome(outcome)
	return res.out, res.err
}

// ExecDetailed runs a non-interactive remote command over a fresh session
// channel and captures stdout, stderr, exit code, and truncation state within a
// shared byte budget.
func (s *Session) ExecDetailed(ctx context.Context, command string, opts ExecOptions) (ExecResult, error) {
	if err := s.checkExecReady(ctx); err != nil {
		return ExecResult{}, err
	}
	execCtx := ctx
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		execCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultDetailedMaxExecBytes
	}
	outcome, err := s.runExecSession(execCtx, execRunConfig{
		command:       command,
		captureStderr: true,
		maxBytes:      maxBytes,
	})
	if err != nil {
		return ExecResult{}, err
	}
	return classifyDetailedOutcome(outcome)
}

func (s *Session) checkExecReady(ctx context.Context) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return &Error{Code: apperror.Unknown, Message: "Session is closed"}
	}
	if ctx.Err() != nil {
		return codedExecCtxError(ctx)
	}
	return nil
}

// runExecSession opens one exec session and gathers stdout/stderr/exit, staying
// responsive to ctx at every blocking step. On cancellation or overflow the
// exec session is closed to unblock the in-flight Run.
func (s *Session) runExecSession(ctx context.Context, cfg execRunConfig) (execSessionOutcome, error) {
	sshSess, err := s.openExecSession(ctx)
	if err != nil {
		return execSessionOutcome{}, err
	}
	defer func() { _ = sshSess.Close() }()

	stdout, err := sshSess.StdoutPipe()
	if err != nil {
		return execSessionOutcome{}, mapExecError(err)
	}
	stderr, err := sshSess.StderrPipe()
	if err != nil {
		return execSessionOutcome{}, mapExecError(err)
	}

	// x/crypto has no context-aware Run: it runs in a goroutine and the
	// select loop below closes the exec session on ctx, which unblocks it.
	runErrCh := make(chan error, 1)
	go func() { runErrCh <- sshSess.Run(cfg.command) }()
	stdoutCh := make(chan cappedResult, 1)
	stderrCh := make(chan cappedResult, 1)
	if cfg.captureStderr {
		budget := &sharedBudget{remaining: cfg.maxBytes}
		go func() { stdoutCh <- readWithBudget(stdout, budget) }()
		go func() { stderrCh <- readWithBudget(stderr, budget) }()
	} else {
		go func() { stdoutCh <- readCapped(stdout, cfg.maxBytes) }()
		go func() { stderrCh <- cappedResult{err: drainBounded(stderr)} }()
	}

	var (
		out               execSessionOutcome
		haveRun           bool
		haveStdout        bool
		haveStderr        bool
		closedForOverflow bool
	)
	for {
		select {
		case out.runErr = <-runErrCh:
			haveRun = true
		case out.stdout = <-stdoutCh:
			haveStdout = true
			if out.stdout.overflow {
				out.truncated = true
				if !cfg.captureStderr {
					_ = sshSess.Close()
					return out, nil
				}
				if !closedForOverflow {
					closedForOverflow = true
					_ = sshSess.Close()
				}
			}
		case out.stderr = <-stderrCh:
			haveStderr = true
			if out.stderr.overflow {
				out.truncated = true
				if !closedForOverflow {
					closedForOverflow = true
					_ = sshSess.Close()
				}
			}
		case <-ctx.Done():
			_ = sshSess.Close()
			return execSessionOutcome{}, codedExecCtxError(ctx)
		}
		if haveRun && haveStdout && haveStderr {
			return out, nil
		}
	}
}

// classifyExecOutcome maps the settled exec streams and exit error into a
// single legacy execResult.
func classifyExecOutcome(outcome execSessionOutcome) execResult {
	if outcome.truncated {
		return execResult{err: &Error{Code: apperror.Unknown, Message: "Remote command output exceeded the limit"}}
	}
	if outcome.stdout.err != nil {
		return execResult{err: mapExecError(outcome.stdout.err)}
	}
	if outcome.stderr.err != nil {
		return execResult{err: mapExecError(outcome.stderr.err)}
	}
	// Electron semantics: a non-zero exit with empty stdout is an error, but
	// the raw stderr (which may embed secrets) is never returned — only a
	// generic message. A non-zero exit WITH stdout resolves with the stdout.
	var exitErr *ssh.ExitError
	if errors.As(outcome.runErr, &exitErr) && exitErr.ExitStatus() != 0 && len(outcome.stdout.data) == 0 {
		return execResult{err: &Error{Code: apperror.Unknown, Message: "Remote command failed"}}
	}
	if outcome.runErr != nil && !errors.As(outcome.runErr, &exitErr) {
		return execResult{err: mapExecError(outcome.runErr)}
	}
	return execResult{out: string(outcome.stdout.data)}
}

// classifyDetailedOutcome maps the settled exec streams and exit status into
// an ExecResult. Truncation keeps the captured prefix within budget and clears
// exit status since the channel was closed early.
func classifyDetailedOutcome(outcome execSessionOutcome) (ExecResult, error) {
	if outcome.truncated {
		return ExecResult{
			Stdout:    string(outcome.stdout.data),
			Stderr:    string(outcome.stderr.data),
			Truncated: true,
		}, nil
	}
	if outcome.stdout.err != nil {
		return ExecResult{}, mapExecError(outcome.stdout.err)
	}
	if outcome.stderr.err != nil {
		return ExecResult{}, mapExecError(outcome.stderr.err)
	}
	res := ExecResult{
		Stdout: string(outcome.stdout.data),
		Stderr: string(outcome.stderr.data),
	}
	var exitErr *ssh.ExitError
	if errors.As(outcome.runErr, &exitErr) {
		res.ExitCode = exitErr.ExitStatus()
		res.HasExitCode = true
		return res, nil
	}
	if outcome.runErr != nil {
		return ExecResult{}, mapExecError(outcome.runErr)
	}
	res.ExitCode = 0
	res.HasExitCode = true
	return res, nil
}

// openExecSession acquires a per-connection pending-open slot and opens a
// session channel while staying responsive to ctx. A stalled CHANNEL_OPEN
// holds its slot until the peer answers or the SSH connection closes. Once all
// slots are occupied, headless (NoShell) sessions recycle the wedged
// connection to release stalled waiters; interactive sessions reject further
// exec opens without tearing down the user's PTY.
func (s *Session) openExecSession(ctx context.Context) (*ssh.Session, error) {
	if ctx.Err() != nil {
		return nil, codedExecCtxError(ctx)
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, &Error{Code: apperror.Unknown, Message: "Session is closed"}
	}
	if s.execSlots == nil {
		s.execSlots = make(chan struct{}, maxPendingExecOpens)
	}
	slots := s.execSlots
	noShell := s.noShell
	s.mu.Unlock()

	select {
	case slots <- struct{}{}:
		return openExecSession(ctx, s.client, func() { <-slots })
	default:
		if noShell {
			_ = s.Close()
		}
		return nil, &Error{Code: apperror.Unknown, Message: "Too many pending exec channels"}
	}
}

// openExecSession opens one SSH session channel, staying responsive to ctx.
// When ctx wins first, the same goroutine closes any late session once
// NewSession returns and then invokes release to free the pending-open slot.
func openExecSession(ctx context.Context, client *ssh.Client, release func()) (*ssh.Session, error) {
	if ctx.Err() != nil {
		release()
		return nil, codedExecCtxError(ctx)
	}
	type result struct {
		sess *ssh.Session
		err  error
	}
	ch := make(chan result)
	go func() {
		defer release()
		sess, err := client.NewSession()
		select {
		case ch <- result{sess, err}:
		case <-ctx.Done():
			if sess != nil {
				_ = sess.Close()
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil, codedExecCtxError(ctx)
	case res := <-ch:
		if res.err != nil {
			return nil, mapExecError(res.err)
		}
		return res.sess, nil
	}
}

// codedExecCtxError maps a context outcome to a coded exec error.
func codedExecCtxError(ctx context.Context) error {
	return codedCtxError(ctx, "Command cancelled", "Command timed out")
}

// cappedResult is the outcome of reading a stream up to its cap.
type cappedResult struct {
	data     []byte
	overflow bool
	err      error
}

type sharedBudget struct {
	mu        sync.Mutex
	remaining int
	exceeded  bool
}

func (b *sharedBudget) take(n int) (allowed int, overflow bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exceeded || b.remaining <= 0 {
		b.exceeded = true
		return 0, true
	}
	if n <= b.remaining {
		b.remaining -= n
		return n, false
	}
	allowed = b.remaining
	b.remaining = 0
	b.exceeded = true
	return allowed, true
}

// readWithBudget reads r until EOF or until the shared byte budget is exceeded.
func readWithBudget(r io.Reader, budget *sharedBudget) cappedResult {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			allowed, overflow := budget.take(n)
			if allowed > 0 {
				buf = append(buf, tmp[:allowed]...)
			}
			if overflow {
				return cappedResult{data: buf, overflow: true}
			}
		}
		if err != nil {
			if err == io.EOF {
				return cappedResult{data: buf}
			}
			return cappedResult{data: buf, err: err}
		}
	}
}

// readCapped reads r until EOF or cap bytes; overflow reports that the stream
// held more than cap bytes (the read stops at the cap so the caller can close
// the channel promptly).
func readCapped(r io.Reader, cap int) cappedResult {
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 32*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			if len(buf)+n > cap {
				return cappedResult{data: buf, overflow: true}
			}
			buf = append(buf, tmp[:n]...)
		}
		if err != nil {
			if err == io.EOF {
				return cappedResult{data: buf}
			}
			return cappedResult{data: buf, err: err}
		}
	}
}

// drainBounded reads r with a fixed-size buffer, discarding everything, so a
// noisy stderr never exhausts memory nor blocks the remote (the channel keeps
// draining even beyond the stdout cap).
func drainBounded(r io.Reader) error {
	tmp := make([]byte, 32*1024)
	for {
		_, err := r.Read(tmp)
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// mapExecError collapses a non-exit exec failure to a coded UNKNOWN without
// leaking command/stdout/path details.
func mapExecError(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return nil // exit-status is handled by the caller
	}
	if errors.Is(err, io.EOF) {
		return &Error{Code: apperror.Unknown, Message: "Connection closed"}
	}
	return &Error{Code: apperror.Unknown, Message: "Remote command failed"}
}
