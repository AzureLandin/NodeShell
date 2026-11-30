package permission

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/apperror"
)

// waitForAsks polls until sink has seen n EventAsk payloads (bounded).
func waitForAsks(t *testing.T, sink *recSink, n int) []Request {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := askPayloads(sink)
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d asks, got %d", n, len(got))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func askPayloads(sink *recSink) []Request {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var out []Request
	for _, e := range sink.events {
		if e.name == EventAsk {
			if req, ok := e.payload.(Request); ok {
				out = append(out, req)
			}
		}
	}
	return out
}

type askResult struct {
	decision Decision
	err      error
}

func startAsk(ctx context.Context, g *ChannelGate, req Request) <-chan askResult {
	ch := make(chan askResult, 1)
	go func() {
		d, err := g.Ask(ctx, req)
		ch <- askResult{decision: d, err: err}
	}()
	return ch
}

func awaitResult(t *testing.T, ch <-chan askResult, what string) askResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return askResult{}
	}
}

func requireCancelled(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected CANCELLED error, got nil", what)
	}
	if apperror.CodeOf(err) != apperror.Cancelled {
		t.Fatalf("%s: code = %q, want %q", what, apperror.CodeOf(err), apperror.Cancelled)
	}
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%s: err = %v, want context cancel in chain", what, err)
	}
}

// Duplicate prompts for the same content must coalesce: one EventAsk, one
// Decide unblocks every waiter with the same decision.
func TestChannelGateDeduplicatesIdenticalAsks(t *testing.T) {
	sink := &recSink{}
	g := NewChannelGate(sink)
	req := Request{Source: SourceAgent, Tool: "bash", SessionID: "s1", Title: "lab", Summary: "uptime"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := startAsk(ctx, g, req)
	b := startAsk(ctx, g, req)

	payloads := waitForAsks(t, sink, 1)
	time.Sleep(50 * time.Millisecond)
	if n := sink.count(EventAsk); n != 1 {
		t.Fatalf("EventAsk emitted %d times for duplicate asks, want 1", n)
	}
	g.Decide(payloads[0].ID, DecisionAllowOnce)
	ra := awaitResult(t, a, "first waiter")
	rb := awaitResult(t, b, "second waiter")
	if ra.err != nil || rb.err != nil {
		t.Fatalf("waiters err = %v / %v, want nil", ra.err, rb.err)
	}
	if ra.decision != DecisionAllowOnce || rb.decision != DecisionAllowOnce {
		t.Fatalf("waiters = %q / %q, want allow", ra.decision, rb.decision)
	}
}

// One coalesced waiter's cancellation must not disturb its siblings; the
// cancelled waiter sees a CANCELLED error and no EventClosed fires until the
// last waiter leaves.
func TestChannelGateCancelPenetratesToWaiters(t *testing.T) {
	sink := &recSink{}
	g := NewChannelGate(sink)
	req := Request{Source: SourceAgent, Tool: "bash", SessionID: "s1", Summary: "uptime"}

	ctxA, cancelA := context.WithCancel(context.Background())
	ctxB, cancelB := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelB()
	a := startAsk(ctxA, g, req)
	b := startAsk(ctxB, g, req)

	payloads := waitForAsks(t, sink, 1)
	id := payloads[0].ID

	cancelA()
	ra := awaitResult(t, a, "cancelled waiter")
	requireCancelled(t, ra.err, "cancelled waiter")
	if ra.decision != DecisionDeny {
		t.Fatalf("cancelled waiter decision = %q, want deny", ra.decision)
	}
	if n := sink.count(EventClosed); n != 0 {
		t.Fatalf("EventClosed = %d after one of two waiters cancelled, want 0", n)
	}
	// Sibling still pending: the single prompt answers it.
	select {
	case <-b:
		t.Fatal("sibling waiter returned before Decide")
	case <-time.After(50 * time.Millisecond):
	}
	g.Decide(id, DecisionAllowOnce)
	rb := awaitResult(t, b, "sibling waiter")
	if rb.err != nil || rb.decision != DecisionAllowOnce {
		t.Fatalf("sibling = %q %v, want allow nil", rb.decision, rb.err)
	}

	// A lone waiter that cancels withdraws the prompt exactly once.
	sink2 := &recSink{}
	g2 := NewChannelGate(sink2)
	ctx, cancel := context.WithCancel(context.Background())
	lone := startAsk(ctx, g2, Request{Tool: "bash", SessionID: "s9", Summary: "x"})
	waitForAsks(t, sink2, 1)
	cancel()
	rl := awaitResult(t, lone, "lone waiter")
	requireCancelled(t, rl.err, "lone waiter")
	if n := sink2.count(EventClosed); n != 1 {
		t.Fatalf("EventClosed = %d after lone cancel, want 1", n)
	}
}

// DisposeAll resolves every waiter with a CANCELLED error (never a silent
// deny) and rejects later asks fast.
func TestChannelGateDisposeAllResolvesAllWithError(t *testing.T) {
	sink := &recSink{}
	g := NewChannelGate(sink)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var chans []<-chan askResult
	for i, summary := range []string{"one", "two", "three"} {
		_ = i
		chans = append(chans, startAsk(ctx, g, Request{Tool: "bash", SessionID: "s1", Summary: summary}))
	}
	waitForAsks(t, sink, 3)

	var wg sync.WaitGroup
	results := make([]askResult, len(chans))
	for i, ch := range chans {
		wg.Add(1)
		go func(i int, ch <-chan askResult) {
			defer wg.Done()
			select {
			case r := <-ch:
				results[i] = r
			case <-time.After(2 * time.Second):
				t.Errorf("waiter %d did not return after DisposeAll", i)
			}
		}(i, ch)
	}
	g.DisposeAll()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("not all waiters returned after DisposeAll")
	}
	for i, r := range results {
		requireCancelled(t, r.err, "disposed waiter")
		if r.decision != DecisionDeny {
			t.Fatalf("disposed waiter %d decision = %q, want deny", i, r.decision)
		}
	}
	if n := sink.count(EventClosed); n != 3 {
		t.Fatalf("EventClosed = %d, want 3", n)
	}
	if _, err := g.Ask(ctx, Request{Tool: "bash", SessionID: "s1", Summary: "late"}); err == nil {
		t.Fatal("Ask after DisposeAll succeeded, want CANCELLED error")
	} else {
		requireCancelled(t, err, "post-dispose ask")
	}
	if n := sink.count(EventAsk); n != 3 {
		t.Fatalf("EventAsk = %d after post-dispose ask, want 3 (no new prompt)", n)
	}
}

