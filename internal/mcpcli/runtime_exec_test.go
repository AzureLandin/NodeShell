package mcpcli

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sshclient"
)

// TestRunCommandClampsTimeout: timeoutMs defaults to 60000 and clamps into
// [1, 300000]; the output passes through.
func TestRunCommandClampsTimeout(t *testing.T) {
	m := newFakeManager()
	m.execOut = "out"
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	sid := connectOK(t, rt, "h1")

	cases := []struct {
		ms   int64
		want time.Duration
	}{
		{0, 60000 * time.Millisecond},
		{-50, 60000 * time.Millisecond},
		{150, 150 * time.Millisecond},
		{300000, 300000 * time.Millisecond},
		{500000, 300000 * time.Millisecond},
	}
	for _, tc := range cases {
		out, err := rt.RunCommand(context.Background(), sid, "ls", tc.ms)
		if err != nil {
			t.Fatalf("RunCommand(timeoutMs=%d): %v", tc.ms, err)
		}
		if out != "out" {
			t.Fatalf("RunCommand output = %q, want %q", out, m.execOut)
		}
	}
	_, _, timeouts := m.snapshot()
	for i, tc := range cases {
		if timeouts[i] != tc.want {
			t.Fatalf("RunCommand %d timeout = %v, want %v", i, timeouts[i], tc.want)
		}
	}
}

// TestRunCommandUnknownSession: running a command on an unknown session is a
// coded SESSION_NOT_FOUND.
func TestRunCommandUnknownSession(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	_, err := rt.RunCommand(context.Background(), "ghost", "ls", 0)
	assertErrorCode(t, err, apperror.SessionNotFound)
}

// TestRunCommandCodedManagerError: a coded error from the manager (e.g.
// TIMEOUT) is preserved.
func TestRunCommandCodedManagerError(t *testing.T) {
	m := newFakeManager()
	m.execErr = &sessions.Error{Code: apperror.Timeout, Message: "Command timed out"}
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	sid := connectOK(t, rt, "h1")
	_, err := rt.RunCommand(context.Background(), sid, "sleep 1", 100)
	assertErrorCode(t, err, apperror.Timeout)
}

type detailedSpyManager struct {
	*fakeManager
	lastCmd  string
	lastOpts sshclient.ExecOptions
	res      sshclient.ExecResult
	err      error
}

func (m *detailedSpyManager) ExecDetailed(sessionID string, ctx context.Context, command string, opts sshclient.ExecOptions) (sshclient.ExecResult, error) {
	m.lastCmd = command
	m.lastOpts = opts
	if m.err != nil {
		return sshclient.ExecResult{}, m.err
	}
	return m.res, nil
}

func TestRunCommandDetailedFormattingAndDirectory(t *testing.T) {
	m := &detailedSpyManager{fakeManager: newFakeManager()}
	rt := newTestRuntime(4, time.Minute, m, &fakeSFTP{}, nil)
	sid := connectOK(t, rt, "h1")

	// Directory wrapping with POSIX single-quote escaping + custom maxOutputBytes.
	m.res = sshclient.ExecResult{Stdout: "ok\n", ExitCode: 0, HasExitCode: true}
	out, err := rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId":      sid,
		"command":        "pwd",
		"directory":      "/tmp/my dir's/sub",
		"maxOutputBytes": float64(4096),
	})
	if err != nil {
		t.Fatalf("run_command: %v", err)
	}
	if out != "ok\n" {
		t.Fatalf("out = %q, want %q", out, "ok\n")
	}
	wantCmd := `cd -- '/tmp/my dir'\''s/sub' || exit $?` + "\npwd"
	if m.lastCmd != wantCmd {
		t.Fatalf("wrapped command = %q, want %q", m.lastCmd, wantCmd)
	}
	if m.lastOpts.MaxOutputBytes != 4096 {
		t.Fatalf("MaxOutputBytes = %d, want 4096", m.lastOpts.MaxOutputBytes)
	}

	// Default maxOutputBytes is 10 MiB.
	if _, err := rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId": sid, "command": "true",
	}); err != nil {
		t.Fatalf("run_command default: %v", err)
	}
	if m.lastOpts.MaxOutputBytes != sshclient.DefaultDetailedMaxExecBytes {
		t.Fatalf("default MaxOutputBytes = %d, want %d", m.lastOpts.MaxOutputBytes, sshclient.DefaultDetailedMaxExecBytes)
	}

	// Non-zero exit code with stdout and stderr returns output + [exit code] N.
	m.res = sshclient.ExecResult{Stdout: "diff-out", Stderr: "warn", ExitCode: 2, HasExitCode: true}
	out, err = rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId": sid, "command": "diff a b",
	})
	wantOut := "diff-out\n[stderr]\nwarn\n[exit code] 2"
	var exitErr *CommandExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 2 || exitErr.Output != wantOut || out != wantOut {
		t.Fatalf("non-zero output = %q, err = %#v, want %q", out, err, wantOut)
	}

	// Non-zero exit code with empty stdout and stderr returns "[exit code] N".
	m.res = sshclient.ExecResult{ExitCode: 1, HasExitCode: true}
	out, err = rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId": sid, "command": "grep nope file",
	})
	if !errors.As(err, &exitErr) || exitErr.ExitCode != 1 || exitErr.Output != "[exit code] 1" || out != exitErr.Output {
		t.Fatalf("empty non-zero output = %q, err = %#v", out, err)
	}

	// Truncated returns coded Unknown error with captured prefix + tag.
	m.res = sshclient.ExecResult{Stdout: "part", Stderr: "err", Truncated: true}
	_, err = rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId": sid, "command": "cat huge", "maxOutputBytes": float64(7),
	})
	assertErrorCode(t, err, apperror.Unknown)
	wantErr := "part\n[stderr]\nerr\n[truncated] Output exceeded maxOutputBytes=7; the command was aborted."
	if err.Error() != wantErr {
		t.Fatalf("truncated err = %q, want %q", err.Error(), wantErr)
	}
}

