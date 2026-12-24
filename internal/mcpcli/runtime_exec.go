package mcpcli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sshclient"
)

// RunCommandOptions configures RunCommandWithOptions.
type RunCommandOptions struct {
	Directory      string
	TimeoutMs      int64
	MaxOutputBytes int
}

// RunCommand runs a remote command over the session. The timeout clamps into
// [1, 300000] ms with a 60s default. The session is marked busy for the whole
// call so the reaper never closes it mid-command.
func (r *Runtime) RunCommand(ctx context.Context, sessionID, command string, timeoutMs int64) (string, error) {
	return r.RunCommandWithOptions(ctx, sessionID, command, RunCommandOptions{TimeoutMs: timeoutMs})
}

// RunCommandWithOptions runs a remote command with optional working directory
// wrapping and combined stdout/stderr capture budget.
func (r *Runtime) RunCommandWithOptions(ctx context.Context, sessionID, command string, opts RunCommandOptions) (string, error) {
	done, err := r.begin(sessionID)
	if err != nil {
		return "", err
	}
	defer done()
	if r.manager == nil {
		return "", &Error{Code: apperror.Unknown, Message: "Session manager is not initialised"}
	}
	execCmd := command
	if opts.Directory != "" {
		execCmd = "cd -- " + shellQuote(opts.Directory) + " || exit $?\n" + command
	}
	timeout := clampTimeout(opts.TimeoutMs)
	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultCommandMaxOutputBytes
	}
	release, err := r.outputBudget.acquire(ctx, maxBytes)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return "", &Error{Code: apperror.Cancelled, Message: "Operation cancelled while waiting for the command output budget"}
		case errors.Is(err, context.DeadlineExceeded):
			return "", &Error{Code: apperror.Timeout, Message: "Timed out waiting for the command output budget"}
		default:
			return "", &Error{Code: apperror.Unknown, Message: "Requested command output exceeds the process output budget"}
		}
	}
	if scope, ok := ctx.Value(captureScopeKey{}).(*captureScope); ok {
		scope.releases = append(scope.releases, release)
	} else {
		defer release()
	}
	if dm, ok := r.manager.(DetailedExecManager); ok {
		res, err := dm.ExecDetailed(sessionID, ctx, execCmd, sshclient.ExecOptions{
			Timeout:        timeout,
			MaxOutputBytes: maxBytes,
		})
		if err != nil {
			return "", err
		}
		out := formatExecStreams(res.Stdout, res.Stderr)
		if res.Truncated {
			out = formatTruncatedExec(res, maxBytes)
		}
		if res.HasExitCode && res.ExitCode != 0 {
			out = appendExecNote(out, fmt.Sprintf("[exit code] %d", res.ExitCode))
			return out, &CommandExitError{ExitCode: res.ExitCode, Output: out}
		}
		if res.Truncated {
			return "", &Error{Code: apperror.Unknown, Message: out}
		}
		return out, nil
	}
	return r.manager.Exec(sessionID, ctx, execCmd, timeout)
}

// JobStart launches a detached remote background job and returns its jobId
// and startup message.
func (r *Runtime) JobStart(ctx context.Context, sessionID, command, directory string) (JobStartResult, error) {
	if err := ctx.Err(); err != nil {
		code := apperror.Cancelled
		if errors.Is(err, context.DeadlineExceeded) {
			code = apperror.Timeout
		}
		return JobStartResult{}, apperror.Wrap(code, "Job startup cancelled", err)
	}
	jobID := generateJobID()
	script := buildJobStartScript(jobID, command, directory)
	out, err := r.RunCommandWithOptions(ctx, sessionID, script, RunCommandOptions{TimeoutMs: JobStartTimeoutMs})
	if err != nil {
		code := apperror.CodeOf(err)
		switch {
		case code == apperror.Timeout, errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
			code = apperror.Timeout
		case code == apperror.Cancelled, errors.Is(err, context.Canceled), errors.Is(ctx.Err(), context.Canceled):
			code = apperror.Cancelled
		default:
			return JobStartResult{}, err
		}
		return JobStartResult{}, apperror.Wrap(code, fmt.Sprintf("Job %s startup could not be confirmed. Check job_status or job_list: %v", jobID, err), err)
	}
	message := strings.TrimSpace(out)
	pidText, matches := strings.CutPrefix(message, "started "+jobID+" (pid ")
	pidText, closed := strings.CutSuffix(pidText, ")")
	pid, parseErr := strconv.ParseUint(pidText, 10, 31)
	if !matches || !closed || parseErr != nil || pid == 0 {
		return JobStartResult{}, &Error{Code: apperror.Unknown, Message: "Job " + jobID + " did not confirm startup with a valid PID. Check job_status or job_list."}
	}
	return JobStartResult{OK: true, JobID: jobID, Message: message}, nil
}

// JobStatus inspects a remote background job and returns state, metadata, and
// a bounded output slice.
func (r *Runtime) JobStatus(ctx context.Context, sessionID, jobID string, offset *int64, tailBytes, maxBytes int64) (string, error) {
	if err := validateJobID(jobID); err != nil {
		return "", err
	}
	script := buildJobStatusScript(jobID, offset, tailBytes, maxBytes)
	return r.RunCommandWithOptions(ctx, sessionID, script, RunCommandOptions{TimeoutMs: JobStatusTimeoutMs})
}

// JobKill stops a running remote background job and its child processes.
func (r *Runtime) JobKill(ctx context.Context, sessionID, jobID string) (string, error) {
	if err := validateJobID(jobID); err != nil {
		return "", err
	}
	script := buildJobKillScript(jobID)
	return r.RunCommandWithOptions(ctx, sessionID, script, RunCommandOptions{TimeoutMs: JobKillTimeoutMs})
}

// JobList lists recent remote background jobs sorted by modification time.
func (r *Runtime) JobList(ctx context.Context, sessionID string, limit int64) (string, error) {
	script := buildJobListScript(limit)
	return r.RunCommandWithOptions(ctx, sessionID, script, RunCommandOptions{TimeoutMs: JobListTimeoutMs})
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func formatExecStreams(stdout, stderr string) string {
	if stderr == "" {
		return stdout
	}
	if stdout == "" {
		return "[stderr]\n" + stderr
	}
	if strings.HasSuffix(stdout, "\n") {
		return stdout + "[stderr]\n" + stderr
	}
	return stdout + "\n[stderr]\n" + stderr
}

func appendExecNote(out, note string) string {
	if out == "" {
		return note
	}
	if strings.HasSuffix(out, "\n") {
		return out + note
	}
	return out + "\n" + note
}

func formatTruncatedExec(res sshclient.ExecResult, maxOutputBytes int) string {
	prefix := formatExecStreams(res.Stdout, res.Stderr)
	note := fmt.Sprintf("[truncated] Output exceeded maxOutputBytes=%d; the command was aborted.", maxOutputBytes)
	return appendExecNote(prefix, note)
}

// clampTimeout applies the run_command schema bounds: zero/negative falls
// back to the 60s default, out-of-range clamps to [1, 300000] ms.
func clampTimeout(ms int64) time.Duration {
	if ms <= 0 {
		ms = DefaultCommandTimeoutMs
	}
	if ms < MinCommandTimeoutMs {
		ms = MinCommandTimeoutMs
	}
	if ms > MaxCommandTimeoutMs {
		ms = MaxCommandTimeoutMs
	}
	return time.Duration(ms) * time.Millisecond
}
