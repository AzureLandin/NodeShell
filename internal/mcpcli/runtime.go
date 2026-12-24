// Package mcpcli owns the MCP runtime: the ten business tools over a host
// store, an SSH session manager and an SFTP service, plus the session policy
// (max sessions, idle reaping, busy protection). The stdio JSON-RPC transport
// (T1.7.4) wires this package; it never depends on Wails or the GUI session
// manager — the production wiring passes an independent sessions.Manager
// (with a nop sink) and an independent sftpservice.
package mcpcli

import (
	"context"
	"sync"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/sshclient"
)

// Policy constants mirror the settings defaults and the Electron runtime.
const (
	// DefaultMaxSessions is the fallback when the wired policy is <= 0
	// (settings default: 8).
	DefaultMaxSessions = 8
	// DefaultIdleTimeout is the fallback idle reap timeout (settings default:
	// 10 minutes).
	DefaultIdleTimeout = 10 * time.Minute
	// DefaultReapInterval matches IDLE_CHECK_INTERVAL_MS in mcp-runtime.ts.
	DefaultReapInterval = 15 * time.Second
	// MaxFileBytes is the hard MCP text-file cap (MAX_MCP_FILE_BYTES).
	MaxFileBytes = 512 * 1024
	// MinCommandTimeoutMs / MaxCommandTimeoutMs are the run_command timeout
	// bounds of the tool schema; a timeout outside the range clamps, zero or
	// negative falls back to the 60s default.
	MinCommandTimeoutMs = 1
	MaxCommandTimeoutMs = 300000
	// DefaultCommandTimeoutMs matches the TS default.
	DefaultCommandTimeoutMs = 60000
	// MinCommandMaxOutputBytes / MaxCommandMaxOutputBytes / DefaultCommandMaxOutputBytes
	// bound combined stdout/stderr capture for run_command.
	MinCommandMaxOutputBytes     = 1
	MaxCommandMaxOutputBytes     = 104857600
	DefaultCommandMaxOutputBytes = sshclient.DefaultDetailedMaxExecBytes
	// DefaultReadRangeBytes is the default page length when sftp_read uses offset/length.
	DefaultReadRangeBytes = 65536
)

// HostStore is the narrow host-config dependency (hosts.Store satisfies it).
type HostStore interface {
	List() ([]hosts.HostConfig, error)
	GetByID(id string) (hosts.HostConfig, bool, error)
}

// SessionManager is the narrow SSH dependency of the runtime
// (*sessions.Manager satisfies it). Tests inject a fake; production must use
// an independent manager, never the GUI's.
type SessionManager interface {
	Connect(ctx context.Context, hostID string, opts sessions.ConnectOptions) (sessions.ConnectResult, error)
	Disconnect(sessionID string) error
	Exec(sessionID string, ctx context.Context, command string, timeout time.Duration) (string, error)
	NewSFTPClient(sessionID string) (sshclient.SFTPClient, error)
}

// HeadlessSessionManager is an optional extension of SessionManager for
// managers that support connecting without an interactive PTY/shell
// (*sessions.Manager satisfies it).
type HeadlessSessionManager interface {
	ConnectHeadless(ctx context.Context, hostID string, opts sessions.ConnectOptions) (sessions.ConnectResult, error)
}

// DetailedExecManager is an optional extension of SessionManager for managers
// that capture stdout, stderr, exit code, and truncation state together
// (*sessions.Manager satisfies it).
type DetailedExecManager interface {
	ExecDetailed(sessionID string, ctx context.Context, command string, opts sshclient.ExecOptions) (sshclient.ExecResult, error)
}

// RangeSFTP is an optional extension of SFTP for paged text reads
// (*sftpservice.Service satisfies it).
type RangeSFTP interface {
	ReadTextRange(sessionID, remotePath string, offset, length int64) (sftpservice.ReadRangeResult, error)
}

// WriteOptionsSFTP is an optional extension of SFTP for append and mode options
// (*sftpservice.Service satisfies it).
type WriteOptionsSFTP interface {
	WriteTextWithOptions(sessionID, remotePath, content string, maxBytes int64, opts sftpservice.WriteTextOptions) (string, error)
}

// TreeSFTP is an optional extension of SFTP for remotePath uploads and recursive
// directory transfers (*sftpservice.Service satisfies it).
type TreeSFTP interface {
	UploadPathTree(ctx context.Context, sessionID, localPath, remoteTarget string) (sftpservice.TreeTransferResult, error)
	DownloadPathTree(ctx context.Context, sessionID, remotePath, localPath string) (sftpservice.TreeTransferResult, error)
}

// SFTP is the narrow file-operation dependency (*sftpservice.Service
// satisfies it).
type SFTP interface {
	Chdir(sessionID, remotePath string) (string, error)
	Cwd(sessionID string) (string, error)
	List(sessionID, remotePath string) ([]sftpservice.Entry, error)
	ReadText(sessionID, remotePath string, maxBytes int64) (string, string, error)
	WriteText(sessionID, remotePath, content string, maxBytes int64) (string, error)
	UploadAs(sessionID, localPath, remoteName string) error
	Download(sessionID, remotePath, localPath string) error
	Dispose(sessionID string)
	// Interrupt closes the cached client so an in-flight pkg/sftp call
	// unblocks, but keeps the session handle and cwd. Guest (in-app Agent)
	// cancel uses this so the GUI SFTP panel is not snapped back to home.
	Interrupt(sessionID string)
}

