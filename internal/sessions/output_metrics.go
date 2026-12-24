package sessions

import (
	"time"

	"nodeshell/internal/apperror"
)

// OutputSummary is the privacy-safe terminal output summary delivered once
// when an interactive session ends. It carries no session id, terminal data,
// or raw error text.
type OutputSummary struct {
	Duration    time.Duration
	RecvBytes   int64
	EmitBytes   int64
	EmitBatches int64
	QueuePeak   int64
	QueueWaits  int64
	Wait        time.Duration
	Sink        time.Duration
	Discarded   bool
	// ErrorCode is the whitelisted apperror.SafeCode of the end fault, or ""
	// when the session ended without one.
	ErrorCode string
}

// OutputObserver receives one summary per published interactive session.
// It runs outside every manager and batcher lock, after batcher teardown.
type OutputObserver func(OutputSummary)

// startOutputClock records the interactive session start only when an
// observer is configured; disabled sessions never read the clock here.
func (m *Manager) startOutputClock() time.Time {
	if m == nil || m.outputObserver == nil {
		return time.Time{}
	}
	return time.Now()
}

// summarizeOutput snapshots the closed/discarded batcher and invokes the
// observer without holding any lock. It is called only from endOnce bodies,
// so each published session produces at most one summary.
func (s *Session) summarizeOutput() {
	if s == nil || s.batcher == nil || s.manager == nil || s.manager.outputObserver == nil {
		return
	}
	snap := s.batcher.snapshot()
	var lifetime time.Duration
	if !s.outputStarted.IsZero() {
		lifetime = time.Since(s.outputStarted)
	}
	summary := OutputSummary{
		Duration:    lifetime,
		RecvBytes:   snap.RecvBytes,
		EmitBytes:   snap.EmitBytes,
		EmitBatches: snap.EmitBatches,
		QueuePeak:   snap.QueuePeak,
		QueueWaits:  snap.QueueWaitCount,
		Wait:        time.Duration(snap.QueueWaitNs),
		Sink:        time.Duration(snap.SinkNs),
		Discarded:   snap.Discarded,
	}
	if err := s.firstFault.Load(); err != nil {
		summary.ErrorCode = apperror.SafeCode(*err)
	}
	s.manager.outputObserver(summary)
}
