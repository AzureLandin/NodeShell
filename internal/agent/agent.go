// Package agent runs a small tool-calling assistant against one already
// connected SSH session. It owns no transport of its own: the LLM is reached
// over an OpenAI-compatible HTTP endpoint through the Eino ADK, and every tool
// the model may call is served through BoundCaller → mcpcli.Runtime.Call, with
// the current session injected so the assistant can only ever touch the remote
// host the user is already looking at.
//
// The package deliberately implements only the loop (prompt -> stream ->
// tools -> stream) and none of the extras a full coding agent ships: no local
// filesystem access, no skills or extensions and no sub-agents. It does keep
// one conversation inside a context window: when the user configured a
// budget, the older turns are compacted into a summary before the request
// leaves NodeShell.
package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/model"

	"nodeshell/internal/apperror"
	"nodeshell/internal/mcpcli"
)

// Event names crossing the Wails boundary (mirrored by IPC in
// src/shared/types.ts).
const (
	EventDelta = "agent:delta"
	EventTool  = "agent:tool"
	EventDone  = "agent:done"
	EventError = "agent:error"
)

// Loop and payload limits. They bound what one run may put back into the
// transcript, so a talkative model cannot grow the request without end.
const (
	// DefaultExecTimeout bounds one bash tool call.
	DefaultExecTimeout = 60 * time.Second
	// DefaultRequestTimeout bounds one streamed LLM request.
	DefaultRequestTimeout = 120 * time.Second
	// MaxPromptBytes bounds one user prompt.
	MaxPromptBytes = 32 * 1024
	// MaxToolResultBytes bounds what one tool result contributes to the
	// transcript; longer output is truncated with a visible marker so the
	// model knows it is seeing a prefix.
	MaxToolResultBytes = 16 * 1024
	// MaxHistoryMessages bounds the transcript replayed to the model.
	MaxHistoryMessages = 40
	// MaxFileBytes is the remote text cap advertised to the model. The MCP
	// runtime enforces the same limit on read/write.
	MaxFileBytes = mcpcli.MaxFileBytes
)

// EventSink is the event emission seam; production emits through the Wails
// runtime, tests record. A nil sink is a no-op.
type EventSink interface {
	Emit(event string, payload any)
}

type nopSink struct{}

func (nopSink) Emit(string, any) {}

// Config is the resolved endpoint configuration for one run. APIKey never
// leaves this struct: it is only ever written to an outgoing Authorization
// header, never to an event, an error message or the transcript.
type Config struct {
	BaseURL string
	Model   string
	APIKey  string
	// ContextWindow is the estimated token budget of one conversation.
	// 0 means unlimited: the provider's own model limit applies and the
	// runtime never compacts the transcript.
	ContextWindow int
	// ThinkingStrength is the reasoning effort asked of the provider:
	// auto (the provider decides), low, medium or high.
	ThinkingStrength string
	// ContextCompression is off (no automatic compaction) or auto (the
	// runtime compacts the transcript when the budget runs out).
	ContextCompression string
}

// ErrNotConfigured is the pre-flight rejection for a missing API key or
// model. It is returned before a run starts, so the UI can point the user at
// settings instead of showing a failed run.
var ErrNotConfigured = &Error{Code: apperror.Unknown, Message: "Agent is not configured"}

// Error carries the stable code the frontend maps onto AppError.code.
// Messages are generic: no API key, no remote path and no raw command output.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// ErrorCode lets apperror.Format carry the stable code across IPC.
func (e *Error) ErrorCode() string { return e.Code }

func errf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// AppError is the coded error shape carried by agent:error (matches
// AppError in src/shared/types.ts).
type AppError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// DeltaEvent is one streamed assistant text fragment.
type DeltaEvent struct {
	SessionID string `json:"sessionId"`
	Delta     string `json:"delta"`
}

// ToolEvent reports one finished tool call. Summary is a short, display-ready
// line (the command or path); Detail is the first line of a failure, never a
// stack trace or a secret.
type ToolEvent struct {
	SessionID string `json:"sessionId"`
	CallID    string `json:"callId"`
	Name      string `json:"name"`
	Summary   string `json:"summary"`
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
}

