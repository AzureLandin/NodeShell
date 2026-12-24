// Package settings persists app settings in settings.json, replicating the
// Electron settings-store.ts defaults, validation, clamping and merge
// semantics so the Wails build reads the same file and produces the same
// values the frontend expects.
package settings

import (
	"encoding/json"

	"nodeshell/internal/permission"
)

// AgentProvider is one named OpenAI-compatible endpoint. The API key lives in
// the OS keyring under this provider's id and never in this file.
type AgentProvider struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	BaseURL string   `json:"baseUrl"`
	Models  []string `json:"models"`
}

// AppSettings mirrors src/shared/types.ts AppSettings. The agent fields hold
// the non-secret half of the sidebar assistant's configuration; its API key
// lives in the OS keyring and never in this file.
type AppSettings struct {
	Language              string `json:"language"`
	TerminalFontFamily    string `json:"terminalFontFamily"`
	TerminalFontSize      int    `json:"terminalFontSize"`
	McpIdleTimeoutMinutes int    `json:"mcpIdleTimeoutMinutes"`
	McpMaxSessions        int    `json:"mcpMaxSessions"`
	ThemePreference       string `json:"themePreference"`
	// AgentBaseURL and AgentModel are the pre-multi-provider endpoint. They
	// are still read so an old settings.json can be migrated into
	// AgentProviders; they are not a write source for new configuration.
	AgentBaseURL string `json:"agentBaseUrl"`
	AgentModel   string `json:"agentModel"`
	// AgentProviders is the named-provider list. An empty slice is a valid
	// configured-empty state (the user deleted every provider).
	AgentProviders []AgentProvider `json:"agentProviders"`
	// AgentDefaultProviderID and AgentDefaultModel are the conversation
	// picker's starting selection for a new SSH tab.
	AgentDefaultProviderID string `json:"agentDefaultProviderId"`
	AgentDefaultModel      string `json:"agentDefaultModel"`
	// AgentContextWindow is the estimated context budget (tokens) the agent
	// runtime keeps for one conversation. 0 means "unlimited": the legacy
	// behaviour where the provider's own model limit decides.
	AgentContextWindow int `json:"agentContextWindow"`
	// AgentThinkingStrength is the reasoning effort requested from the
	// provider: auto (default), low, medium or high.
	AgentThinkingStrength string `json:"agentThinkingStrength"`
	// AgentContextCompression is off (default) or auto: whether the runtime
	// may compact its own history when the context budget runs out.
	AgentContextCompression string `json:"agentContextCompression"`
	// AgentProvidersPresent is true when agentProviders was in the file
	// (including an empty array). False means a pre-multi-provider file or a
	// missing file; Get then synthesises a legacy provider from the old
	// endpoint fields when the file was an object. Not persisted.
	AgentProvidersPresent bool `json:"-"`
	// PermissionPolicy is ask (default), allow, or deny. It gates sensitive
	// GUI sidebar-agent tools only. MCP stdio uses McpPermissionMode.
	PermissionPolicy string `json:"permissionPolicy"`
	// McpPermissionMode is external (default: MCP client owns user consent)
	// or local (NodeShell NativeGate). Safety checks always remain in effect.
	McpPermissionMode string `json:"mcpPermissionMode"`
}

// Defaults matches DEFAULT_SETTINGS in settings-store.ts, plus the agent
// endpoint defaults (an OpenAI-compatible base URL including the provider's
// version prefix, following the OPENAI_BASE_URL convention).
var Defaults = AppSettings{
	Language:              "zh",
	TerminalFontFamily:    "Hack",
	TerminalFontSize:      14,
	McpIdleTimeoutMinutes: 10,
	McpMaxSessions:        8,
	ThemePreference:       "system",
	AgentBaseURL:          "https://api.openai.com/v1",
	AgentModel:            "gpt-4o-mini",
	PermissionPolicy:      "ask",
	McpPermissionMode:     string(permission.MCPModeExternal),
	// Agent runtime defaults are conservative: no context budget of our own
	// (0 = the provider's model limit applies), no forced reasoning effort
	// and no automatic history compaction.
	AgentContextWindow:      0,
	AgentThinkingStrength:   AgentThinkingAuto,
	AgentContextCompression: AgentCompressionOff,
}

