package permission

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"

	"nodeshell/internal/apperror"
)

// askOutcome is the terminal state of one pending ask. Exactly one of err or
// decision is meaningful: err != nil means the ask was cancelled (session
// close, shutdown, or ctx done) and Ask reports (DecisionDeny, err) with a
// CANCELLED code; err == nil means the user answered and Ask reports
// (decision, nil).
type askOutcome struct {
	decision Decision
	err      error
}

// pendingAsk is one prompt on screen. Several Ask callers with the same
// dedupKey coalesce onto one entry (waiters > 1) so a retried tool call does
// not pop a second modal; seq orders entries FIFO so Decide can only complete
// the head, mirroring the frontend usePermissionQueue guard
// (queue[0]?.id !== id blocks out-of-order answers).
type pendingAsk struct {
	sessionID string
	key       string
	seq       int64
	waiters   int
	done      chan struct{}
	result    *askOutcome
}

// ChannelGate prompts through Wails events and unblocks when the renderer
// calls Decide. One Gate serves every session; pending asks are keyed by id
// so two tools cannot steal each other's answer.
//
// Concurrency contract (mirrors features/permissions/usePermissionQueue):
//   - deduplicate: same content key while pending joins the existing ask and
//     emits exactly one EventAsk.
//   - pending-decision guard: Decide only completes the FIFO head; unknown,
//     already-resolved, or out-of-order ids are ignored so a late answer can
//     never resolve the wrong waiter (identity-bound completion). A failed
//     Decide delivery leaves the ask pending, so the user can retry.
//   - dispose unsubscribe: CancelSession/DisposeAll resolve every affected
//     waiter with a CANCELLED error and emit EventClosed per id; the backend
//     session/timeout policy owns that termination, the frontend only stops
//     observing.
type ChannelGate struct {
	emit   Emitter
	nextID func() string

	mu       sync.Mutex
	pending  map[string]*pendingAsk
	byKey    map[string]string
	seq      int64
	disposed bool
}

// NewChannelGate builds a Gate that emits EventAsk on emit. A nil emitter
// still waits for Decide, so a test can drive the channel without a UI.
func NewChannelGate(emit Emitter) *ChannelGate {
	return &ChannelGate{
		emit:    emit,
		nextID:  uuid.NewString,
		pending: map[string]*pendingAsk{},
		byKey:   map[string]string{},
	}
}

// dedupKey identifies duplicate prompts. The generated ID is excluded on
// purpose: two tool calls asking the same thing while one is already on
// screen must share that ask instead of stacking modals.
func dedupKey(req Request) string {
	return strings.Join([]string{
		req.Source, req.Tool, req.SessionID, req.Title, req.Summary, req.Detail,
	}, "\x00")
}

// cancelErr wraps cause as a CANCELLED coded error. errors.Is still matches
// context.Canceled / context.DeadlineExceeded through Unwrap, while
// apperror.CodeOf reports CANCELLED so the frontend can tell a user stop or
// session close apart from an explicit deny.
func cancelErr(msg string, cause error) error {
	if cause == nil {
		cause = context.Canceled
	}
	return apperror.Wrap(apperror.Cancelled, msg, cause)
}

// Ask emits the prompt and blocks until Decide, CancelSession, DisposeAll or
// ctx cancellation. A cancelled ask emits EventClosed so the modal does not
// stick after the user hits stop. Duplicate content while pending joins the
// existing ask (one EventAsk); the last waiter to leave with a cancelled ctx
// closes the prompt so it never dangles.
func (g *ChannelGate) Ask(ctx context.Context, req Request) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return DecisionDeny, cancelErr("Permission cancelled", err)
	}
	id, p, isNew, emitReq := g.joinOrCreate(req)
	if isNew && g.emit != nil {
		g.emit.Emit(EventAsk, emitReq)
	}
	return g.wait(ctx, id, p)
}

// joinOrCreate registers req or joins the pending ask with the same dedup
// key. It reports the entry id, the entry, whether this caller created it
// (and must trigger the single EventAsk with emitReq), and the request to
// emit.
func (g *ChannelGate) joinOrCreate(req Request) (string, *pendingAsk, bool, Request) {
	key := dedupKey(req)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.disposed {
		p := &pendingAsk{
			sessionID: req.SessionID,
			key:       key,
			done:      make(chan struct{}),
		}
		p.result = &askOutcome{err: cancelErr("Permission cancelled: shutting down", context.Canceled)}
		close(p.done)
		return "", p, false, req
	}
	if existingID, ok := g.byKey[key]; ok {
		if p, ok := g.pending[existingID]; ok && p.result == nil {
			p.waiters++
			return existingID, p, false, req
		}
		delete(g.byKey, key)
	}
	id := g.nextID()
	for i := 0; i < 8 && g.pending[id] != nil; i++ {
		id = id + "#" + strings.Repeat("x", i+1)
	}
	if g.pending[id] != nil {
		id = uuid.NewString()
	}
	g.seq++
	p := &pendingAsk{
		sessionID: req.SessionID,
		key:       key,
		seq:       g.seq,
		waiters:   1,
		done:      make(chan struct{}),
	}
	g.pending[id] = p
	g.byKey[key] = id
	emitReq := req
	emitReq.ID = id
	return id, p, true, emitReq
}

