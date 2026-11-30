package permission

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// assertEventOrder enforces the EventAsk/EventClosed protocol seen by the
// renderer: at most one of each per id, never EventClosed before the matching
// EventAsk, and every emitted ask is eventually closed by a cancellation path.
func assertEventOrder(t *testing.T, sink *recSink, label string) {
	t.Helper()
	sink.mu.Lock()
	events := append([]recEvent(nil), sink.events...)
	sink.mu.Unlock()

	askAt := map[string]int{}
	closedAt := map[string]int{}
	for i, e := range events {
		switch e.name {
		case EventAsk:
			req, ok := e.payload.(Request)
			if !ok {
				t.Fatalf("%s: EventAsk payload %T, want Request", label, e.payload)
			}
			if _, dup := askAt[req.ID]; dup {
				t.Fatalf("%s: duplicate EventAsk for id %q", label, req.ID)
			}
			askAt[req.ID] = i
		case EventClosed:
			ev, ok := e.payload.(ClosedEvent)
			if !ok {
				t.Fatalf("%s: EventClosed payload %T, want ClosedEvent", label, e.payload)
			}
			if _, dup := closedAt[ev.ID]; dup {
				t.Fatalf("%s: duplicate EventClosed for id %q", label, ev.ID)
			}
			closedAt[ev.ID] = i
		}
	}
	for id, ci := range closedAt {
		if ai, ok := askAt[id]; ok && ai > ci {
			t.Fatalf("%s: EventClosed for %q at %d precedes its EventAsk at %d", label, id, ci, ai)
		}
	}
	for id := range askAt {
		if _, ok := closedAt[id]; !ok {
			t.Fatalf("%s: EventAsk for %q has no matching EventClosed", label, id)
		}
	}
}

// gatedAskSink blocks the first EventAsk inside Emit so a test can resolve the
// entry (CancelSession) while the emission is in flight — the exact window in
// which the old join-then-emit order could deliver Closed first.
type gatedAskSink struct {
	inner   *recSink
	entered chan struct{}
	release chan struct{}
}

func (s *gatedAskSink) Emit(name string, payload any) {
	if name == EventAsk {
		select {
		case s.entered <- struct{}{}:
		default:
		}
		<-s.release
	}
	s.inner.Emit(name, payload)
}

// Regression: a resolver that wins while EventAsk is being delivered must not
// publish EventClosed first. Lock order emitMu -> mu makes either outcome
// legal (Ask then Closed, or no Ask at all), never Closed then Ask.
func TestChannelGateNeverEmitsClosedBeforeAsk(t *testing.T) {
	inner := &recSink{}
	sink := &gatedAskSink{inner: inner, entered: make(chan struct{}, 1), release: make(chan struct{})}
	g := NewChannelGate(sink)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := startAsk(ctx, g, Request{Tool: "bash", SessionID: "s1", Summary: "race"})
	select {
	case <-sink.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Ask never reached the emitter")
	}

	cancelDone := make(chan struct{})
	go func() {
		g.CancelSession("s1")
		close(cancelDone)
	}()
	// Wait (bounded) until the entry is resolved: CancelSession set the
	// result and is now parked on emitMu behind the in-flight EventAsk.
	deadline := time.Now().Add(2 * time.Second)
	for {
		g.mu.Lock()
		pending := len(g.pending)
		g.mu.Unlock()
		if pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("CancelSession did not resolve the pending ask")
		}
		time.Sleep(time.Millisecond)
	}
	close(sink.release)
	<-cancelDone

	r := awaitResult(t, done, "ask after concurrent cancel")
	requireCancelled(t, r.err, "ask after concurrent cancel")
	assertEventOrder(t, inner, "gated cancel race")
	if n := inner.count(EventAsk); n != 1 {
		t.Fatalf("EventAsk = %d, want 1", n)
	}
}

