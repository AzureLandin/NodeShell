// Package agentconfig manages named AI agent providers, default-model
// selection, legacy single-provider migration, and OS-keyring API key storage.
// It is headless (zero Wails imports) so both the GUI facade and tests can
// drive it directly.
package agentconfig

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"

	"nodeshell/internal/agent"
	"nodeshell/internal/apperror"
	"nodeshell/internal/credentials"
	"nodeshell/internal/settings"
)

const (
	// KeyAccount is the legacy unprefixed keyring account used before
	// multi-provider support.
	KeyAccount = "agent-api-key"
	// KeyAccountPrefix is the keyring account prefix for named providers.
	KeyAccountPrefix = "agent-api-key:"
	// KeyMaxLen is the maximum accepted API key length in bytes.
	KeyMaxLen = 4096

	// keyInlineMaxLen is the Windows Credential Manager per-entry blob limit
	// (2560 bytes). Keys up to this length are stored raw for backward
	// compatibility; larger keys up to KeyMaxLen are chunked.
	keyInlineMaxLen = 2560
	keyChunkSize    = 2000
	keyMaxChunks    = 8
	keyManifestType = "nodeshell-agent-key-v1"
)

// KeyAccountFor returns the keyring account name for providerID.
func KeyAccountFor(providerID string) string {
	return KeyAccountPrefix + providerID
}

// ProviderStatus is one named provider as returned to the renderer. The API
// key is never included, only whether one is stored.
type ProviderStatus struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	BaseURL string   `json:"baseUrl"`
	Models  []string `json:"models"`
	HasKey  bool     `json:"hasKey"`
}

// Status is the AgentStatus payload. The API key is never returned, only
// whether each provider has one stored.
type Status struct {
	Configured        bool             `json:"configured"`
	Providers         []ProviderStatus `json:"providers"`
	DefaultProviderID string           `json:"defaultProviderId"`
	DefaultModel      string           `json:"defaultModel"`
}

// ProviderInput is the upsert payload. An empty ID creates a provider.
type ProviderInput struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	BaseURL string   `json:"baseUrl"`
	Models  []string `json:"models"`
}

// Error is the coded, secret-free error surfaced by agentconfig operations.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string     { return e.Message }
func (e *Error) ErrorCode() string { return e.Code }

func errUnknown(msg string) error {
	return &Error{Code: apperror.Unknown, Message: msg}
}

type keyManifest struct {
	Type       string `json:"type"`
	Generation string `json:"generation"`
	Chunks     int    `json:"chunks"`
}

func parseKeyManifest(raw string) (*keyManifest, bool) {
	if !strings.HasPrefix(raw, "{") {
		return nil, false
	}
	var m keyManifest
	if err := json.Unmarshal([]byte(raw), &m); err != nil ||
		m.Type != keyManifestType ||
		m.Generation == "" ||
		m.Chunks <= 0 ||
		m.Chunks > keyMaxChunks {
		return nil, false
	}
	return &m, true
}

func keyChunkAccount(account, generation string, index int) string {
	return account + "#" + generation + "#" + strconv.Itoa(index)
}

// Service owns agent provider CRUD, key storage, and endpoint resolution.
type Service struct {
	mu       sync.Mutex
	settings *settings.Store
	keys     credentials.Backend
	migrated bool
}

// New constructs a Service backed by s and keys.
func New(s *settings.Store, keys credentials.Backend) *Service {
	return &Service{
		settings: s,
		keys:     keys,
	}
}

// Backend returns the underlying keyring backend.
func (s *Service) Backend() credentials.Backend {
	return s.keys
}

// Status reports the named providers and whether each has an API key stored.
func (s *Service) Status() (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return Status{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return Status{}, err
	}
	return s.statusFromLocked(current)
}