// DoneEvent closes one run; exactly one is emitted per accepted prompt.
type DoneEvent struct {
	SessionID string `json:"sessionId"`
	Aborted   bool   `json:"aborted"`
}

// ErrorEvent reports a failure after the prompt was accepted. It is always
// followed by a DoneEvent.
type ErrorEvent struct {
	SessionID string   `json:"sessionId"`
	Error     AppError `json:"error"`
}

// Deps wires a Service. MaxTurns > 0 sets an explicit assistant turn limit
// (used in tests); zero (the default) means the Eino default budget of 20
// iterations. Zero timeouts fall back to the package defaults.
type Deps struct {
	Tools ToolCaller
	Sink  EventSink
	// Client is the HTTP client the provider requests go through. A nil
	// client means a plain http.Client without a timeout of its own; the
	// request timeout is applied per request instead.
	Client *http.Client
	// Model builds the chat model for one run. It is the seam the tests use:
	// a factory that returns a scripted model keeps every test off the
	// network. A nil factory means the OpenAI-compatible model built from
	// the run's Config.
	Model          ModelFactory
	MaxTurns       int
	ExecTimeout    time.Duration
	RequestTimeout time.Duration
}

// conversation is the per-session transcript plus the handle on its in-flight
// run. Only one run may be active per session: a second prompt is rejected
// rather than interleaved, so the transcript can never be appended to by two
// loops at once. Clear/Dispose replace or delete this pointer so an in-flight
// run cannot write back into the session the user just emptied.
type conversation struct {
	messages []chatMessage
	running  bool
	cancel   context.CancelFunc
	// done is closed when the run goroutine returns. DisposeAll waits on it
	// so SSH teardown cannot race an in-flight bash/sftp_write.
	done chan struct{}
}

// Service runs at most one agent loop per SSH session. State is per session
// and dropped when that session closes, so a torn-down SSH connection can
// never leave a transcript or a running loop behind.
type Service struct {
	tools          ToolCaller
	sink           EventSink
	client         *http.Client
	model          ModelFactory
	maxTurns       int
	execTimeout    time.Duration
	requestTimeout time.Duration

	// httpMu guards the derived HTTP client below. It is built once and
	// rebuilt if a caller swaps client or requestTimeout after New.
	httpMu      sync.Mutex
	httpCached  *http.Client
	httpFrom    *http.Client
	httpTimeout time.Duration

	// mu guards convs, detached and closed. It is never held while an LLM
	// request runs, a tool executes or an event is emitted.
	mu       sync.Mutex
	convs    map[string]*conversation
	detached map[string][]*conversation
	closed   bool
}

// New builds a Service.
func New(d Deps) *Service {
	if d.Sink == nil {
		d.Sink = nopSink{}
	}
	if d.Client == nil {
		// No client-level timeout: each request is bounded by its own budget
		// so a long stream is not cut off mid-answer.
		d.Client = &http.Client{}
	}
	if d.MaxTurns < 0 {
		d.MaxTurns = 0
	}
	if d.ExecTimeout <= 0 {
		d.ExecTimeout = DefaultExecTimeout
	}
	if d.RequestTimeout <= 0 {
		d.RequestTimeout = DefaultRequestTimeout
	}
	factory := d.Model
	svc := &Service{
		tools:          d.Tools,
		sink:           d.Sink,
		client:         d.Client,
		maxTurns:       d.MaxTurns,
		execTimeout:    d.ExecTimeout,
		requestTimeout: d.RequestTimeout,
		convs:          make(map[string]*conversation),
		detached:       make(map[string][]*conversation),
	}
	if factory != nil {
		svc.model = factory
	} else {
		svc.model = svc.openAIModel
	}
	return svc
}

// openAIModel builds the provider model for one run. ResponseHeaderTimeout
// bounds how long the provider may take to start answering without cutting off
// a healthy active SSE stream.
func (s *Service) openAIModel(ctx context.Context, cfg Config) (model.ToolCallingChatModel, error) {
	return newOpenAIModel(ctx, cfg, s.httpClient())
}