// wait blocks until the entry completes or ctx ends. One waiter's
// cancellation never disturbs coalesced siblings; the last waiter to cancel
// resolves the entry so the UI prompt is withdrawn exactly once.
func (g *ChannelGate) wait(ctx context.Context, id string, p *pendingAsk) (Decision, error) {
	select {
	case <-p.done:
		return p.completedResult()
	case <-ctx.Done():
	}
	// A completion that won the race still wins for this waiter.
	select {
	case <-p.done:
		return p.completedResult()
	default:
	}
	cause := ctx.Err()
	if cause == nil {
		cause = context.Canceled
	}
	g.mu.Lock()
	if cur, ok := g.pending[id]; !ok || cur != p || p.result != nil {
		// Resolved concurrently (Decide/Cancel/Dispose won): report that.
		g.mu.Unlock()
		select {
		case <-p.done:
			return p.completedResult()
		default:
			return DecisionDeny, cancelErr("Permission cancelled", cause)
		}
	}
	p.waiters--
	if p.waiters > 0 {
		g.mu.Unlock()
		return DecisionDeny, cancelErr("Permission cancelled", cause)
	}
	p.result = &askOutcome{err: cancelErr("Permission cancelled", cause)}
	close(p.done)
	delete(g.pending, id)
	if g.byKey[p.key] == id {
		delete(g.byKey, p.key)
	}
	g.mu.Unlock()
	if id != "" && g.emit != nil {
		g.emit.Emit(EventClosed, ClosedEvent{ID: id})
	}
	return DecisionDeny, cancelErr("Permission cancelled", cause)
}

// completedResult reports the stored outcome. Done is already closed, so the
// result is stable without holding the lock.
func (p *pendingAsk) completedResult() (Decision, error) {
	if p.result == nil {
		return DecisionDeny, cancelErr("Permission cancelled", context.Canceled)
	}
	if p.result.err != nil {
		return DecisionDeny, p.result.err
	}
	return p.result.decision, nil
}

// Decide unblocks the matching Ask. Unknown, already-resolved, or
// out-of-order ids are ignored: only the FIFO head is answerable, so a
// later ask can never complete before an earlier one. A failed delivery on
// the frontend leaves the ask pending and retryable.
func (g *ChannelGate) Decide(id string, d Decision) {
	if g == nil || id == "" {
		return
	}
	g.mu.Lock()
	p, ok := g.pending[id]
	if !ok || p.result != nil {
		g.mu.Unlock()
		return
	}
	if head := g.headLocked(); head != id {
		g.mu.Unlock()
		return
	}
	p.result = &askOutcome{decision: d}
	close(p.done)
	delete(g.pending, id)
	if g.byKey[p.key] == id {
		delete(g.byKey, p.key)
	}
	g.mu.Unlock()
}

// CancelSession resolves every pending ask for the session with a CANCELLED
// error (FIFO order) and emits closed for each, so a disconnected host
// cannot leave a modal on screen. The backend session policy owns this
// termination; the frontend only unsubscribes.
func (g *ChannelGate) CancelSession(sessionID string) {
	if g == nil || sessionID == "" {
		return
	}
	ids := g.failMatching(
		func(p *pendingAsk) bool { return p.sessionID == sessionID },
		"Permission cancelled: session closed",
		false,
	)
	g.emitClosed(ids)
}

// DisposeAll resolves every pending ask with a CANCELLED error (FIFO order)
// and rejects future asks (app shutdown). Waiters see an error, never a
// silent deny.
func (g *ChannelGate) DisposeAll() {
	if g == nil {
		return
	}
	ids := g.failMatching(
		func(*pendingAsk) bool { return true },
		"Permission cancelled: shutting down",
		true,
	)
	g.emitClosed(ids)
}

// failMatching resolves every matching entry with a CANCELLED error and
// returns the affected ids in FIFO (seq) order. When dispose is true the
// gate is marked shut down so post-shutdown Ask fails fast instead of
// queueing a prompt nobody will answer.
func (g *ChannelGate) failMatching(match func(*pendingAsk) bool, msg string, dispose bool) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	type hit struct {
		id  string
		seq int64
	}
	var hits []hit
	for id, p := range g.pending {
		if p.result != nil {
			continue
		}
		if !match(p) {
			continue
		}
		p.result = &askOutcome{err: cancelErr(msg, context.Canceled)}
		close(p.done)
		hits = append(hits, hit{id: id, seq: p.seq})
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].seq < hits[j].seq })
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		if p, ok := g.pending[h.id]; ok {
			delete(g.pending, h.id)
			if g.byKey[p.key] == h.id {
				delete(g.byKey, p.key)
			}
		}
		ids = append(ids, h.id)
	}
	if dispose {
		g.disposed = true
	}
	return ids
}

// headLocked returns the FIFO-head pending id (smallest seq). Callers must
// hold mu.
func (g *ChannelGate) headLocked() string {
	head := ""
	var min int64
	for id, p := range g.pending {
		if p.result != nil {
			continue
		}
		if head == "" || p.seq < min {
			head, min = id, p.seq
		}
	}
	return head
}

func (g *ChannelGate) emitClosed(ids []string) {
	if g.emit == nil {
		return
	}
	for _, id := range ids {
		g.emit.Emit(EventClosed, ClosedEvent{ID: id})
	}
}
