package settings

import (
	"encoding/json"
	"math"
	"strings"
)

// normalizeAgentBaseURL keeps only an http(s) URL of sane length; anything
// else falls back to the default, so a corrupt or hostile settings file can
// never redirect the assistant to a non-HTTP scheme (file:, data:).
func normalizeAgentBaseURL(value string) string {
	if u, ok := parseAgentBaseURL(value); ok {
		return u
	}
	return Defaults.AgentBaseURL
}

func normalizeAgentModel(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || len(trimmed) > AgentFieldMaxLen {
		return Defaults.AgentModel
	}
	return trimmed
}

// parseAgentBaseURL is the provider-list variant of normalizeAgentBaseURL: a
// bad URL is rejected instead of rewritten to the OpenAI default, so one
// corrupt provider cannot silently redirect traffic.
func parseAgentBaseURL(value string) (string, bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(value), "/")
	if trimmed == "" || len(trimmed) > AgentFieldMaxLen {
		return "", false
	}
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return "", false
	}
	return trimmed, true
}

func validProviderID(id string) bool {
	if id == "" || len(id) > 64 || strings.Contains(id, "::") {
		return false
	}
	for _, r := range id {
		if r <= 32 || r == 127 {
			return false
		}
	}
	return true
}

func normalizeModelID(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || len(trimmed) > AgentFieldMaxLen {
		return ""
	}
	return trimmed
}

func normalizeModelList(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		id := normalizeModelID(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= AgentModelsMax {
			break
		}
	}
	return out
}

func normalizeOneProvider(id, name, baseURL string, models []string) (AgentProvider, bool) {
	id = strings.TrimSpace(id)
	if !validProviderID(id) {
		return AgentProvider{}, false
	}
	name = strings.TrimSpace(name)
	if name == "" || len(name) > AgentNameMaxLen {
		return AgentProvider{}, false
	}
	url, ok := parseAgentBaseURL(baseURL)
	if !ok {
		return AgentProvider{}, false
	}
	return AgentProvider{
		ID:      id,
		Name:    name,
		BaseURL: url,
		Models:  normalizeModelList(models),
	}, true
}

func normalizeProviderList(in []AgentProvider) []AgentProvider {
	seen := make(map[string]struct{}, len(in))
	out := make([]AgentProvider, 0, len(in))
	for _, p := range in {
		next, ok := normalizeOneProvider(p.ID, p.Name, p.BaseURL, p.Models)
		if !ok {
			continue
		}
		if _, dup := seen[next.ID]; dup {
			continue
		}
		seen[next.ID] = struct{}{}
		out = append(out, next)
		if len(out) >= AgentProviderMax {
			break
		}
	}
	return out
}

func normalizeAgentProvidersRaw(raw json.RawMessage) (providers []AgentProvider, present bool) {
	if len(raw) == 0 {
		return nil, false
	}
	present = true
	raw = skipSpace(raw)
	if string(raw) == "null" {
		return []AgentProvider{}, true
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return []AgentProvider{}, true
	}
	parsed := make([]AgentProvider, 0, len(items))
	for _, item := range items {
		var row struct {
			ID      json.RawMessage `json:"id"`
			Name    json.RawMessage `json:"name"`
			BaseURL json.RawMessage `json:"baseUrl"`
			Models  json.RawMessage `json:"models"`
		}
		if json.Unmarshal(item, &row) != nil {
			continue
		}
		models := coerceStringSlice(row.Models)
		p, ok := normalizeOneProvider(coerceString(row.ID), coerceString(row.Name), coerceString(row.BaseURL), models)
		if !ok {
			continue
		}
		parsed = append(parsed, p)
	}
	return normalizeProviderList(parsed), true
}

func coerceStringSlice(raw json.RawMessage) []string {
	raw = skipSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var elems []json.RawMessage
	if json.Unmarshal(raw, &elems) != nil {
		return nil
	}
	out := make([]string, 0, len(elems))
	for _, el := range elems {
		if s := coerceString(el); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func normalizeAgentDefault(id, model string, providers []AgentProvider) (string, string) {
	id = strings.TrimSpace(id)
	model = strings.TrimSpace(model)
	for _, p := range providers {
		if p.ID != id {
			continue
		}
		for _, m := range p.Models {
			if m == model {
				return p.ID, m
			}
		}
		if len(p.Models) > 0 {
			return p.ID, p.Models[0]
		}
		return "", ""
	}
	if len(providers) > 0 && len(providers[0].Models) > 0 {
		return providers[0].ID, providers[0].Models[0]
	}
	return "", ""
}

// NormalizeProvider validates one provider the way Get/Set do, so the App
// upsert path cannot persist a name, URL or id that the store would drop.
func NormalizeProvider(p AgentProvider) (AgentProvider, bool) {
	return normalizeOneProvider(p.ID, p.Name, p.BaseURL, p.Models)
}

func synthesiseLegacyProvider(url, model string) AgentProvider {
	return AgentProvider{
		ID:      LegacyProviderID,
		Name:    LegacyProviderName,
		BaseURL: normalizeAgentBaseURL(url),
		Models:  []string{normalizeAgentModel(model)},
	}
}

// normalizeAgentContextWindow keeps 0 (unlimited / legacy behaviour) and
// otherwise clamps the estimated token budget into
// [AgentContextWindowMin, AgentContextWindowMax]. A value that is not a
// number at all falls back to the default instead of clamping, matching how
// the other numeric settings behave.
func normalizeAgentContextWindow(value float64) int {
	if !finite(value) {
		return Defaults.AgentContextWindow
	}
	rounded := math.Round(value)
	if rounded == 0 {
		return 0
	}
	return clampRound(AgentContextWindowMin, AgentContextWindowMax, rounded)
}

// normalizeAgentThinkingStrength keeps only auto/low/medium/high; anything
// else falls back to auto so an unknown value never pins the runtime to a
// reasoning effort the provider does not know.
func normalizeAgentThinkingStrength(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case AgentThinkingLow, AgentThinkingMedium, AgentThinkingHigh, AgentThinkingAuto:
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return Defaults.AgentThinkingStrength
	}
}

// normalizeAgentContextCompression keeps only off/auto; anything else falls
// back to off so history is never compacted behind the user's back.
func normalizeAgentContextCompression(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case AgentCompressionAuto:
		return AgentCompressionAuto
	default:
		return Defaults.AgentContextCompression
	}
}
