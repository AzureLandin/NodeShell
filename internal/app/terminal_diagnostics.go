package app

import (
	"log/slog"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sessions"
)

// newTerminalOutputObserver adapts the opt-in diagnostics logger to the
// sessions domain callback. Diagnostics disabled => nil observer, so the
// session path stays untouched.
func newTerminalOutputObserver(diag *diagnostics) sessions.OutputObserver {
	if diag == nil || diag.logger == nil {
		return nil
	}
	return diag.recordTerminalOutput
}

// recordTerminalOutput emits one fixed, privacy-safe terminal.output summary.
// It logs no session ids, output bytes, or raw error text.
func (d *diagnostics) recordTerminalOutput(s sessions.OutputSummary) {
	if d == nil || d.logger == nil {
		return
	}
	outcome := diagOutcomeOK
	code := diagCodeNone
	if s.Discarded {
		outcome = diagOutcomeCancelled
		code = apperror.Cancelled
	} else if s.ErrorCode != "" {
		outcome = diagOutcomeError
		code = apperror.SafeCodeString(s.ErrorCode)
		if code == apperror.Cancelled {
			outcome = diagOutcomeCancelled
		}
	}
	d.logger.Info("nodeshell diagnostic",
		slog.String("operation", string(diagOperationTerminalOutput)),
		slog.String("outcome", string(outcome)),
		slog.String("code", code),
		slog.Int64("duration_ms", nonNegativeMillis(s.Duration)),
		slog.Int64("recv_bytes", nonNegativeInt(s.RecvBytes)),
		slog.Int64("emit_bytes", nonNegativeInt(s.EmitBytes)),
		slog.Int64("emit_batches", nonNegativeInt(s.EmitBatches)),
		slog.Int64("queue_peak", nonNegativeInt(s.QueuePeak)),
		slog.Int64("queue_waits", nonNegativeInt(s.QueueWaits)),
		slog.Int64("wait_ms", nonNegativeMillis(s.Wait)),
		slog.Int64("sink_ms", nonNegativeMillis(s.Sink)),
		slog.Bool("discarded", s.Discarded),
	)
}

func nonNegativeInt(v int64) int64 {
	return max(v, 0)
}

func nonNegativeMillis(d time.Duration) int64 {
	return nonNegativeInt(d.Milliseconds())
}
