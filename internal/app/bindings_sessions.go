package app

import (
	"context"

	"nodeshell/internal/monitor"
	"nodeshell/internal/sessions"
	"nodeshell/internal/tunnel"
)

// SessionsConnect establishes an interactive SSH session for the host.
func (a *App) SessionsConnect(hostID string, opts sessions.ConnectOptions) (res sessions.ConnectResult, err error) {
	defer a.diagnose(diagOperationSessionsConnect, &err)()
	m, err := requireService(a, func() *sessions.Manager { return a.sessions })
	if err != nil {
		return sessions.ConnectResult{}, err
	}
	return m.Connect(context.Background(), hostID, opts)
}

// SessionsWrite sends terminal input to the session's stdin.
func (a *App) SessionsWrite(sessionID string, data string) error {
	m, err := requireService(a, func() *sessions.Manager { return a.sessions })
	if err != nil {
		return err
	}
	return m.Write(sessionID, data)
}

// SessionsResize forwards an SSH window-change request for the session.
func (a *App) SessionsResize(sessionID string, cols, rows int) error {
	m, err := requireService(a, func() *sessions.Manager { return a.sessions })
	if err != nil {
		return err
	}
	return m.Resize(sessionID, cols, rows)
}

// SessionsDisconnect ends the session; unknown ids are a no-op success.
func (a *App) SessionsDisconnect(sessionID string) (err error) {
	defer a.diagnose(diagOperationSessionsDisconnect, &err)()
	m, err := requireService(a, func() *sessions.Manager { return a.sessions })
	if err != nil {
		return err
	}
	return m.Disconnect(sessionID)
}

// SessionsCancelConnect aborts every in-flight connect; established sessions
// are unaffected.
func (a *App) SessionsCancelConnect() error {
	m, err := requireService(a, func() *sessions.Manager { return a.sessions })
	if err != nil {
		return err
	}
	m.CancelConnect()
	return nil
}

// MonitorSetActive starts polling the session for the remote Linux monitor,
// or clears the monitor when sessionID is empty.
func (a *App) MonitorSetActive(sessionID, title string) error {
	m, err := requireService(a, func() *monitor.Service { return a.monitor })
	if err != nil {
		return err
	}
	m.SetActive(sessionID, title)
	return nil
}

// TunnelsDiscover lists TCP ports currently listening on the remote session.
func (a *App) TunnelsDiscover(sessionID string) ([]tunnel.Listener, error) {
	svc, err := requireService(a, func() *tunnel.Service { return a.tunnels })
	if err != nil {
		return nil, err
	}
	return svc.Discover(context.Background(), sessionID)
}

// TunnelsStart opens a local 127.0.0.1 listener that forwards to the remote
// address and port over the SSH session.
func (a *App) TunnelsStart(sessionID, remoteAddr string, remotePort int) (tunnel.Tunnel, error) {
	svc, err := requireService(a, func() *tunnel.Service { return a.tunnels })
	if err != nil {
		return tunnel.Tunnel{}, err
	}
	return svc.Start(sessionID, remoteAddr, remotePort)
}

// TunnelsStop closes one local forward. Unknown ids are a no-op success.
func (a *App) TunnelsStop(sessionID, tunnelID string) error {
	svc, err := requireService(a, func() *tunnel.Service { return a.tunnels })
	if err != nil {
		return err
	}
	return svc.Stop(sessionID, tunnelID)
}

// TunnelsList returns the live local forwards for the session.
func (a *App) TunnelsList(sessionID string) ([]tunnel.Tunnel, error) {
	svc, err := requireService(a, func() *tunnel.Service { return a.tunnels })
	if err != nil {
		return nil, err
	}
	return svc.List(sessionID), nil
}
