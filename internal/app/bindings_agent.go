package app

import (
	"nodeshell/internal/agent"
	"nodeshell/internal/agentconfig"
	"nodeshell/internal/apperror"
	"nodeshell/internal/permission"
)

// Type aliases preserve the Wails-bound DTO names on package app.
type (
	AgentProviderStatus = agentconfig.ProviderStatus
	AgentConfigStatus   = agentconfig.Status
	AgentProviderInput  = agentconfig.ProviderInput
)

const (
	agentKeyAccount = agentconfig.KeyAccount
	agentKeyMaxLen  = agentconfig.KeyMaxLen
)

func agentKeyAccountFor(providerID string) string {
	return agentconfig.KeyAccountFor(providerID)
}

func (a *App) agentConfig() (*agentconfig.Service, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settings == nil || a.agentKeys == nil {
		return nil, errBackendNotInitialised
	}
	if a.agentCfg == nil || a.agentCfgKeys != a.agentKeys {
		a.agentCfg = agentconfig.New(a.settings, a.agentKeys)
		a.agentCfgKeys = a.agentKeys
	}
	return a.agentCfg, nil
}

func (a *App) agentConfigFor(providerID, model string) (agent.Config, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return agent.Config{}, err
	}
	return cfg.ConfigFor(providerID, model)
}

// AgentStatus reports the named providers and whether each has an API key stored.
func (a *App) AgentStatus() (AgentConfigStatus, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return AgentConfigStatus{}, err
	}
	return cfg.Status()
}

// AgentUpsertProvider creates or updates one named provider (never the key).
func (a *App) AgentUpsertProvider(input AgentProviderInput) (AgentConfigStatus, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return AgentConfigStatus{}, err
	}
	return cfg.UpsertProvider(input)
}

// AgentDeleteProvider removes a provider and its keyring entry.
func (a *App) AgentDeleteProvider(id string) (AgentConfigStatus, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return AgentConfigStatus{}, err
	}
	return cfg.DeleteProvider(id)
}

// AgentSetProviderKey stores or clears one provider's API key.
func (a *App) AgentSetProviderKey(id, apiKey string) (AgentConfigStatus, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return AgentConfigStatus{}, err
	}
	return cfg.SetProviderKey(id, apiKey)
}

// AgentSetDefaultModel records the conversation picker's last choice.
func (a *App) AgentSetDefaultModel(providerID, model string) (AgentConfigStatus, error) {
	cfg, err := a.agentConfig()
	if err != nil {
		return AgentConfigStatus{}, err
	}
	return cfg.SetDefaultModel(providerID, model)
}

func (a *App) agentService() (*agent.Service, error) {
	return requireService(a, func() *agent.Service { return a.agent })
}

// AgentPrompt accepts one message for the session's conversation.
func (a *App) AgentPrompt(sessionID, title, text, providerID, model string) error {
	svc, err := a.agentService()
	if err != nil {
		return err
	}
	cfg, err := a.agentConfigFor(providerID, model)
	if err != nil {
		return err
	}
	return svc.Prompt(sessionID, title, text, cfg)
}

// AgentAbort stops the session's in-flight run.
func (a *App) AgentAbort(sessionID string) error {
	svc, err := a.agentService()
	if err != nil {
		return err
	}
	svc.Abort(sessionID)
	return nil
}

// AgentClear stops the in-flight run and drops the session's conversation.
func (a *App) AgentClear(sessionID string) error {
	svc, err := a.agentService()
	if err != nil {
		return err
	}
	svc.Clear(sessionID)
	return nil
}

// PermissionDecide answers an in-app permission:ask.
func (a *App) PermissionDecide(id, decision string) error {
	gate, err := requireService(a, func() *permission.ChannelGate { return a.permGate })
	if err != nil {
		return err
	}
	d, ok := permission.ParseDecision(decision)
	if !ok {
		return &permission.Error{Code: apperror.Unknown, Message: "Unknown permission decision"}
	}
	gate.Decide(id, d)
	return nil
}
