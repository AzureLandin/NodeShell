package app

import (
	"context"

	"nodeshell/internal/agent"
	"nodeshell/internal/agentconfig"
	"nodeshell/internal/credentials"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/mcpcli"
	"nodeshell/internal/monitor"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/settings"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/tunnel"
)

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
	transferSink := sftpservice.EventSink(sink)
	if a.diag != nil {
		transferSink = newTransferDiagnosticSink(sink, a.diag)
	}
	a.transfer = sftpservice.NewTransferManager(sftpservice.TransferManagerDeps{SFTP: a.sftp, Sink: transferSink, Home: a.home})
	a.wireMonitor(sink)
	a.wireTunnels()
	a.wirePermission(sink)
	a.wireAgent(sink)
	if a.settings != nil && a.agentKeys != nil {
		a.agentCfg = agentconfig.New(a.settings, a.agentKeys)
		a.agentCfgKeys = a.agentKeys
	}
}

// wireSessions wires the session manager over the already-populated stores.
func (a *App) wireSessions(h *hosts.Store, k *knownhosts.Store, c *credentials.Store, readKey credentials.PrivateKeyReader, sink sessions.EventSink) {
	if h == nil || k == nil {
		return
	}
	var outputObserver sessions.OutputObserver
	if a.diag != nil {
		outputObserver = newTerminalOutputObserver(a.diag)
	}
	a.sessions = sessions.New(sessions.Deps{
		Hosts:          h,
		HostKeys:       k,
		Creds:          c,
		ReadKey:        readKey,
		Sink:           sink,
		OutputObserver: outputObserver,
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