// httpClient returns the configured HTTP client with Timeout == 0 and a
// transport whose ResponseHeaderTimeout is s.requestTimeout. The derived
// client is built once and reused so concurrent runs share one transport;
// swapping s.client or s.requestTimeout rebuilds it.
func (s *Service) httpClient() *http.Client {
	s.httpMu.Lock()
	defer s.httpMu.Unlock()
	if s.httpCached != nil && s.httpFrom == s.client && s.httpTimeout == s.requestTimeout {
		return s.httpCached
	}
	client := *s.client
	client.Timeout = 0
	var tr *http.Transport
	switch t := client.Transport.(type) {
	case *http.Transport:
		tr = t.Clone()
	case nil:
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
	default:
		s.cacheHTTPClient(&client)
		return &client
	}
	if tr.ResponseHeaderTimeout == 0 {
		tr.ResponseHeaderTimeout = s.requestTimeout
	}
	client.Transport = tr
	s.cacheHTTPClient(&client)
	return &client
}

// cacheHTTPClient records the derived client while httpMu is held.
func (s *Service) cacheHTTPClient(client *http.Client) {
	s.httpFrom, s.httpTimeout, s.httpCached = s.client, s.requestTimeout, client
}

// Prompt accepts one user message for the session and starts a run in the
// background. cfg is the already-resolved endpoint (provider + model + key)
// for this send; switching models between prompts keeps the same transcript.
// It returns an error only for a pre-flight rejection (empty or oversized
// prompt, missing configuration, a run already in flight); once accepted,
// progress and failures are reported through the events, and exactly one
// DoneEvent closes the run.
func (s *Service) Prompt(sessionID, title, text string, cfg Config) error {
	prompt := strings.TrimSpace(text)
	if sessionID == "" {
		return errf(apperror.SessionNotFound, "Session not found")
	}
	if prompt == "" {
		return errf(apperror.Unknown, "Prompt is empty")
	}
	if len(prompt) > MaxPromptBytes {
		return errf(apperror.Unknown, "Prompt is too long")
	}
	if strings.TrimSpace(cfg.APIKey) == "" || strings.TrimSpace(cfg.Model) == "" ||
		strings.TrimSpace(cfg.BaseURL) == "" {
		return ErrNotConfigured
	}
	// A prompt that cannot fit the context window is rejected like an
	// oversized one: no compaction can make room for it.
	if contextLimit(cfg.ContextWindow) > 0 {
		own := []chatMessage{{Role: roleUser, Content: prompt}}
		if estimateContextTokens(systemPrompt(title), own) > contextLimit(cfg.ContextWindow) {
			return errf(apperror.Unknown, "Prompt does not fit the context window")
		}
	}

	var c *conversation
	var ctx context.Context
	var cancel context.CancelFunc
	var done chan struct{}
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return errf(apperror.Unknown, "Agent is shutting down")
		}
		if det := s.detached[sessionID]; len(det) > 0 {
			waitList := append([]*conversation(nil), det...)
			s.mu.Unlock()
			for _, d := range waitList {
				s.joinRun(d)
			}
			continue
		}
		c = s.convs[sessionID]
		if c == nil {
			c = &conversation{}
			s.convs[sessionID] = c
		}
		if c.running {
			s.mu.Unlock()
			return errf(apperror.Unknown, "Agent is still working on the previous message")
		}
		ctx, cancel = context.WithCancel(context.Background())
		done = make(chan struct{})
		c.running = true
		c.cancel = cancel
		c.done = done
		c.messages = trimHistory(append(c.messages, chatMessage{Role: roleUser, Content: prompt}))
		s.mu.Unlock()
		break
	}

	go s.run(ctx, cancel, done, sessionID, title, cfg, c)
	return nil
}

