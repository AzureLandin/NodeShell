package app

import (
	"io"
	"log/slog"
	"time"

	"nodeshell/internal/apperror"
)

// diagnosticOperation is a fixed, code-owned label. Telemetry never derives
// operation names from runtime input.
type diagnosticOperation string

const (
	diagOperationGUIStartup              diagnosticOperation = "gui.startup"
	diagOperationGUIShutdown             diagnosticOperation = "gui.shutdown"
	diagOperationSessionsConnect         diagnosticOperation = "sessions.connect"
	diagOperationSessionsDisconnect      diagnosticOperation = "sessions.disconnect"
	diagOperationTransferEnqueueUpload   diagnosticOperation = "transfer.enqueue_upload"
	diagOperationTransferEnqueueDownload diagnosticOperation = "transfer.enqueue_download"
	diagOperationTransferChooseUpload    diagnosticOperation = "transfer.choose_upload_files"
	diagOperationTransferChooseDownload  diagnosticOperation = "transfer.choose_download_target"
	diagOperationTransferRetry           diagnosticOperation = "transfer.retry"
	diagOperationTransferCancel          diagnosticOperation = "transfer.cancel"
	diagOperationTransferClear           diagnosticOperation = "transfer.clear"
	diagOperationTransferClearCompleted  diagnosticOperation = "transfer.clear_completed"
	diagOperationTransferList            diagnosticOperation = "transfer.list"
	diagOperationTransferTask            diagnosticOperation = "transfer.task"
	diagOperationTerminalOutput          diagnosticOperation = "terminal.output"
)

type diagnosticOutcome string

const (
	diagOutcomeOK        diagnosticOutcome = "ok"
	diagOutcomeError     diagnosticOutcome = "error"
	diagOutcomeCancelled diagnosticOutcome = "cancelled"
)

const diagCodeNone = "NONE"

// diagnostics emits opt-in, local structured logs to stderr. Records contain
// only fixed labels, a coarse outcome, a whitelisted error code,
// operation-specific fixed fields and non-negative durations.
type diagnostics struct {
	logger *slog.Logger
}

// diagnosticsFromEnv enables telemetry only when NODESHELL_DIAGNOSTICS is
// exactly "1". A nil receiver is a disabled no-op.
func diagnosticsFromEnv(getenv func(string) string, w io.Writer) *diagnostics {
	if getenv("NODESHELL_DIAGNOSTICS") != "1" || w == nil {
		return nil
	}
	return &diagnostics{
		logger: slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}
}

func (d *diagnostics) record(op diagnosticOperation, err error, duration time.Duration) {
	if d == nil || d.logger == nil {
		return
	}
	outcome := diagOutcomeOK
	code := diagCodeNone
	if err != nil {
		outcome = diagOutcomeError
		code = apperror.SafeCode(err)
		if code == apperror.Cancelled {
			outcome = diagOutcomeCancelled
		}
	}
	if duration < 0 {
		duration = 0
	}
	d.logger.Info("nodeshell diagnostic",
		slog.String("operation", string(op)),
		slog.String("outcome", string(outcome)),
		slog.String("code", code),
		slog.Int64("duration_ms", duration.Milliseconds()),
	)
}

// diagnose starts timing op and returns the callback to defer once per
// instrumented function, passing its named return error. When diagnostics are
// disabled it returns a no-op without reading the clock or touching the logger.
func (a *App) diagnose(op diagnosticOperation, errp *error) func() {
	if a == nil || a.diag == nil {
		return noopDiagnose
	}
	started := time.Now()
	return func() {
		var err error
		if errp != nil {
			err = *errp
		}
		a.diag.record(op, err, time.Since(started))
	}
}

func noopDiagnose() {}
