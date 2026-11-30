package permission

import (
	"context"
	"fmt"
	"strings"
	"time"

	"nodeshell/internal/apperror"
)

// defaultNativeTimeout bounds a native prompt so a dialog backend that never
// returns cannot pin the MCP process forever.
const defaultNativeTimeout = 5 * time.Minute

func cancelWrap(cause error) error {
	if cause == nil {
		cause = context.Canceled
	}
	// Generic message: never echo command, path, or host into an error that
	// may surface in a tool result. errors.Is still matches the ctx cause
	// while apperror.CodeOf reports CANCELLED.
	return apperror.Wrap(apperror.Cancelled, "Permission cancelled", cause)
}

// PromptFunc is the native-dialog seam. Production uses platformPrompt
// (MessageBox / osascript / zenity); tests inject a fake so a `go test`
// never pops a real window. ctx is cancelled when Ask's parent is cancelled or
// its timeout elapses: macOS/Linux kill the dialog subprocess via
// exec.CommandContext, while Windows cannot dismiss MessageBoxW and Ask
// simply stops waiting on it.
type PromptFunc func(ctx context.Context, req Request) Decision

// NativeGate prompts with a blocking OS dialog. Used only by --mcp when
// mcpPermissionMode is local (the process has no WebView). Yes is allow-once;
// No (or a missing dialog backend) is deny. external mode never constructs it.
// Timeout bounds one prompt; <=0 selects defaultNativeTimeout.
type NativeGate struct {
	Timeout time.Duration
	Prompt  PromptFunc
}

// Ask runs the native dialog with a bounded context. macOS/Linux terminate the
// dialog subprocess via exec.CommandContext on cancellation; Windows cannot
// interrupt MessageBoxW, but Ask unblocks on ctx cancellation either way and
// fails closed with a CANCELLED coded error.
func (g *NativeGate) Ask(ctx context.Context, req Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return DecisionDeny, cancelWrap(err)
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = defaultNativeTimeout
	}
	promptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	prompt := g.Prompt
	if prompt == nil {
		prompt = platformPrompt
	}
	done := make(chan Decision, 1)
	go func() { done <- prompt(promptCtx, req) }()
	select {
	case d := <-done:
		if err := promptCtx.Err(); err != nil {
			return DecisionDeny, cancelWrap(err)
		}
		if d == DecisionAllowOnce || d == DecisionAllowSession {
			return d, nil
		}
		return DecisionDeny, nil
	case <-promptCtx.Done():
		return DecisionDeny, cancelWrap(promptCtx.Err())
	}
}

// nativeBody is the OS-dialog text. English on purpose: the MCP process has
// no i18n, and the dialog must never include file contents or secrets.
func nativeBody(req Request) string {
	who := "The sidebar agent"
	if req.Source == SourceMCP {
		who = "An MCP client"
	}
	host := strings.TrimSpace(req.Title)
	if host == "" {
		host = "the remote host"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s wants to %s on %s.\n\n", who, nativeAction(req.Tool), host)
	if req.Summary != "" {
		fmt.Fprintf(&b, "%s\n", Truncate(req.Summary))
	}
	if req.Detail != "" {
		fmt.Fprintf(&b, "%s\n", Truncate(req.Detail))
	}
	b.WriteString("\nAllow this operation?")
	s := b.String()
	const max = 2000
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}

func nativeAction(tool string) string {
	switch tool {
	case "bash", "run_command":
		return "run a command"
	case "sftp_write":
		return "write a remote file"
	case "sftp_upload":
		return "upload a file"
	case "sftp_download":
		return "download a file"
	default:
		return "perform a sensitive action"
	}
}