type budgetExecManager struct {
	*fakeManager
	exec func(context.Context, string, sshclient.ExecOptions) (sshclient.ExecResult, error)
}

func (m *budgetExecManager) ExecDetailed(_ string, ctx context.Context, command string, opts sshclient.ExecOptions) (sshclient.ExecResult, error) {
	return m.exec(ctx, command, opts)
}

func TestRunCommandOutputBudgetWaitCancelAndRecover(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	m := &budgetExecManager{fakeManager: newFakeManager(), exec: func(ctx context.Context, command string, opts sshclient.ExecOptions) (sshclient.ExecResult, error) {
		started <- command
		if command == "first" {
			select {
			case <-release:
			case <-ctx.Done():
				return sshclient.ExecResult{}, ctx.Err()
			}
		}
		return sshclient.ExecResult{Stdout: strings.Repeat("x", opts.MaxOutputBytes)}, nil
	}}
	rt := New(Deps{Manager: m, GuestSessions: true, OutputBudgetBytes: 1024})
	if _, err := rt.RunCommandWithOptions(context.Background(), "s", "oversize", RunCommandOptions{MaxOutputBytes: 1025}); apperror.CodeOf(err) != apperror.Unknown {
		t.Fatalf("over-budget request: %v", err)
	}
	opts := RunCommandOptions{MaxOutputBytes: 900}
	first := make(chan error, 1)
	go func() { _, err := rt.RunCommandWithOptions(context.Background(), "s", "first", opts); first <- err }()
	select {
	case cmd := <-started:
		if cmd != "first" {
			t.Fatalf("over-budget call reached SSH: %q", cmd)
		}
	case <-time.After(time.Second):
		t.Fatal("capture did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := rt.RunCommandWithOptions(ctx, "s", "second", opts); apperror.CodeOf(err) != apperror.Timeout {
		t.Fatalf("budget wait: %v", err)
	}
	select {
	case cmd := <-started:
		t.Fatalf("second SSH command started over budget: %q", cmd)
	default:
	}
	waitCtx, abort := context.WithCancel(context.Background())
	defer abort()
	canceled := make(chan error, 1)
	go func() { _, err := rt.RunCommandWithOptions(waitCtx, "s", "cancelled", opts); canceled <- err }()
	abort()
	select {
	case err := <-canceled:
		if apperror.CodeOf(err) != apperror.Cancelled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("budget wait did not cancel")
	}
	close(release)
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("first capture did not finish")
	}
	out, err := rt.RunCommandWithOptions(context.Background(), "s", "recovered", opts)
	if err != nil || len(out) != 900 {
		t.Fatalf("reservation did not recover: len=%d, %v", len(out), err)
	}
	if cmd := <-started; cmd != "recovered" {
		t.Fatalf("unexpected command: %q", cmd)
	}
}

func TestRunCommandDirectoryFailureSkipsEntireScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	m := &detailedSpyManager{fakeManager: newFakeManager()}
	rt := newTestRuntime(2, time.Minute, m, nil, nil)
	sid := connectOK(t, rt, "h1")
	for _, command := range []string{
		"echo first; echo second",
		"false || echo fallback",
		"echo first\necho second",
		"echo first # trailing comment",
	} {
		_, err := rt.RunCommandWithOptions(context.Background(), sid, command, RunCommandOptions{Directory: filepath.Join(t.TempDir(), "missing's dir")})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", m.lastCmd)
		stdout, err := cmd.Output()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || len(stdout) != 0 {
			t.Errorf("%q ran after failed cd: stdout %q, error %v", command, stdout, err)
		}
	}
}