// UpsertProvider creates or updates one named provider (never the key).
func (s *Service) UpsertProvider(input ProviderInput) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return Status{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return Status{}, err
	}
	id := strings.TrimSpace(input.ID)
	creating := id == ""
	if creating {
		if len(current.AgentProviders) >= settings.AgentProviderMax {
			return Status{}, errUnknown("Too many agent providers")
		}
		id = uuid.NewString()
	}
	next, ok := settings.NormalizeProvider(settings.AgentProvider{
		ID:      id,
		Name:    input.Name,
		BaseURL: input.BaseURL,
		Models:  input.Models,
	})
	if !ok {
		return Status{}, errUnknown("Invalid agent provider")
	}
	providers := append([]settings.AgentProvider(nil), current.AgentProviders...)
	replaced := false
	for i, p := range providers {
		if p.ID == next.ID {
			providers[i] = next
			replaced = true
			break
		}
	}
	if !replaced {
		if len(providers) >= settings.AgentProviderMax {
			return Status{}, errUnknown("Too many agent providers")
		}
		providers = append(providers, next)
	}
	defaultID, defaultModel := current.AgentDefaultProviderID, current.AgentDefaultModel
	if creating && defaultID == "" && len(next.Models) > 0 {
		defaultID, defaultModel = next.ID, next.Models[0]
	}
	updated, err := s.settings.Set(settings.Patch{
		AgentProviders:         &providers,
		AgentDefaultProviderID: &defaultID,
		AgentDefaultModel:      &defaultModel,
	})
	if err != nil {
		return Status{}, err
	}
	return s.statusFromLocked(updated)
}

// DeleteProvider removes a provider and its keyring entry. The keyring entry
// is deleted first; if updating settings fails, the previous key is restored
// best-effort so secrets are neither orphaned nor lost.
func (s *Service) DeleteProvider(id string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return Status{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return Status{}, err
	}
	id = strings.TrimSpace(id)
	providers := make([]settings.AgentProvider, 0, len(current.AgentProviders))
	found := false
	for _, p := range current.AgentProviders {
		if p.ID == id {
			found = true
			continue
		}
		providers = append(providers, p)
	}
	if !found {
		return Status{}, errUnknown("Unknown agent provider")
	}

	prevKey, readErr := s.readKeyLocked(id)
	if readErr != nil {
		prevKey = ""
	}
	if err := s.deleteKeyLocked(id); err != nil {
		return Status{}, err
	}
	updated, err := s.settings.Set(settings.Patch{AgentProviders: &providers})
	if err != nil {
		if prevKey != "" {
			_ = s.writeKeyLocked(id, prevKey)
		}
		return Status{}, err
	}
	return s.statusFromLocked(updated)
}

// SetProviderKey stores or clears one provider's API key. An empty key clears
// the stored entry.
func (s *Service) SetProviderKey(id, apiKey string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return Status{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return Status{}, err
	}
	id = strings.TrimSpace(id)
	if _, ok := findProvider(current.AgentProviders, id); !ok {
		return Status{}, errUnknown("Unknown agent provider")
	}
	key := strings.TrimSpace(apiKey)
	if len(key) > KeyMaxLen {
		return Status{}, errUnknown("The agent API key is too long")
	}
	if key == "" {
		if err := s.deleteKeyLocked(id); err != nil {
			return Status{}, err
		}
	} else if err := s.writeKeyLocked(id, key); err != nil {
		return Status{}, err
	}
	return s.statusFromLocked(current)
}

// SetDefaultModel records the conversation picker's last choice so a new SSH
// tab starts on the same model.
func (s *Service) SetDefaultModel(providerID, model string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return Status{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return Status{}, err
	}
	providerID = strings.TrimSpace(providerID)
	model = strings.TrimSpace(model)
	p, ok := findProvider(current.AgentProviders, providerID)
	if !ok || !providerHasModel(p, model) {
		return Status{}, errUnknown("Unknown agent model")
	}
	updated, err := s.settings.Set(settings.Patch{
		AgentDefaultProviderID: &providerID,
		AgentDefaultModel:      &model,
	})
	if err != nil {
		return Status{}, err
	}
	return s.statusFromLocked(updated)
}

// ConfigFor resolves one named provider + model into the endpoint config the
// agent loop needs. Unknown ids and missing keys fail before a run starts.
func (s *Service) ConfigFor(providerID, model string) (agent.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureMigratedLocked(); err != nil {
		return agent.Config{}, err
	}
	current, err := s.settings.Get()
	if err != nil {
		return agent.Config{}, err
	}
	trimmedModel := strings.TrimSpace(model)
	p, ok := findProvider(current.AgentProviders, strings.TrimSpace(providerID))
	if !ok || !providerHasModel(p, trimmedModel) {
		return agent.Config{}, errUnknown("Unknown agent model")
	}
	key, err := s.readKeyLocked(p.ID)
	if err != nil {
		return agent.Config{}, err
	}
	if key == "" {
		return agent.Config{}, agent.ErrNotConfigured
	}
	return agent.Config{
		BaseURL:            p.BaseURL,
		Model:              trimmedModel,
		APIKey:             key,
		ContextWindow:      current.AgentContextWindow,
		ThinkingStrength:   current.AgentThinkingStrength,
		ContextCompression: current.AgentContextCompression,
	}, nil
}