// Bounds from settings-store.ts.
const (
	FontSizeMin       = 10
	FontSizeMax       = 24
	McpIdleTimeoutMin = 1
	McpIdleTimeoutMax = 120
	McpMaxSessionsMin = 1
	McpMaxSessionsMax = 32
	// AgentFieldMaxLen bounds the agent endpoint strings. A value longer than
	// this is treated as garbage and falls back to the default rather than
	// being persisted and sent to an endpoint.
	AgentFieldMaxLen = 512
	// AgentNameMaxLen bounds a provider display name.
	AgentNameMaxLen = 64
	// AgentProviderMax is the number of named providers kept after normalize.
	AgentProviderMax = 16
	// AgentModelsMax is the number of model ids kept on one provider.
	AgentModelsMax = 32
	// LegacyProviderID is the stable id assigned when an old single-endpoint
	// settings file is synthesised into a provider list.
	LegacyProviderID = "legacy"
	// LegacyProviderName is the display name of that synthesised provider.
	LegacyProviderName = "Default"
	// AgentContextWindowMin and AgentContextWindowMax bound the agent
	// context budget in tokens. 0 is a valid value on its own and means
	// "unlimited" (the provider's model limit applies).
	AgentContextWindowMin = 4096
	AgentContextWindowMax = 1048576
	// AgentThinkingAuto lets the provider choose the reasoning effort.
	AgentThinkingAuto = "auto"
	// AgentThinkingLow and AgentThinkingMedium are explicit reasoning
	// effort levels; AgentThinkingHigh requests the most thorough one.
	AgentThinkingLow    = "low"
	AgentThinkingMedium = "medium"
	AgentThinkingHigh   = "high"
	// AgentCompressionOff disables automatic context compaction.
	AgentCompressionOff = "off"
	// AgentCompressionAuto lets the runtime compact its own history when
	// the context budget runs out.
	AgentCompressionAuto = "auto"
)

// Patch mirrors the Partial<AppSettings> passed to settings.set; nil fields
// are left unchanged. Numeric fields are floats so fractional input is
// rounded exactly like the TS normalize functions.
type Patch struct {
	Language                *string          `json:"language"`
	TerminalFontFamily      *string          `json:"terminalFontFamily"`
	TerminalFontSize        *float64         `json:"terminalFontSize"`
	McpIdleTimeoutMinutes   *float64         `json:"mcpIdleTimeoutMinutes"`
	McpMaxSessions          *float64         `json:"mcpMaxSessions"`
	ThemePreference         *string          `json:"themePreference"`
	AgentBaseURL            *string          `json:"agentBaseUrl"`
	AgentModel              *string          `json:"agentModel"`
	AgentProviders          *[]AgentProvider `json:"agentProviders"`
	AgentDefaultProviderID  *string          `json:"agentDefaultProviderId"`
	AgentDefaultModel       *string          `json:"agentDefaultModel"`
	AgentContextWindow      *float64         `json:"agentContextWindow"`
	AgentThinkingStrength   *string          `json:"agentThinkingStrength"`
	AgentContextCompression *string          `json:"agentContextCompression"`
	PermissionPolicy        *string          `json:"permissionPolicy"`
	McpPermissionMode       *string          `json:"mcpPermissionMode"`
}

// Error carries the stable config error code the frontend maps onto
// AppError.code (CONFIG_READ_FAILED, CONFIG_WRITE_FAILED).
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// ErrorCode lets apperror.Format carry the stable code across IPC.
func (e *Error) ErrorCode() string { return e.Code }

// fileSettings is the on-disk shape. All value fields are raw JSON so values
// that would fail strict decoding (e.g. wrong-typed or non-numeric) still
// reach the Number()/typeof-style coercion the TS normalize* functions apply.
type fileSettings struct {
	Language                json.RawMessage `json:"language"`
	TerminalFontFamily      json.RawMessage `json:"terminalFontFamily"`
	TerminalFontSize        json.RawMessage `json:"terminalFontSize"`
	McpIdleTimeoutMinutes   json.RawMessage `json:"mcpIdleTimeoutMinutes"`
	McpMaxSessions          json.RawMessage `json:"mcpMaxSessions"`
	ThemePreference         json.RawMessage `json:"themePreference"`
	AgentBaseURL            json.RawMessage `json:"agentBaseUrl"`
	AgentModel              json.RawMessage `json:"agentModel"`
	AgentProviders          json.RawMessage `json:"agentProviders"`
	AgentDefaultProviderID  json.RawMessage `json:"agentDefaultProviderId"`
	AgentDefaultModel       json.RawMessage `json:"agentDefaultModel"`
	AgentContextWindow      json.RawMessage `json:"agentContextWindow"`
	AgentThinkingStrength   json.RawMessage `json:"agentThinkingStrength"`
	AgentContextCompression json.RawMessage `json:"agentContextCompression"`
	PermissionPolicy        json.RawMessage `json:"permissionPolicy"`
	McpPermissionMode       json.RawMessage `json:"mcpPermissionMode"`
	// rawWasObject is true when the file parsed as a JSON object. An array
	// top-level yields defaults and must not synthesise a legacy provider.
	rawWasObject bool
}
