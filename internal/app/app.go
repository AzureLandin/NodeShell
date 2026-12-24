// Package app wires the Wails-bound application facade to NodeShell's domain
// services. It is the only internal package that imports the Wails runtime.
package app

import (
	"context"
	"fmt"
	"os"
	"sync"

	"nodeshell/internal/agent"
	"nodeshell/internal/agentconfig"
	"nodeshell/internal/configdir"
	"nodeshell/internal/credentials"
	"nodeshell/internal/credentials/keyring"
	"nodeshell/internal/fonts"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/mcpregistration"
	"nodeshell/internal/monitor"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/settings"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/tunnel"
)

// Seams for tests to inject fakes without touching the user profile.
var (
	resolveDataDir     = configdir.DataDir
	listFonts          = fonts.List
	newMcpRegistration = mcpregistration.New
	newAgentKeyBackend = func() credentials.Backend { return keyring.NewBackend() }
)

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
	diag         *diagnostics
}

// NewApp constructs an App whose services are initialised from the OS data
// directory during startup.
func NewApp() *App {
	return &App{diag: diagnosticsFromEnv(os.Getenv, os.Stderr)}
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
		diag:      diagnosticsFromEnv(os.Getenv, os.Stderr),
	}
	app.wireServices(nil)
	return app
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
	var err error
	defer a.diagnose(diagOperationGUIStartup, &err)()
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
		a.reportStartupError("resolve data dir", err)
		return
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		a.reportStartupError("create data dir", err)
		return
	}
	a.dataDir = dir
	a.hosts = hosts.New(dir)
	a.settings = settings.New(dir)
	a.known = knownhosts.New(dir)
	if loadErr := a.known.Load(); loadErr != nil {
		err = loadErr
		a.reportStartupError("load known hosts", loadErr)
	}
	a.creds = credentials.New(keyring.NewBackend())
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		err = homeErr
		a.reportStartupError("resolve user home", homeErr)
	}
	a.home = home
	a.readKey = credentials.NewHomeReader(home)
	a.wireServices(ctx)
}

// reportStartupError preserves user-facing startup errors when structured
// diagnostics are disabled. When diagnostics are enabled, the sanitized record
// is the only startup failure output, so raw error text and paths never reach
// stderr.
func (a *App) reportStartupError(context string, err error) {
	if a != nil && a.diag != nil {
		return
	}
	fmt.Fprintf(os.Stderr, "nodeshell: %s: %v\n", context, err)
}

// shutdown is the Wails OnShutdown hook. It closes the Wails sink and
// permissions first, then closes underlying SSH TCP connections (m.DisposeAll)
// before tearing down SFTP clients so pkg/sftp Close() never blocks waiting on
// an open TCP socket.
func (a *App) shutdown(context.Context) {
	defer a.diagnose(diagOperationGUIShutdown, nil)()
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