func (s *Service) ensureMigratedLocked() error {
	if s.migrated {
		return nil
	}
	// Read settings first: an already-configured provider list decides whether
	// the unprefixed legacy key has a reachable destination at all.
	current, err := s.settings.Get()
	if err != nil {
		return err
	}
	_, legacyPresent := findProvider(current.AgentProviders, settings.LegacyProviderID)
	legacyReachable := !current.AgentProvidersPresent || legacyPresent
	var legacyKey string
	if legacyReachable {
		legacyKey, err = s.migrateLegacyKeyLocked()
		if err != nil {
			return err
		}
	} else {
		// A configured list without the legacy provider would leave any copied
		// key stranded in an account no provider reads. Drop the stale secret
		// instead of writing dest.
		if err := s.deleteLegacyKeyLocked(); err != nil {
			return err
		}
	}
	if err := s.migrateLegacyProvidersLocked(current, legacyKey); err != nil {
		return err
	}
	s.migrated = true
	return nil
}

func (s *Service) migrateLegacyKeyLocked() (string, error) {
	legacyKey, err := s.keys.Get(credentials.ServiceName, KeyAccount)
	if err != nil && !errors.Is(err, credentials.ErrNotFound) {
		return "", errUnknown("Failed to read the agent API key")
	}
	if err != nil || legacyKey == "" {
		return "", nil
	}
	dest := KeyAccountFor(settings.LegacyProviderID)
	_, destErr := s.keys.Get(credentials.ServiceName, dest)
	if destErr != nil && !errors.Is(destErr, credentials.ErrNotFound) {
		return "", errUnknown("Failed to read the agent API key")
	}
	if errors.Is(destErr, credentials.ErrNotFound) {
		if err := s.writeKeyLocked(settings.LegacyProviderID, legacyKey); err != nil {
			return "", err
		}
	}
	if err := s.deleteLegacyKeyLocked(); err != nil {
		return "", err
	}
	return legacyKey, nil
}

// deleteLegacyKeyLocked removes the pre-named-provider keyring account.
func (s *Service) deleteLegacyKeyLocked() error {
	if err := s.keys.Delete(credentials.ServiceName, KeyAccount); err != nil &&
		!errors.Is(err, credentials.ErrNotFound) {
		return errUnknown("Failed to clear the agent API key")
	}
	return nil
}

func (s *Service) migrateLegacyProvidersLocked(current settings.AppSettings, legacyKey string) error {
	if current.AgentProvidersPresent {
		return nil
	}
	providers := current.AgentProviders
	if len(providers) == 0 {
		if legacyKey == "" {
			return nil
		}
		providers = []settings.AgentProvider{{
			ID:      settings.LegacyProviderID,
			Name:    settings.LegacyProviderName,
			BaseURL: current.AgentBaseURL,
			Models:  []string{current.AgentModel},
		}}
	}
	defaultID, defaultModel := current.AgentDefaultProviderID, current.AgentDefaultModel
	_, err := s.settings.Set(settings.Patch{
		AgentProviders:         &providers,
		AgentDefaultProviderID: &defaultID,
		AgentDefaultModel:      &defaultModel,
	})
	return err
}

func (s *Service) readKeyLocked(providerID string) (string, error) {
	account := KeyAccountFor(providerID)
	value, err := s.keys.Get(credentials.ServiceName, account)
	if err != nil {
		if errors.Is(err, credentials.ErrNotFound) {
			return "", nil
		}
		return "", errUnknown("Failed to read the agent API key")
	}
	m, ok := parseKeyManifest(value)
	if !ok {
		return value, nil
	}
	var b strings.Builder
	for i := 0; i < m.Chunks; i++ {
		chunk, err := s.keys.Get(credentials.ServiceName, keyChunkAccount(account, m.Generation, i))
		if err != nil {
			return "", errUnknown("Failed to read the agent API key")
		}
		b.WriteString(chunk)
	}
	return b.String(), nil
}

