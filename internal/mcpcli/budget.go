package mcpcli

import (
	"context"
	"errors"
	"sync"
)

const DefaultMaxOutputBudgetBytes = 128 << 20

var errResponseTooLarge = errors.New("response exceeds the output byte budget")

// Separate process-wide pools prevent a deadlock in which captured results
// hold all the memory while waiting to reserve space for their JSON frames.
var (
	processOutputBudget   = newByteBudget(DefaultMaxOutputBudgetBytes)
	processResponseBudget = newByteBudget(DefaultMaxOutputBudgetBytes)
)

type byteBudget struct {
	max     int
	mu      sync.Mutex
	used    int
	changed chan struct{}
}

func newByteBudget(max int) *byteBudget {
	return &byteBudget{max: max, changed: make(chan struct{})}
}

func (b *byteBudget) acquire(ctx context.Context, n int) (func(), error) {
	if n > b.max {
		return nil, errResponseTooLarge
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		b.mu.Lock()
		if n <= b.max-b.used {
			b.used += n
			b.mu.Unlock()
			return func() {
				b.mu.Lock()
				b.used -= n
				close(b.changed)
				b.changed = make(chan struct{})
				b.mu.Unlock()
			}, nil
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// captureScope extends a server worker’s capture reservation until it has
// encoded or discarded the result. Standalone Runtime calls release on return.
type captureScope struct{ releases []func() }
type captureScopeKey struct{}

func (s *captureScope) close() {
	for _, release := range s.releases {
		release()
	}
}
