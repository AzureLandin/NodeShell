// Package permission gates sensitive agent and MCP tool calls.
//
// User-consent (whether the human allowed this tool call) is separate from
// NodeShell safety checks (argument validation, home-path guard, host keys,
// session limits, timeouts). This package only implements user-consent.
//
// The GUI sidebar agent always uses ChannelGate plus the persisted
// permissionPolicy. The --mcp process uses MCPMode: external (default) leaves
// consent to the MCP client and does not construct NativeGate; local keeps
// NativeGate as a compatibility prompt. A nil Authorizer/Gate allows the
// consent step (tests and MCP external) but must never be treated as a
// licence to skip path, session, or host-key checks.
package permission

import (
	"context"
	"strings"
	"sync"

	"nodeshell/internal/apperror"
)

// Event names crossing the Wails boundary (GUI only). MCP never emits these:
// it has no WebView, so it prompts through NativeGate instead.
const (
	EventAsk    = "permission:ask"
	EventClosed = "permission:closed"
)

// Source identifies which caller is asking, so the dialog can label it.
const (
	SourceAgent = "agent"
	SourceMCP   = "mcp"
)

// Policy is the persisted setting (settings.permissionPolicy).
type Policy string

const (
	PolicyAsk   Policy = "ask"
	PolicyAllow Policy = "allow"
	PolicyDeny  Policy = "deny"
)

// MCPMode is how the --mcp process handles user consent. It never disables
// NodeShell safety checks.
type MCPMode string

const (
	// MCPModeExternal leaves user consent to the MCP client. Default.
	MCPModeExternal MCPMode = "external"
	// MCPModeLocal shows a NodeShell native confirmation dialog.
	MCPModeLocal MCPMode = "local"
)

// Decision is one answer to an ask. MCP native dialogs only produce once or
// deny; allow-session is a GUI convenience.
type Decision string

const (
	DecisionDeny         Decision = "deny"
	DecisionAllowOnce    Decision = "allow"
	DecisionAllowSession Decision = "allow-session"
)

// Request is the prompt payload. Summary/Detail must never carry file
// contents, passwords or API keys — only a command, a path, or a byte count.
type Request struct {
	ID        string `json:"id"`
	Source    string `json:"source"`
	Tool      string `json:"tool"`
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
	Summary   string `json:"summary"`
	Detail    string `json:"detail,omitempty"`
}

// ClosedEvent tells the GUI to drop a prompt that was cancelled (abort,
// session close) rather than answered.
type ClosedEvent struct {
	ID string `json:"id"`
}

// Error is the coded denial returned to the tool caller. The message is
// generic: no command, path or host name, so it is safe to put in a tool
// result or an MCP error string.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string     { return e.Message }
func (e *Error) ErrorCode() string { return e.Code }

// ErrDenied is the stable failure for a rejected ask. Cancelled asks
// (ctx done, session close, shutdown) report a CANCELLED coded error instead
// so the caller can tell a stop from a deny; see ChannelGate.
var ErrDenied = &Error{Code: apperror.PermissionDenied, Message: "Permission denied"}

// Authorizer is the surface agent and MCP call before a sensitive tool runs.
type Authorizer interface {
	Authorize(ctx context.Context, req Request) error
}

// Gate blocks until the user answers one ask. Production gates honour ctx
// cancellation by returning deny; tests inject an immediate Decision.
type Gate interface {
	Ask(ctx context.Context, req Request) (Decision, error)
}

// Emitter is the event seam ChannelGate uses; production is the Wails sink.
// Emit must be synchronous and must not call back into the gate: prompt and
// closure events are emitted under the gate's event-order lock.
type Emitter interface {
	Emit(event string, payload any)
}

// PolicyFunc is read on every Authorize so a settings change applies to the
// next tool call without rebuilding the service.
type PolicyFunc func() Policy

// ServiceDeps wires a Service.
type ServiceDeps struct {
	Gate   Gate
	Policy PolicyFunc
}

// Service applies the persisted policy, a per-session allowlist, and the
// inner Gate. Nil Gate with policy "ask" allows (tests / headless).
//
// Session-lifetime guard: an allow-session answer can arrive after the session
// was forgotten (ForgetSession) because Authorize is still blocked in Ask.
// sessGen is bumped by ForgetSession and captured before each Ask, so a grant
// decided for the old connection can never repopulate a cache the session
// close already cleared. disposed refuses late grants after shutdown for the
// same reason. Memory cost is one uint64 per forgotten session id, which is
// negligible and cannot be freed safely (a closed id may still have waiters).
type Service struct {
	gate   Gate
	policy PolicyFunc

	mu       sync.Mutex
	allowed  map[string]bool
	sessGen  map[string]uint64
	disposed bool
}

// NewService builds a Service.
func NewService(d ServiceDeps) *Service {
	return &Service{
		gate:    d.Gate,
		policy:  d.Policy,
		allowed: map[string]bool{},
		sessGen: map[string]uint64{},
	}
}

// Sensitive reports whether the named tool may change the remote host or
// move files. Reads and listings are not gated: the user is already on that
// host (GUI) or already connected the MCP session.
func Sensitive(tool string) bool {
	switch tool {
	case "bash", "sftp_write", "run_command", "sftp_upload", "sftp_download", "job_start", "job_kill":
		return true
	default:
		return false
	}
}

// ParseMCPMode maps a settings value onto an MCPMode. A missing/empty value
// is the product default (external). Unknown values fail closed to local so
// a corrupt file cannot silently skip the native prompt; they still never
// skip path, session, or host-key checks.
func ParseMCPMode(value string) MCPMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(MCPModeLocal):
		return MCPModeLocal
	case string(MCPModeExternal):
		return MCPModeExternal
	case "":
		return MCPModeExternal
	default:
		return MCPModeLocal
	}
}