func (s *Service) writeKeyLocked(providerID, key string) error {
	account := KeyAccountFor(providerID)
	var oldManifest *keyManifest
	if prev, err := s.keys.Get(credentials.ServiceName, account); err == nil {
		if m, ok := parseKeyManifest(prev); ok {
			oldManifest = m
		}
	}

	if len(key) <= keyInlineMaxLen {
		if err := s.keys.Set(credentials.ServiceName, account, key); err != nil {
			return errUnknown("Failed to store the agent API key")
		}
		s.deleteChunksBestEffort(account, oldManifest)
		return nil
	}

	gen := uuid.NewString()
	chunks := make([]string, 0, (len(key)+keyChunkSize-1)/keyChunkSize)
	for off := 0; off < len(key); off += keyChunkSize {
		end := off + keyChunkSize
		if end > len(key) {
			end = len(key)
		}
		chunks = append(chunks, key[off:end])
	}
	for i, chunk := range chunks {
		if err := s.keys.Set(credentials.ServiceName, keyChunkAccount(account, gen, i), chunk); err != nil {
			s.deleteChunksBestEffort(account, &keyManifest{Generation: gen, Chunks: i})
			return errUnknown("Failed to store the agent API key")
		}
	}
	manifestBytes, err := json.Marshal(keyManifest{
		Type:       keyManifestType,
		Generation: gen,
		Chunks:     len(chunks),
	})
	if err != nil {
		s.deleteChunksBestEffort(account, &keyManifest{Generation: gen, Chunks: len(chunks)})
		return errUnknown("Failed to store the agent API key")
	}
	if err := s.keys.Set(credentials.ServiceName, account, string(manifestBytes)); err != nil {
		s.deleteChunksBestEffort(account, &keyManifest{Generation: gen, Chunks: len(chunks)})
		return errUnknown("Failed to store the agent API key")
	}
	s.deleteChunksBestEffort(account, oldManifest)
	return nil
}

func (s *Service) deleteKeyLocked(providerID string) error {
	account := KeyAccountFor(providerID)
	var oldManifest *keyManifest
	if prev, err := s.keys.Get(credentials.ServiceName, account); err == nil {
		if m, ok := parseKeyManifest(prev); ok {
			oldManifest = m
		}
	}
	if err := s.keys.Delete(credentials.ServiceName, account); err != nil &&
		!errors.Is(err, credentials.ErrNotFound) {
		return errUnknown("Failed to clear the agent API key")
	}
	s.deleteChunksBestEffort(account, oldManifest)
	return nil
}

func (s *Service) deleteChunksBestEffort(account string, m *keyManifest) {
	if m == nil {
		return
	}
	for i := 0; i < m.Chunks; i++ {
		_ = s.keys.Delete(credentials.ServiceName, keyChunkAccount(account, m.Generation, i))
	}
}

func (s *Service) statusFromLocked(current settings.AppSettings) (Status, error) {
	views := make([]ProviderStatus, 0, len(current.AgentProviders))
	configured := false
	for _, p := range current.AgentProviders {
		key, err := s.readKeyLocked(p.ID)
		if err != nil {
			return Status{}, err
		}
		hasKey := key != ""
		if hasKey && len(p.Models) > 0 {
			configured = true
		}
		models := p.Models
		if models == nil {
			models = []string{}
		}
		views = append(views, ProviderStatus{
			ID:      p.ID,
			Name:    p.Name,
			BaseURL: p.BaseURL,
			Models:  models,
			HasKey:  hasKey,
		})
	}
	defaultID, defaultModel := current.AgentDefaultProviderID, current.AgentDefaultModel
	if p, ok := findProvider(current.AgentProviders, defaultID); !ok || !providerHasModel(p, defaultModel) {
		defaultID, defaultModel = "", ""
		for _, v := range views {
			if v.HasKey && len(v.Models) > 0 {
				defaultID, defaultModel = v.ID, v.Models[0]
				break
			}
		}
		if defaultID == "" && len(current.AgentProviders) > 0 && len(current.AgentProviders[0].Models) > 0 {
			defaultID, defaultModel = current.AgentProviders[0].ID, current.AgentProviders[0].Models[0]
		}
	}
	if views == nil {
		views = []ProviderStatus{}
	}
	return Status{
		Configured:        configured,
		Providers:         views,
		DefaultProviderID: defaultID,
		DefaultModel:      defaultModel,
	}, nil
}

func providerHasModel(p settings.AgentProvider, model string) bool {
	for _, m := range p.Models {
		if m == model {
			return true
		}
	}
	return false
}

func findProvider(providers []settings.AgentProvider, id string) (settings.AgentProvider, bool) {
	for _, p := range providers {
		if p.ID == id {
			return p, true
		}
	}
	return settings.AgentProvider{}, false
}