// Out-of-order answers are ignored: only the FIFO head is decidable, and
// each answer lands on its own waiter (identity-bound completion).
func TestChannelGateFifoDecideOrder(t *testing.T) {
	sink := &recSink{}
	g := NewChannelGate(sink)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first := startAsk(ctx, g, Request{Tool: "bash", SessionID: "s1", Summary: "first"})
	waitForAsks(t, sink, 1)
	second := startAsk(ctx, g, Request{Tool: "bash", SessionID: "s1", Summary: "second"})
	payloads := waitForAsks(t, sink, 2)
	head, tail := payloads[0].ID, payloads[1].ID
	if head == tail {
		t.Fatalf("ask ids collided: %q", head)
	}

	// Answering the tail first must be ignored.
	g.Decide(tail, DecisionAllowOnce)
	select {
	case r := <-second:
		t.Fatalf("tail answered out of order: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case r := <-first:
		t.Fatalf("head answered by tail Decide: %+v", r)
	case <-time.After(20 * time.Millisecond):
	}

	g.Decide(head, DecisionDeny)
	rf := awaitResult(t, first, "head waiter")
	if rf.err != nil || rf.decision != DecisionDeny {
		t.Fatalf("head = %q %v, want deny nil", rf.decision, rf.err)
	}
	select {
	case r := <-second:
		t.Fatalf("tail answered by head Decide: %+v", r)
	case <-time.After(20 * time.Millisecond):
	}

	g.Decide(tail, DecisionAllowOnce)
	rs := awaitResult(t, second, "tail waiter")
	if rs.err != nil || rs.decision != DecisionAllowOnce {
		t.Fatalf("tail = %q %v, want allow nil", rs.decision, rs.err)
	}

	// Unknown ids never resolve anything.
	g.Decide("no-such-id", DecisionAllowOnce)
}

// Service.Authorize must let cancellation penetrate as CANCELLED while an
// explicit refusal stays PERMISSION_DENIED.
func TestServiceAuthorizePropagatesCancelVsDeny(t *testing.T) {
	sink := &recSink{}
	gate := NewChannelGate(sink)
	svc := NewService(ServiceDeps{Gate: gate})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- svc.Authorize(ctx, Request{Tool: "bash", SessionID: "s1", Summary: "uptime"})
	}()
	waitForAsks(t, sink, 1)
	cancel()
	select {
	case err := <-done:
		requireCancelled(t, err, "cancelled authorize")
	case <-time.After(2 * time.Second):
		t.Fatal("Authorize did not return after ctx cancel")
	}

	sink2 := &recSink{}
	gate2 := NewChannelGate(sink2)
	svc2 := NewService(ServiceDeps{Gate: gate2})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		done2 <- svc2.Authorize(ctx2, Request{Tool: "bash", SessionID: "s1", Summary: "uptime"})
	}()
	payloads := waitForAsks(t, sink2, 1)
	gate2.Decide(payloads[0].ID, DecisionDeny)
	select {
	case err := <-done2:
		if !errors.Is(err, ErrDenied) {
			t.Fatalf("deny authorize = %v, want ErrDenied", err)
		}
		if apperror.CodeOf(err) != apperror.PermissionDenied {
			t.Fatalf("deny code = %q, want PERMISSION_DENIED", apperror.CodeOf(err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Authorize did not return after Decide(deny)")
	}
}
