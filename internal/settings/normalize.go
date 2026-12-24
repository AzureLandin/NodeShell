package settings

import (
	"encoding/json"
	"math"
	"math/big"
	"strconv"
	"strings"
	"unicode"

	"nodeshell/internal/permission"
)

func normalizeLanguage(value string) string {
	if value == "en" || value == "zh" {
		return value
	}
	return Defaults.Language
}

func normalizeTerminalFontFamily(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed != "" {
		return trimmed
	}
	return Defaults.TerminalFontFamily
}

// normalizeTerminalFontSize clamps and rounds in the float domain (matching
// TS Math.min/Math.max/Math.round order) before converting to int, so huge
// values like 1e300 clamp to the max instead of overflowing int.
func normalizeTerminalFontSize(value float64) int {
	if !finite(value) {
		return Defaults.TerminalFontSize
	}
	return clampRound(FontSizeMin, FontSizeMax, value)
}

func normalizeMcpIdleTimeoutMinutes(value float64) int {
	if !finite(value) {
		return Defaults.McpIdleTimeoutMinutes
	}
	return clampRound(McpIdleTimeoutMin, McpIdleTimeoutMax, value)
}

func normalizeMcpMaxSessions(value float64) int {
	if !finite(value) {
		return Defaults.McpMaxSessions
	}
	return clampRound(McpMaxSessionsMin, McpMaxSessionsMax, value)
}

func normalizeThemePreference(value string) string {
	if value == "system" || value == "light" || value == "dark" {
		return value
	}
	return Defaults.ThemePreference
}

// normalizePermissionPolicy keeps only ask/allow/deny; anything else falls
// back to ask so a corrupt file never silently auto-allows tool calls.
func normalizePermissionPolicy(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "ask", "allow", "deny":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return Defaults.PermissionPolicy
	}
}

// coerceString resolves a string field the way the TS normalize* functions
// do: a JSON string wins; a missing field, null, number or boolean is not a
// string, and each normalizer maps it to its default.
func coerceString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// coerceNumber resolves a numeric field the way TS Number(value) does: JSON
// numbers, parseable numeric strings (including 0x/0b/0o prefixes, Infinity),
// booleans, null, and single-element arrays coerce; anything else — objects,
// multi-element arrays, absent fields — is not-a-number, which the normalizers
// turn into the default. Minimal by design; no general JS engine.
func coerceNumber(raw json.RawMessage) float64 {
	raw = skipSpace(raw)
	if len(raw) == 0 {
		return math.NaN() // absent field: TS Number(undefined)
	}
	switch raw[0] {
	case '{':
		return math.NaN()
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(raw, &elems) != nil {
			return math.NaN()
		}
		switch len(elems) {
		case 0:
			return 0 // Number([]) = 0
		case 1:
			return coerceNumber(elems[0])
		default:
			return math.NaN() // Number([a, b]) = NaN
		}
	case '"':
		return jsStringToNumber(raw)
	case 't':
		return 1 // Number(true)
	case 'f':
		return 0 // Number(false)
	case 'n':
		return 0 // Number(null)
	default:
		var f float64
		if json.Unmarshal(raw, &f) == nil {
			return f
		}
		return math.NaN()
	}
}

