// Package app wires the Wails-bound application facade to NodeShell's domain
// services. It is the only internal package that imports the Wails runtime.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"nodeshell/internal/agent"
	"nodeshell/internal/agentconfig"
	"nodeshell/internal/apperror"
	"nodeshell/internal/configdir"
	"nodeshell/internal/credentials"
	"nodeshell/internal/credentials/keyring"
	"nodeshell/internal/fonts"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/mcpcli"
	"nodeshell/internal/mcpregistration"
	"nodeshell/internal/monitor"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/settings"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/tunnel"
)

var (
	// errBackendNotInitialised is returned by bound methods until startup has
	// wired the domain services, so the frontend never sees a fake success.
	errBackendNotInitialised = errors.New("nodeshell: backend not initialised")
	// Seams for tests to inject fakes without touching the user profile.
	resolveDataDir     = configdir.DataDir
	listFonts          = fonts.List
	newMcpRegistration = mcpregistration.New
	newAgentKeyBackend = func() credentials.Backend { return keyring.NewBackend() }
)

type appError struct {
	code    string
	message string
}

func (e *appError) Error() string     { return e.message }
func (e *appError) ErrorCode() string { return e.code }

// App is the narrow Wails-bound facade.
type App struct {
	mu           sync.RWMutex
	dataDir      string
	hosts        *hosts.Store
	settings     *settings.Store
	known        *knownhosts.Store
	creds        *credentials.Store
	readKey      credentials.PrivateKeyReader
	sessions     *sessions.Manager
	sftp         *sftpservice.Service
	transfer     *sftpservice.TransferManager
	monitor      *monitor.Service
	tunnels      *tunnel.Service
	agent        *agent.Service
	agentKeys    credentials.Backend
	agentCfg     *agentconfig.Service
	agentCfgKeys credentials.Backend
	perms        *permission.Service
	permGate     *permission.ChannelGate
	mcpReg       *mcpregistration.Service
	home         string
	ctx          context.Context
	sink         *wailsSink
}

// NewApp constructs an App whose services are initialised from the OS data
// directory during startup.
func NewApp() *App {
	return &App{}
}

// NewAppWithServices constructs an App with pre-wired services (test
// injection); startup leaves an already-wired App untouched.
func NewAppWithServices(dataDir string, h *hosts.Store, s *settings.Store, k *knownhosts.Store, c *credentials.Store, readKey credentials.PrivateKeyReader, home string) *App {
	app := &App{
		dataDir:   dataDir,
		hosts:     h,
		settings:  s,
		known:     k,
		creds:     c,
		readKey:   readKey,
		home:      home,
		mcpReg:    newMcpRegistration(),
		agentKeys: newAgentKeyBackend(),
	}
	app.wireServices(nil)
	return app
}

// requireService reads a wired service pointer under a shared lock and returns
// errBackendNotInitialised when the service has not been wired yet.
func requireService[T any](a *App, get func() *T) (*T, error) {
	a.mu.RLock()
	svc := get()
	a.mu.RUnlock()
	if svc == nil {
		return nil, errBackendNotInitialised
	}
	return svc, nil
}

// wireServices wires all runtime services over the already-populated stores
// and runtime context. Used by both NewAppWithServices and startup.
func (a *App) wireServices(ctx context.Context) {
	a.ctx = ctx
	ws := &wailsSink{ctx: ctx}
	a.sink = ws
	sink := &disposeSink{
		next:     ws,
		sftp:     func() *sftpservice.Service { return a.sftp },
		transfer: func() *sftpservice.TransferManager { return a.transfer },
		monitor:  func() *monitor.Service { return a.monitor },
		tunnels:  func() *tunnel.Service { return a.tunnels },
		agent:    func() *agent.Service { return a.agent },
		perms:    func() *permission.Service { return a.perms },
	}
	a.wireSessions(a.hosts, a.known, a.creds, a.readKey, sink)
	a.sftp = sftpservice.New(sftpservice.Deps{Opener: a.sessions, Sink: sink, Home: a.home})
	a.transfer = sftpservice.NewTransferManager(sftpservice.TransferManagerDeps{SFTP: a.sftp, Sink: sink, Home: a.home})
	a.wireMonitor(sink)
	a.wireTunnels()
	a.wirePermission(sink)
	a.wireAgent(sink)
	if a.settings != nil && a.agentKeys != nil {
		a.agentCfg = agentconfig.New(a.settings, a.agentKeys)
		a.agentCfgKeys = a.agentKeys
	}
}

func (a *App) wireSessions(h *hosts.Store, k *knownhosts.Store, c *credentials.Store, readKey credentials.PrivateKeyReader, sink sessions.EventSink) {
	if h == nil || k == nil {
		return
	}
	a.sessions = sessions.New(sessions.Deps{
		Hosts:    h,
		HostKeys: k,
		Creds:    c,
		ReadKey:  readKey,
		Sink:     sink,
	})
}

func (a *App) wireMonitor(sink sessions.EventSink) {
	if a.sessions == nil {
		return
	}
	a.monitor = monitor.New(monitor.Deps{Execer: a.sessions, Sink: sink})
}

func (a *App) wireTunnels() {
	if a.sessions == nil {
		return
	}
	a.tunnels = tunnel.New(tunnel.Deps{
		Execer: a.sessions,
		Dialer: a.sessions,
		Ready:  a.sessions,
	})
}

