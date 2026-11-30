package app

import (
	"context"
	"fmt"
	"os"

	"nodeshell/internal/mcpregistration"
	"nodeshell/internal/settings"
)

// appVersion is the version shown on the About page. Keep it in sync with
// wails.json info.productVersion and package.json version (enforced by
// TestAppVersionMatchesManifests); a build can override it with
// -ldflags "-X nodeshell/internal/app.appVersion=...".
var appVersion = "2.2.1"

// SettingsGet returns the current settings.
func (a *App) SettingsGet() (settings.AppSettings, error) {
	s, err := requireService(a, func() *settings.Store { return a.settings })
	if err != nil {
		return settings.AppSettings{}, err
	}
	return s.Get()
}

// SettingsSet merges patch into the settings, persists and returns the result.
func (a *App) SettingsSet(patch settings.Patch) (settings.AppSettings, error) {
	s, err := requireService(a, func() *settings.Store { return a.settings })
	if err != nil {
		return settings.AppSettings{}, err
	}
	return s.Set(patch)
}

// FontsList returns the system font families for the Settings modal.
func (a *App) FontsList() []string {
	families, err := listFonts(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "nodeshell: list fonts: %v\n", err)
		return []string{}
	}
	if families == nil {
		return []string{}
	}
	return families
}

// AppGetVersion returns the application version (adapter app.getVersion).
func (a *App) AppGetVersion() string {
	return appVersion
}

// McpRegistrationStatus returns the registration state of all four MCP client configs.
func (a *App) McpRegistrationStatus() ([]mcpregistration.TargetStatus, error) {
	svc, err := requireService(a, func() *mcpregistration.Service { return a.mcpReg })
	if err != nil {
		return nil, err
	}
	return svc.Status(), nil
}

// McpRegistrationRegister writes the native MCP launcher config into the target's config.
func (a *App) McpRegistrationRegister(target string) ([]mcpregistration.Result, error) {
	svc, err := requireService(a, func() *mcpregistration.Service { return a.mcpReg })
	if err != nil {
		return nil, err
	}
	return svc.Register(target)
}

// McpRegistrationClipboardSnippet returns a JSON mcpServers block for manual configuration.
func (a *App) McpRegistrationClipboardSnippet() (string, error) {
	svc, err := requireService(a, func() *mcpregistration.Service { return a.mcpReg })
	if err != nil {
		return "", err
	}
	return svc.ClipboardSnippet()
}

// McpRegistrationManualConfig returns the native launch spec and paste-ready snippets.
func (a *App) McpRegistrationManualConfig() (mcpregistration.ManualConfig, error) {
	svc, err := requireService(a, func() *mcpregistration.Service { return a.mcpReg })
	if err != nil {
		return mcpregistration.ManualConfig{}, err
	}
	return svc.ManualConfig()
}