// Error carries the stable MCP error code for the server to format; messages
// never embed passwords, local paths or remote paths.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

// CommandExitError carries the output of a command that exited unsuccessfully.
type CommandExitError struct {
	ExitCode int
	Output   string
}

func (e *CommandExitError) Error() string { return e.Output }

func (e *CommandExitError) ErrorCode() string { return apperror.Unknown }

// Deps wires a Runtime. Manager/SFTP may be nil at construction and attached
// later via SetManager/SetSFTP (the production wiring creates the manager
// with the runtime's Sink, breaking the construction cycle).
type Deps struct {
	Hosts       HostStore
	Manager     SessionManager
	SFTP        SFTP
	MaxSessions int
	IdleTimeout time.Duration
	// Clock is the "now" seam for metadata timestamps and the reaper; nil
	// uses time.Now.
	Clock func() time.Time
	// NextSink receives forwarded session events after the runtime has
	// handled them (production passes nil/nop).
	NextSink sessions.EventSink
	// Auth is the user-consent gate for sensitive tools. Nil skips only that
	// prompt (MCP external mode and most tests). Path guards, host keys,
	// session limits and argument validation still run.
	Auth permission.Authorizer
	// GuestSessions lets Call operate on session ids the runtime did not
	// ConnectHost. The in-app Agent uses this so GUI tabs are valid targets.
	// Production --mcp wiring leaves it false. A guest runtime must not start
	// the idle reaper: there is no metadata to protect GUI sessions with.
	GuestSessions bool
	// OutputBudgetBytes optionally overrides the process-wide capture pool (for tests/embedding).
	OutputBudgetBytes int
}

// sessionMeta is one session's MCP-side state. Passwords never live here.
type sessionMeta struct {
	sessionID string
	hostID    string
	title     string
	lastUsed  time.Time
	// busyCount is the number of in-flight tool operations; the idle reaper
	// never closes a busy session (close-under-op protection).
	busyCount int
	// reaping is set under mu when the reaper selects the session; begin()
	// refuses a reaping session, so an operation can never start on a
	// session whose teardown has been decided (begin/reap linearisation).
	reaping bool
}

// Runtime owns the MCP business logic. All session metadata is protected by
// mu; network/Dispose calls never run under it (the manager's session:closed
// event is emitted synchronously and would deadlock a held lock).
type Runtime struct {
	outputBudget *byteBudget
	hosts        HostStore
	manager      SessionManager
	sftp         SFTP
	clock        func() time.Time
	sink         *runtimeSink
	maxSess      int
	idleTmo      time.Duration
	auth         permission.Authorizer
	guest        bool

	mu      sync.Mutex
	meta    map[string]*sessionMeta
	order   []string // insertion order for list_sessions (TS Map semantics)
	pending int      // in-flight connect reservations
	// closed is set by DisposeAll under mu; reserve() and the connect insert
	// refuse afterwards, so a session can never resurrect after shutdown.
	closed bool
	// tombstones records session ids whose session:closed arrived before the
	// metadata insert, so ConnectHost never registers a phantom session.
	tombstones map[string]bool
	// localClosing records session ids whose teardown was initiated locally
	// (disconnect/reap/DisposeAll/discardLateConnect). The manager's
	// synchronous session:closed for such a session must not be tombstoned;
	// the entry is removed when the event arrives or, if the manager never
	// emits one, right after the Disconnect call.
	localClosing map[string]bool

	reapMu sync.Mutex
	reap   *reaperGen
	// beforeReaperPublish, if non-nil, runs immediately before a reap-loop
	// generation is published. Test seam only — production never sets it.
	beforeReaperPublish func()
}

// reaperGen is one reap-loop generation. stop is closed by the single owner
// to stop the loop; the loop closes done on exit; wg joins it. Ownership is
// detached atomically under reapMu, so concurrent StopReaper callers can
// never double-close a channel.
type reaperGen struct {
	stop chan struct{}
	done chan struct{}
	wg   sync.WaitGroup
}

// New builds a Runtime. Zero/negative policy values fall back to the product
// defaults; the settings wiring normally passes already-normalized values.
func New(d Deps) *Runtime {
	maxSess, idle := clampPolicy(d.MaxSessions, d.IdleTimeout)
	clock := d.Clock
	if clock == nil {
		clock = time.Now
	}
	r := &Runtime{
		hosts:   d.Hosts,
		manager: d.Manager,
		sftp:    d.SFTP,
		clock:   clock,
		maxSess: maxSess,
		idleTmo: idle,
		auth:    d.Auth,
		guest:   d.GuestSessions,
		meta:    map[string]*sessionMeta{},
	}
	r.outputBudget = processOutputBudget
	if d.OutputBudgetBytes > 0 {
		r.outputBudget = newByteBudget(d.OutputBudgetBytes)
	}
	r.tombstones = map[string]bool{}
	r.localClosing = map[string]bool{}
	r.sink = &runtimeSink{r: r, next: d.NextSink}
	return r
}