// Stress the same invariant with many asks racing CancelSession/DisposeAll and
// ctx cancellation: no id may ever be closed before it is asked.
func TestChannelGateEventOrderUnderConcurrentTeardown(t *testing.T) {
	for round := 0; round < 20; round++ {
		sink := &recSink{}
		g := NewChannelGate(sink)
		ctx, cancel := context.WithCancel(context.Background())

		const asks = 12
		results := make([]<-chan askResult, asks)
		for i := range results {
			results[i] = startAsk(ctx, g, Request{
				Tool:      "bash",
				SessionID: "s1",
				Summary:   fmt.Sprintf("round-%d-ask-%d", round, i),
			})
		}

		resolverDone := make(chan struct{})
		go func() {
			if round%2 == 0 {
				g.CancelSession("s1")
			} else {
				g.DisposeAll()
			}
			close(resolverDone)
		}()
		cancel()
		<-resolverDone
		for _, ch := range results {
			_ = awaitResult(t, ch, "teardown waiter")
		}
		assertEventOrder(t, sink, fmt.Sprintf("round %d", round))
	}
}

// blockGate parks every Ask until the test supplies a decision, so the
// Service's session generation can be advanced while an answer is in flight.
type blockGate struct {
	entered chan struct{}
	release chan Decision
}

func newBlockGate() *blockGate {
	return &blockGate{entered: make(chan struct{}, 16), release: make(chan Decision, 16)}
}

func (g *blockGate) Ask(context.Context, Request) (Decision, error) {
	g.entered <- struct{}{}
	return <-g.release, nil
}

func awaitEntered(t *testing.T, gate *blockGate, what string) {
	t.Helper()
	select {
	case <-gate.entered:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s never reached the gate (a stale grant may have allowed it)", what)
	}
}

func authorizeAsync(svc *Service, ctx context.Context, req Request) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- svc.Authorize(ctx, req) }()
	return ch
}

func awaitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not return", what)
		return nil
	}
}

// A late allow-session answer for a session that was already forgotten must
// not recreate the grant; the next call must ask again. A grant decided after
// the forget (new generation) is still remembered, and a late answer after
// DisposeAll is refused too.
func TestServiceRememberRejectedForStaleSessionGeneration(t *testing.T) {
	gate := newBlockGate()
	svc := NewService(ServiceDeps{Gate: gate})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req := Request{Tool: "bash", SessionID: "s1", Summary: "uptime"}

	first := authorizeAsync(svc, ctx, req)
	awaitEntered(t, gate, "first authorization")
	svc.ForgetSession("s1")
	gate.release <- DecisionAllowSession
	if err := awaitErr(t, first, "first authorization"); err != nil {
		t.Fatalf("first authorization = %v, want allow", err)
	}
	if svc.remembered("s1", "bash") {
		t.Fatal("late allow-session answer recreated a grant after ForgetSession")
	}

	// New generation: the next call must prompt (not reuse the stale grant)
	// and its own answer is remembered.
	second := authorizeAsync(svc, ctx, req)
	awaitEntered(t, gate, "second authorization")
	gate.release <- DecisionAllowSession
	if err := awaitErr(t, second, "second authorization"); err != nil {
		t.Fatalf("second authorization = %v, want allow", err)
	}
	if !svc.remembered("s1", "bash") {
		t.Fatal("allow-session answer for the live generation was not remembered")
	}

	// Shutdown: an in-flight answer must not repopulate the cleared cache.
	shutdownReq := Request{Tool: "bash", SessionID: "s2", Summary: "shutdown"}
	third := authorizeAsync(svc, ctx, shutdownReq)
	awaitEntered(t, gate, "third authorization")
	svc.DisposeAll()
	gate.release <- DecisionAllowSession
	if err := awaitErr(t, third, "third authorization"); err != nil {
		t.Fatalf("third authorization = %v, want allow", err)
	}
	if svc.remembered("s2", "bash") {
		t.Fatal("late allow-session answer recreated a grant after DisposeAll")
	}
}