// jsStringToNumber replicates JS ToNumber on a string: trim whitespace (empty
// -> 0), then Infinity, 0x/0b/0o prefixed literals, or a decimal float.
func jsStringToNumber(raw json.RawMessage) float64 {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return math.NaN()
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if s == "Infinity" || s == "+Infinity" {
		return math.Inf(1)
	}
	if s == "-Infinity" {
		return math.Inf(-1)
	}
	// JS accepts 0x/0b/0o literals case-insensitively; one table loop keeps
	// the prefix handling identical without three separate branches.
	for _, p := range [...]struct {
		prefix string
		base   int
	}{
		{"0x", 16}, {"0b", 2}, {"0o", 8},
	} {
		if len(s) > len(p.prefix) && strings.EqualFold(s[:len(p.prefix)], p.prefix) {
			return bigIntToFloat(s[len(p.prefix):], p.base)
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

// bigIntToFloat parses an integer literal in the given base with arbitrary
// precision and converts to float64, matching JS's approximate result for
// very long literals and exact values for short ones.
func bigIntToFloat(digits string, base int) float64 {
	n, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return math.NaN()
	}
	f, _ := new(big.Float).SetInt(n).Float64()
	return f
}

// skipSpace returns raw with leading JSON whitespace removed.
func skipSpace(raw []byte) []byte {
	for len(raw) > 0 && unicode.IsSpace(rune(raw[0])) {
		raw = raw[1:]
	}
	return raw
}

func finite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// clampRound clamps v into [min, max] and rounds, in float64, then converts
// to int — equivalent to TS Math.min(max, Math.max(min, Math.round(v))) for
// integer bounds, and safe for out-of-range floats.
func clampRound(min, max int, v float64) int {
	return int(math.Round(math.Min(float64(max), math.Max(float64(min), v))))
}

type rawValues struct {
	language                string
	terminalFontFamily      string
	terminalFontSize        float64
	mcpIdleTimeoutMinutes   float64
	mcpMaxSessions          float64
	themePreference         string
	agentBaseURL            string
	agentModel              string
	agentProviders          []AgentProvider
	agentProvidersPresent   bool
	agentDefaultProviderID  string
	agentDefaultModel       string
	agentContextWindow      float64
	agentThinkingStrength   string
	agentContextCompression string
	permissionPolicy        string
	mcpPermissionMode       string
}

func normalizeValues(v rawValues) AppSettings {
	providers := v.agentProviders
	if v.agentProvidersPresent && providers == nil {
		providers = []AgentProvider{}
	}
	defaultID, defaultModel := normalizeAgentDefault(v.agentDefaultProviderID, v.agentDefaultModel, providers)
	return AppSettings{
		Language:                normalizeLanguage(v.language),
		TerminalFontFamily:      normalizeTerminalFontFamily(v.terminalFontFamily),
		TerminalFontSize:        normalizeTerminalFontSize(v.terminalFontSize),
		McpIdleTimeoutMinutes:   normalizeMcpIdleTimeoutMinutes(v.mcpIdleTimeoutMinutes),
		McpMaxSessions:          normalizeMcpMaxSessions(v.mcpMaxSessions),
		ThemePreference:         normalizeThemePreference(v.themePreference),
		AgentBaseURL:            normalizeAgentBaseURL(v.agentBaseURL),
		AgentModel:              normalizeAgentModel(v.agentModel),
		AgentProviders:          providers,
		AgentDefaultProviderID:  defaultID,
		AgentDefaultModel:       defaultModel,
		AgentProvidersPresent:   v.agentProvidersPresent,
		AgentContextWindow:      normalizeAgentContextWindow(v.agentContextWindow),
		AgentThinkingStrength:   normalizeAgentThinkingStrength(v.agentThinkingStrength),
		AgentContextCompression: normalizeAgentContextCompression(v.agentContextCompression),
		PermissionPolicy:        normalizePermissionPolicy(v.permissionPolicy),
		McpPermissionMode:       normalizeMcpPermissionMode(v.mcpPermissionMode),
	}
}

func normalizeSettings(raw fileSettings) AppSettings {
	url := normalizeAgentBaseURL(coerceString(raw.AgentBaseURL))
	model := normalizeAgentModel(coerceString(raw.AgentModel))
	providers, present := normalizeAgentProvidersRaw(raw.AgentProviders)
	if !present && raw.rawWasObject {
		providers = []AgentProvider{synthesiseLegacyProvider(url, model)}
	}
	return normalizeValues(rawValues{
		language:                coerceString(raw.Language),
		terminalFontFamily:      coerceString(raw.TerminalFontFamily),
		terminalFontSize:        coerceNumber(raw.TerminalFontSize),
		mcpIdleTimeoutMinutes:   coerceNumber(raw.McpIdleTimeoutMinutes),
		mcpMaxSessions:          coerceNumber(raw.McpMaxSessions),
		themePreference:         coerceString(raw.ThemePreference),
		agentBaseURL:            url,
		agentModel:              model,
		agentProviders:          providers,
		agentProvidersPresent:   present,
		agentDefaultProviderID:  coerceString(raw.AgentDefaultProviderID),
		agentDefaultModel:       coerceString(raw.AgentDefaultModel),
		agentContextWindow:      coerceNumber(raw.AgentContextWindow),
		agentThinkingStrength:   coerceString(raw.AgentThinkingStrength),
		agentContextCompression: coerceString(raw.AgentContextCompression),
		permissionPolicy:        coerceString(raw.PermissionPolicy),
		mcpPermissionMode:       coerceString(raw.McpPermissionMode),
	})
}
func normalizeMcpPermissionMode(value string) string {
	return string(permission.ParseMCPMode(value))
}