func (a *App) wireAgent(sink sessions.EventSink) {
	if a.sessions == nil || a.sftp == nil {
		return
	}
	rt := mcpcli.New(mcpcli.Deps{
		Manager:       a.sessions,
		SFTP:          a.sftp,
		Auth:          a.perms,
		GuestSessions: true,
	})
	a.agent = agent.New(agent.Deps{
		Tools: &agent.BoundCaller{MCP: rt},
		Sink:  sink,
	})
}

func (a *App) wirePermission(sink sessions.EventSink) {
	gate := permission.NewChannelGate(sink)
	a.permGate = gate
	a.perms = permission.NewService(permission.ServiceDeps{
		Gate:   gate,
		Policy: a.permissionPolicy,
	})
}

func (a *App) permissionPolicy() permission.Policy {
	s, err := requireService(a, func() *settings.Store { return a.settings })
	if err != nil {
		return permission.PolicyAsk
	}
	current, err := s.Get()
	if err != nil {
		return permission.PolicyAsk
	}
	return permission.ParsePolicy(current.PermissionPolicy)
}

// disposeSink forwards every event to the next sink and, on session:closed,
// disposes the session's cached SFTP client, transfer tasks, monitor poller,
// local port forwards, agent conversation and permission state.
type disposeSink struct {
	next     sessions.EventSink
	sftp     func() *sftpservice.Service
	transfer func() *sftpservice.TransferManager
	monitor  func() *monitor.Service
	tunnels  func() *tunnel.Service
	agent    func() *agent.Service
	perms    func() *permission.Service
}

func (s *disposeSink) Emit(event string, payload any) {
	if event == sessions.EventSessionClosed {
		if e, ok := payload.(sessions.ClosedEvent); ok {
			s.disposeSession(e.SessionID)
		}
	}
	if s.next != nil {
		s.next.Emit(event, payload)
	}
}

func (s *disposeSink) disposeSession(sessionID string) {
	if s.sftp != nil {
		if svc := s.sftp(); svc != nil {
			svc.Dispose(sessionID)
		}
	}
	if s.transfer != nil {
		if tm := s.transfer(); tm != nil {
			tm.DisposeSession(sessionID)
		}
	}
	if s.monitor != nil {
		if m := s.monitor(); m != nil {
			m.Dispose(sessionID)
		}
	}
	if s.tunnels != nil {
		if tun := s.tunnels(); tun != nil {
			tun.Dispose(sessionID)
		}
	}
	if s.agent != nil {
		if ag := s.agent(); ag != nil {
			ag.Dispose(sessionID)
		}
	}
	if s.perms != nil {
		if p := s.perms(); p != nil {
			p.ForgetSession(sessionID)
		}
	}
}

// Start runs startup wiring for a Wails-created App.
func Start(a *App, ctx context.Context) {
	a.startup(ctx)
}

// Stop runs shutdown cleanup for a Wails-created App.
func Stop(a *App, ctx context.Context) {
	a.shutdown(ctx)
}

func (a *App) startup(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mcpReg == nil {
		a.mcpReg = newMcpRegistration()
	}
	if a.agentKeys == nil {
		a.agentKeys = newAgentKeyBackend()
	}
	if a.hosts != nil && a.settings != nil {
		return
	}
	dir, err := resolveDataDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "nodeshell: resolve data dir: %v\n", err)
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintf(os.Stderr, "nodeshell: create data dir: %v\n", err)
		return
	}
	a.dataDir = dir
	a.hosts = hosts.New(dir)
	a.settings = settings.New(dir)
	a.known = knownhosts.New(dir)
	if err := a.known.Load(); err != nil {
		fmt.Fprintf(os.Stderr, "nodeshell: load known hosts: %v\n", err)
	}
	a.creds = credentials.New(keyring.NewBackend())
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "nodeshell: resolve user home: %v\n", err)
	}
	a.home = home
	a.readKey = credentials.NewHomeReader(home)
	a.wireServices(ctx)
}

// shutdown is the Wails OnShutdown hook. It closes the Wails sink and
// permissions first, then closes underlying SSH TCP connections (m.DisposeAll)
// before tearing down SFTP clients so pkg/sftp Close() never blocks waiting on
// an open TCP socket.
func (a *App) shutdown(context.Context) {
	a.mu.RLock()
	ws := a.sink
	perms := a.perms
	m := a.sessions
	svc := a.sftp
	tm := a.transfer
	mon := a.monitor
	tun := a.tunnels
	ag := a.agent
	a.mu.RUnlock()
	if ws != nil {
		ws.Close()
	}
	if perms != nil {
		perms.DisposeAll()
	}
	// Agent runs call into sessions/sftp/mcpcli; cancel and join them before
	// tearing down SSH so a live tool call never sees a half-closed client.
	if ag != nil {
		ag.DisposeAll()
	}
	if m != nil {
		m.DisposeAll()
	}
	if tm != nil {
		tm.Dispose()
	}
	if mon != nil {
		mon.DisposeAll()
	}
	if tun != nil {
		tun.DisposeAll()
	}
	if svc != nil {
		svc.DisposeAll()
	}
}

// Ensure apperror is referenced for appError.ErrorCode.
var _ apperror.Coded = (*appError)(nil)
