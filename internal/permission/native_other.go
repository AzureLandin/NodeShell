//go:build !windows && !darwin

package permission

import (
	"context"
	"errors"
	"os/exec"
)

// platformPrompt kills the dialog subprocess via exec.CommandContext when ctx
// is cancelled and never falls through to kdialog after a cancellation.
func platformPrompt(ctx context.Context, req Request) Decision {
	body := nativeBody(req)
	zenity := exec.CommandContext(ctx, "zenity", "--question", "--title=NodeShell", "--width=420", "--text", body)
	if err := zenity.Run(); err == nil {
		return DecisionAllowOnce
	} else if !errors.Is(err, exec.ErrNotFound) || ctx.Err() != nil {
		return DecisionDeny
	}
	kdialog := exec.CommandContext(ctx, "kdialog", "--yesno", body, "--title", "NodeShell")
	if kdialog.Run() == nil {
		return DecisionAllowOnce
	}
	return DecisionDeny
}
