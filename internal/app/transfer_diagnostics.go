package app

import (
	"log/slog"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sftpservice"
)

// transferDiagnosticSink observes transfer task events for opt-in diagnostics
// and forwards every event to the next sink unchanged. It keeps no state, so
// no task identifiers or per-transfer maps are retained.
type transferDiagnosticSink struct {
	next sftpservice.EventSink
	diag *diagnostics
}

func newTransferDiagnosticSink(next sftpservice.EventSink, diag *diagnostics) *transferDiagnosticSink {
	return &transferDiagnosticSink{next: next, diag: diag}
}

func (s *transferDiagnosticSink) Emit(event string, payload any) {
	if s == nil {
		return
	}
	if s.diag != nil && event == sftpservice.EventTransferTask {
		switch dto := payload.(type) {
		case sftpservice.TransferTaskDTO:
			s.diag.recordTransfer(dto)
		case *sftpservice.TransferTaskDTO:
			if dto != nil {
				s.diag.recordTransfer(*dto)
			}
		}
	}
	if s.next != nil {
		s.next.Emit(event, payload)
	}
}

// recordTransfer emits a single terminal-outcome record. Non-terminal states
// and events with an unrecognised direction are ignored; raw fields from the
// DTO are never logged.
func (d *diagnostics) recordTransfer(dto sftpservice.TransferTaskDTO) {
	if d == nil || d.logger == nil {
		return
	}
	outcome, code, ok := transferDiagnosticOutcome(dto.State)
	if !ok {
		return
	}
	direction, ok := transferDiagnosticDirection(dto.Direction)
	if !ok {
		return
	}
	queueMS, runMS := transferDiagnosticTimings(dto)
	d.logger.Info("nodeshell diagnostic",
		slog.String("operation", string(diagOperationTransferTask)),
		slog.String("outcome", outcome),
		slog.String("code", code),
		slog.String("direction", direction),
		slog.Int64("queue_ms", queueMS),
		slog.Int64("run_ms", runMS),
		slog.Int64("duration_ms", queueMS+runMS),
	)
}

// transferDiagnosticOutcome maps terminal transfer states onto fixed coarse
// outcome and error-code labels.
func transferDiagnosticOutcome(state sftpservice.TransferState) (outcome, code string, ok bool) {
	switch state {
	case sftpservice.StateSucceeded:
		return string(diagOutcomeOK), diagCodeNone, true
	case sftpservice.StateFailed:
		return string(diagOutcomeError), apperror.Unknown, true
	case sftpservice.StateCancelled:
		return "cancelled", apperror.Cancelled, true
	default:
		return "", "", false
	}
}

func transferDiagnosticDirection(direction sftpservice.TransferDirection) (string, bool) {
	switch direction {
	case sftpservice.DirectionUpload:
		return "upload", true
	case sftpservice.DirectionDownload:
		return "download", true
	default:
		return "", false
	}
}

// transferDiagnosticTimings derives queue and run durations from the task's
// Unix-millisecond timestamps, clamping missing, inverted, or negative spans.
func transferDiagnosticTimings(dto sftpservice.TransferTaskDTO) (queueMS, runMS int64) {
	if dto.StartedAt <= 0 {
		return nonNegativeDelta(dto.FinishedAt, dto.CreatedAt), 0
	}
	queueMS = nonNegativeDelta(dto.StartedAt, dto.CreatedAt)
	runMS = nonNegativeDelta(dto.FinishedAt, dto.StartedAt)
	return queueMS, runMS
}

func nonNegativeDelta(later, earlier int64) int64 {
	if later <= 0 || earlier <= 0 || later < earlier {
		return 0
	}
	return later - earlier
}