// clampPolicy falls back to the defaults for non-positive values. The
// settings store has already normalized wired values, so this only guards
// against a missing wiring.
func clampPolicy(maxSessions int, idleTimeout time.Duration) (int, time.Duration) {
	if maxSessions <= 0 {
		maxSessions = DefaultMaxSessions
	}
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	return maxSessions, idleTimeout
}

// Sink returns the EventSink to wire into the production sessions.Manager;
// the runtime handles session:closed (metadata + SFTP cleanup) and forwards
// everything to NextSink.
func (r *Runtime) Sink() sessions.EventSink { return r.sink }

// SetManager attaches the session manager after construction (production
// wiring: manager built with Sink(), then attached here).
func (r *Runtime) SetManager(m SessionManager) {
	r.manager = m
}

// SetSFTP attaches the SFTP service after construction.
func (r *Runtime) SetSFTP(s SFTP) {
	r.sftp = s
}

func (r *Runtime) sessionTitle(sessionID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if m := r.meta[sessionID]; m != nil {
		return m.title
	}
	return ""
}

// CallOpts customizes one Call. The zero value matches stdio MCP: SourceMCP
// and the title recorded at ConnectHost (empty for guest sessions).
type CallOpts struct {
	// Source labels the permission prompt. Empty uses SourceMCP.
	Source string
	// Title is shown in the permission prompt. Empty uses the runtime
	// metadata title.
	Title string
	// NoChdir skips the sftp_list chdir side effect so the in-app Agent does
	// not move the GUI SFTP panel's working directory.
	NoChdir bool
}

// authorize is the user-consent step before a sensitive tool runs. Nil Auth
// skips only this prompt (MCP external mode / tests) and must not be read as
// skipping path, session, host-key, or argument checks. The request never
// carries file contents or passwords. Holding begin(sessionID) while blocked
// in Authorize ensures the idle reaper cannot close the session mid-prompt.
func (r *Runtime) authorize(ctx context.Context, opts CallOpts, tool, sessionID, summary, detail string) error {
	if r.auth == nil {
		return nil
	}
	done, err := r.begin(sessionID)
	if err != nil {
		return err
	}
	defer done()
	source := opts.Source
	if source == "" {
		source = permission.SourceMCP
	}
	title := opts.Title
	if title == "" {
		title = r.sessionTitle(sessionID)
	}
	return r.auth.Authorize(ctx, permission.Request{
		Source:    source,
		Tool:      tool,
		SessionID: sessionID,
		Title:     title,
		Summary:   permission.Truncate(summary),
		Detail:    detail,
	})
}

// runtimeSink forwards session events to the runtime's closed handler, then
// to the next sink.
type runtimeSink struct {
	r    *Runtime
	next sessions.EventSink
}

func (s *runtimeSink) Emit(event string, payload any) {
	if event == sessions.EventSessionClosed {
		if e, ok := payload.(sessions.ClosedEvent); ok {
			s.r.onClosed(e.SessionID)
		}
	}
	if s.next != nil {
		s.next.Emit(event, payload)
	}
}

// onClosed is the session:closed handler: a remote fault drops the metadata
// and disposes the session's SFTP handle. A close that beat the metadata
// insert is tombstoned so ConnectHost can never register a phantom session —
// unless the close was initiated locally, in which case the session is in
// localClosing and nothing is recorded (ids are never reused, so tombstones
// would grow without bound). Never called with mu held.
func (r *Runtime) onClosed(sessionID string) {
	r.mu.Lock()
	_, ok := r.meta[sessionID]
	closing := r.localClosing[sessionID]
	if closing {
		delete(r.localClosing, sessionID)
	}
	if ok {
		r.dropLocked(sessionID)
	} else if !closing {
		r.tombstones[sessionID] = true
	}
	r.mu.Unlock()
	if ok {
		r.sftpDispose(sessionID)
	}
	if f, ok := r.auth.(interface{ ForgetSession(string) }); ok {
		f.ForgetSession(sessionID)
	}
}

// ListHosts returns the saved hosts as the list_hosts DTO (no secrets).
func (r *Runtime) ListHosts() ([]HostDTO, error) {
	if r.hosts == nil {
		return nil, &Error{Code: apperror.Unknown, Message: "Host store is not initialised"}
	}
	list, err := r.hosts.List()
	if err != nil {
		return nil, err
	}
	out := make([]HostDTO, 0, len(list))
	for _, h := range list {
		out = append(out, HostDTO{
			ID:               h.Id,
			Name:             h.Name,
			Host:             h.Host,
			Port:             h.Port,
			Username:         h.Username,
			AuthMethod:       h.AuthMethod,
			CredentialsSaved: h.CredentialsSaved,
		})
	}
	return out, nil
}
