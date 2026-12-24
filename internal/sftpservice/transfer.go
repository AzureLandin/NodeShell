package sftpservice

import (
	"context"
	"io"
	"time"
)

// transfer throttles and emits progress events. Initial and final events
// always fire; increments are throttled to 80ms (Electron parity).
type transfer struct {
	sink        EventSink
	sessionID   string
	direction   string
	name        string
	total       int64
	transferred int64
	lastEmit    time.Time
}

func newTransfer(sink EventSink, sessionID, direction, name string, total int64) *transfer {
	return &transfer{sink: sink, sessionID: sessionID, direction: direction, name: name, total: total}
}

func (t *transfer) emit(done bool) {
	now := time.Now()
	if !done && now.Sub(t.lastEmit) < 80*time.Millisecond {
		return
	}
	t.lastEmit = now
	t.sink.Emit(EventTransferProgress, ProgressEvent{
		SessionID:   t.sessionID,
		Direction:   t.direction,
		Name:        t.name,
		Transferred: t.transferred,
		Total:       t.total,
		Done:        done,
	})
}

func (t *transfer) add(n int) {
	t.transferred += int64(n)
	t.emit(false)
}

func (t *transfer) start() { t.emit(false) }

// finish emits the final done event; the transferred count is clamped to the
// total so a size mismatch never shows more than 100%.
func (t *transfer) finish() {
	if t.total > 0 && t.transferred < t.total {
		t.transferred = t.total
	}
	t.emit(true)
}

// fail emits done=true with the partial count (Electron parity: the old
// transferStream emitted a final event on the failure path too) so the UI
// clears its progress badge; the error itself surfaces via the binding.
func (t *transfer) fail() { t.emit(true) }

// contextProgressReader reports every byte read through onRead and checks ctx on every read.
type contextProgressReader struct {
	ctx    context.Context
	r      io.Reader
	onRead func(int)
}

func (c *contextProgressReader) Read(b []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := c.r.Read(b)
	if n > 0 && c.onRead != nil {
		c.onRead(n)
	}
	return n, err
}

func newThrottledProgress(total int64, onProgress func(transferred, total int64, finalizing bool)) (onRead func(int), onFinalizing func()) {
	if onProgress == nil {
		return nil, nil
	}
	onProgress(0, total, false)
	var transferred int64
	lastEmit := time.Now()
	onRead = func(n int) {
		transferred += int64(n)
		now := time.Now()
		if now.Sub(lastEmit) >= 80*time.Millisecond {
			lastEmit = now
			onProgress(transferred, total, false)
		}
	}
	onFinalizing = func() {
		onProgress(total, total, true)
	}
	return onRead, onFinalizing
}