// NewMCPAuthorizer returns the --mcp consent Authorizer. external yields
// nil (no NativeGate). local yields a Service with PolicyAsk and the given
// Gate so GUI permissionPolicy and allow-session memory cannot leak in.
func NewMCPAuthorizer(mode MCPMode, gate Gate) Authorizer {
	if mode != MCPModeLocal {
		return nil
	}
	if gate == nil {
		gate = &NativeGate{}
	}
	return NewService(ServiceDeps{
		Gate:   gate,
		Policy: func() Policy { return PolicyAsk },
	})
}

// ParsePolicy maps a settings value onto a Policy. Unknown or empty values
// fall back to ask, so a corrupt file never silently auto-allows.
func ParsePolicy(value string) Policy {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case string(PolicyAllow):
		return PolicyAllow
	case string(PolicyDeny):
		return PolicyDeny
	default:
		return PolicyAsk
	}
}

// ParseDecision maps a frontend/IPC string onto a Decision. Unknown values
// are rejected rather than treated as allow.
func ParseDecision(value string) (Decision, bool) {
	switch Decision(value) {
	case DecisionDeny, DecisionAllowOnce, DecisionAllowSession:
		return Decision(value), true
	default:
		return DecisionDeny, false
	}
}

// Authorize is the user-consent step only. Returning nil means "the human
// allowed this call" (or consent is not required); it is not a substitute
// for path guards, host-key checks, or session validation. Non-sensitive
// tools always pass. A cancelled ctx is a denial, never an execution.
func (s *Service) Authorize(ctx context.Context, req Request) error {
	if s == nil || !Sensitive(req.Tool) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return ErrDenied
	}
	switch s.currentPolicy() {
	case PolicyAllow:
		return nil
	case PolicyDeny:
		return ErrDenied
	}
	if req.SessionID != "" && s.remembered(req.SessionID, req.Tool) {
		return nil
	}
	if s.gate == nil {
		return nil
	}
	// Capture the session lifetime before asking: an answer that arrives
	// after ForgetSession must not recreate the grant it just cleared.
	grantGen := s.sessionGeneration(req.SessionID)
	d, err := s.gate.Ask(ctx, req)
	if err != nil {
		// Cancellation penetrates: session close, shutdown, or ctx
		// done surfaces a CANCELLED coded error instead of collapsing
		// to a deny, so the tool caller can tell a stop from a refusal.
		// Backend session/timeout policy owns that termination.
		if apperror.CodeOf(err) == apperror.Cancelled {
			return err
		}
		return ErrDenied
	}
	switch d {
	case DecisionAllowOnce:
		return nil
	case DecisionAllowSession:
		if req.SessionID != "" {
			s.remember(req.SessionID, req.Tool, grantGen)
		}
		return nil
	default:
		return ErrDenied
	}
}

func (s *Service) currentPolicy() Policy {
	if s.policy == nil {
		return PolicyAsk
	}
	return ParsePolicy(string(s.policy()))
}

func allowKey(sessionID, tool string) string {
	return sessionID + "\x00" + tool
}

func (s *Service) remembered(sessionID, tool string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.allowed[allowKey(sessionID, tool)]
}

// sessionGeneration snapshots the session's grant generation. Callers pass it
// back to remember so a stale answer is rejected instead of cached.
func (s *Service) sessionGeneration(sessionID string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessGen[sessionID]
}

// remember stores an allow-session grant unless the session was forgotten (or
// the service disposed) while the user was answering. The generation check
// keeps the grant cache consistent with the session lifetime: a reused id is
// a different connection and must ask again.
func (s *Service) remember(sessionID, tool string, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disposed || s.sessGen[sessionID] != gen {
		return
	}
	s.allowed[allowKey(sessionID, tool)] = true
}

// ForgetSession drops the session's allowlist and cancels any in-flight ask
// for it, so a closed SSH session cannot leave a dangling modal or a grant
// that would apply to a later connection that reused the id.
func (s *Service) ForgetSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	prefix := sessionID + "\x00"
	for k := range s.allowed {
		if strings.HasPrefix(k, prefix) {
			delete(s.allowed, k)
		}
	}
	// Invalidate answers still in flight for the old connection.
	s.sessGen[sessionID]++
	gate := s.gate
	s.mu.Unlock()
	if c, ok := gate.(interface{ CancelSession(string) }); ok {
		c.CancelSession(sessionID)
	}
}

// DisposeAll drops every grant and cancels every pending ask (process
// shutdown). Late allow-session answers are refused afterwards.
func (s *Service) DisposeAll() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.allowed = map[string]bool{}
	s.disposed = true
	gate := s.gate
	s.mu.Unlock()
	if d, ok := gate.(interface{ DisposeAll() }); ok {
		d.DisposeAll()
	}
}

// Truncate bounds a command or path shown in a prompt. Contents never go
// through here; callers pass only the display line.
func Truncate(s string) string {
	const max = 160
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

// DenyGate always denies the current ask. Tests inject it so a denied tool
// can be shown not to run; production uses ChannelGate or NativeGate.
type DenyGate struct{}

func (DenyGate) Ask(context.Context, Request) (Decision, error) {
	return DecisionDeny, nil
}

// AllowGate always allows once. Tests inject it to prove the ask path still
// reaches execution.
type AllowGate struct{}

func (AllowGate) Ask(context.Context, Request) (Decision, error) {
	return DecisionAllowOnce, nil
}