// Abort cancels the session's in-flight run; the run still emits its
// DoneEvent (with aborted set). Unknown sessions and idle runs are a no-op.
func (s *Service) Abort(sessionID string) {
	s.mu.Lock()
	var cancel context.CancelFunc
	if c := s.convs[sessionID]; c != nil {
		cancel = c.cancel
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Clear detaches the session's conversation so an in-flight run cannot write
// assistant/tool messages back into the transcript the user just emptied.
// The next prompt starts from a fresh history; the detached run is cancelled,
// tracked until it exits so Dispose/DisposeAll still join it, and its later
// events are dropped.
func (s *Service) Clear(sessionID string) {
	s.mu.Lock()
	old := s.convs[sessionID]
	if old == nil {
		s.mu.Unlock()
		return
	}
	s.convs[sessionID] = &conversation{}
	var cancel context.CancelFunc
	if old.running {
		s.detached[sessionID] = append(s.detached[sessionID], old)
		cancel = old.cancel
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Dispose forgets the session entirely (its SSH session is gone): the run is
// cancelled and the transcript dropped. Called from the session:closed path,
// so a reconnect never inherits the previous connection's conversation.
func (s *Service) Dispose(sessionID string) {
	s.mu.Lock()
	c := s.convs[sessionID]
	delete(s.convs, sessionID)
	det := s.detached[sessionID]
	delete(s.detached, sessionID)
	s.mu.Unlock()
	s.joinRun(c)
	for _, d := range det {
		s.joinRun(d)
	}
}

// DisposeAll cancels every run, joins the run goroutines, and drops every
// transcript (app shutdown). Later prompts are rejected instead of starting a
// run the WebView could never observe.
func (s *Service) DisposeAll() {
	s.mu.Lock()
	s.closed = true
	old := make([]*conversation, 0, len(s.convs))
	for id, c := range s.convs {
		old = append(old, c)
		delete(s.convs, id)
	}
	for id, det := range s.detached {
		old = append(old, det...)
		delete(s.detached, id)
	}
	s.mu.Unlock()
	for _, c := range old {
		s.joinRun(c)
	}
}

// joinRun cancels an in-flight run and waits for its goroutine so callers
// such as DisposeAll do not tear down SSH under a live tool call.
func (s *Service) joinRun(c *conversation) {
	if c == nil {
		return
	}
	s.mu.Lock()
	cancel := c.cancel
	done := c.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// run drives one accepted prompt to completion and always closes it with a
// single DoneEvent. A cancelled run reports aborted instead of an error: the
// user asked for the stop, so it is not a failure.
func (s *Service) run(ctx context.Context, cancel context.CancelFunc, done chan struct{}, sessionID, title string, cfg Config, c *conversation) {
	defer func() {
		cancel()
		s.mu.Lock()
		// c.done is replaced by every Prompt. Only the run whose done channel
		// is still current may clear the busy state; otherwise a finishing run
		// would clobber a prompt started from its EventDone callback.
		if cur := s.convs[sessionID]; cur == c && c.done == done {
			c.running = false
			c.cancel = nil
		}
		if det := s.detached[sessionID]; len(det) > 0 {
			for i, d := range det {
				if d == c {
					det = append(det[:i], det[i+1:]...)
					break
				}
			}
			if len(det) == 0 {
				delete(s.detached, sessionID)
			} else {
				s.detached[sessionID] = det
			}
		}
		s.mu.Unlock()
		close(done)
	}()
	err := s.loop(ctx, sessionID, title, cfg, c)
	s.reconcile(c)
	aborted := ctx.Err() != nil
	if err != nil && !aborted {
		s.emitIfCurrent(sessionID, c, EventError, ErrorEvent{SessionID: sessionID, Error: AppError{
			Code:    errorCode(err),
			Message: err.Error(),
		}})
	}
	s.mu.Lock()
	if cur := s.convs[sessionID]; cur == c {
		c.running = false
		c.cancel = nil
	}
	s.mu.Unlock()
	s.emitIfCurrent(sessionID, c, EventDone, DoneEvent{SessionID: sessionID, Aborted: aborted})
}

// loop hands the prompt to the Eino agent and folds whatever it produced
// back into the NodeShell transcript. The transcript stays the source of
// truth: it is replayed to the agent, and the agent's assistant and tool
// messages are appended to it afterwards.
//
// A transcript that outgrows the configured context window is compacted
// first, so the request that leaves NodeShell fits the provider's window.
func (s *Service) loop(ctx context.Context, sessionID, title string, cfg Config, c *conversation) error {
	s.prepareContext(ctx, sessionID, title, cfg, c)
	produced, err := s.runEino(ctx, sessionID, title, cfg, c)
	s.appendAll(c, produced)
	return err
}

// emitIfCurrent drops events for a run that has been Clear'd, Dispose'd or
// shut down, so a detached loop cannot refill the UI or emit after the
// WebView is gone. The closed/current check is released before Emit, matching
// the "mu is never held while an event is emitted" rule.
func (s *Service) emitIfCurrent(sessionID string, c *conversation, event string, payload any) {
	s.mu.Lock()
	live := !s.closed && s.convs[sessionID] == c
	s.mu.Unlock()
	if live {
		s.sink.Emit(event, payload)
	}
}

// snapshot returns a copy of the transcript, so the request is built from a
// stable view even if the conversation is cleared while the request is in
// flight. The system prompt is not part of it: the Eino agent carries it as
// its instruction.
func (s *Service) snapshot(c *conversation) []chatMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]chatMessage(nil), c.messages...)
}

// appendAll folds the messages of one run back into the transcript.
func (s *Service) appendAll(c *conversation, msgs []chatMessage) {
	if len(msgs) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c.messages = trimHistory(append(c.messages, msgs...))
}

// reconcile answers any tool call the run left open. A run stopped between the
// assistant's tool call and its result (abort, endpoint failure, step limit)
// would otherwise leave an unanswered tool_calls message in the transcript,
// and the API rejects that on the *next* prompt ??so the abort would break the
// conversation instead of just ending the run.
func (s *Service) reconcile(c *conversation) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last := -1
	for i := len(c.messages) - 1; i >= 0; i-- {
		if c.messages[i].Role == roleAssistant && len(c.messages[i].ToolCalls) > 0 {
			last = i
			break
		}
	}
	if last < 0 {
		return
	}
	answered := make(map[string]bool)
	for _, m := range c.messages[last+1:] {
		if m.Role == roleTool {
			answered[m.ToolCallID] = true
		}
	}
	for _, call := range c.messages[last].ToolCalls {
		if !answered[call.ID] {
			c.messages = append(c.messages, chatMessage{
				Role:       roleTool,
				ToolCallID: call.ID,
				Content:    "error: the run stopped before this call finished",
			})
		}
	}
	c.messages = trimHistory(c.messages)
}

// trimHistory caps the transcript from the front and then drops any leading
// tool result whose assistant call was cut away: an orphan tool message is
// rejected by the API, so the cap must never produce one.
func trimHistory(msgs []chatMessage) []chatMessage {
	if len(msgs) > MaxHistoryMessages {
		msgs = msgs[len(msgs)-MaxHistoryMessages:]
	}
	for len(msgs) > 0 && msgs[0].Role == roleTool {
		msgs = msgs[1:]
	}
	return msgs
}

// systemPrompt pins the assistant to the remote host of the current session.
// The title is the tab label the user sees, so the model refers to the host
// the same way the UI does.
func systemPrompt(title string) string {
	host := strings.TrimSpace(title)
	if host == "" {
		host = "the connected host"
	}
	return strings.Join([]string{
		"You are the assistant built into NodeShell, an SSH client.",
		"You are working on the remote host \"" + host + "\" through an SSH session the user already opened.",
		"Use the tools to inspect or change that remote host. You cannot see the user's local machine, and every path you pass to a tool is a remote path.",
		"Prefer read-only commands first, and state what a command will change before running anything destructive.",
		"Commands run non-interactively: they cannot prompt, page or wait for input.",
		"Keep answers short and concrete, and reply in the language the user writes in.",
	}, "\n")
}

// errorCode extracts the stable code from a coded error; a cancelled context
// is CANCELLED and a deadline is TIMEOUT so the UI can tell a user stop from
// a stalled endpoint.
func errorCode(err error) string {
	var coded apperror.Coded
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	switch {
	case errors.Is(err, context.Canceled):
		return apperror.Cancelled
	case errors.Is(err, context.DeadlineExceeded):
		return apperror.Timeout
	}
	return apperror.Unknown
}

// firstLine returns the first line of s, bounded, for the tool event detail.
func firstLine(s string) string {
	line := s
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	const max = 200
	if len(line) > max {
		return truncateUTF8Bytes(line, max) + "…"
	}
	return line
}

// truncateUTF8Bytes returns a prefix of s of at most maxBytes bytes without
// splitting a multi-byte UTF-8 rune.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
