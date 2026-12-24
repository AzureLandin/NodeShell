package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The agent endpoint is only ever read back as an http(s) URL: a non-HTTP
// scheme in the file must not be able to redirect the assistant, and a
// blank/oversized model or URL falls back to the default.
func TestAgentEndpointNormalisation(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		wantURL   string
		wantModel string
	}{
		{"trailing slash trimmed", `{"agentBaseUrl": "https://x.test/v1/", "agentModel": " m "}`,
			"https://x.test/v1", "m"},
		{"non-http scheme rejected", `{"agentBaseUrl": "file:///etc/passwd"}`,
			Defaults.AgentBaseURL, Defaults.AgentModel},
		{"blank falls back", `{"agentBaseUrl": "  ", "agentModel": ""}`,
			Defaults.AgentBaseURL, Defaults.AgentModel},
		{"wrong type falls back", `{"agentBaseUrl": 7, "agentModel": true}`,
			Defaults.AgentBaseURL, Defaults.AgentModel},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := New(dir).Get()
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.AgentBaseURL != tc.wantURL || got.AgentModel != tc.wantModel {
				t.Fatalf("agent config = (%q, %q), want (%q, %q)",
					got.AgentBaseURL, got.AgentModel, tc.wantURL, tc.wantModel)
			}
		})
	}
}

// Long values are garbage rather than configuration: they must not be
// persisted or sent to an endpoint.
func TestAgentFieldsRejectOversizedValues(t *testing.T) {
	long := "https://x.test/" + strings.Repeat("a", AgentFieldMaxLen)
	got, err := newStore(t).Set(Patch{AgentBaseURL: &long, AgentModel: &long})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.AgentBaseURL != Defaults.AgentBaseURL || got.AgentModel != Defaults.AgentModel {
		t.Fatalf("oversized agent fields were kept: %+v", got)
	}
}
func TestAgentProvidersNormalisation(t *testing.T) {
	dir := t.TempDir()
	raw := `{
	  "agentProviders": [
	    {"id": "p1", "name": " DeepSeek ", "baseUrl": "https://api.deepseek.com/v1/", "models": [" deepseek-chat ", "deepseek-chat", ""]},
	    {"id": "p1", "name": "dup", "baseUrl": "https://x.test/v1", "models": ["m"]},
	    {"id": "bad::id", "name": "x", "baseUrl": "https://x.test/v1", "models": ["m"]},
	    {"id": "file", "name": "x", "baseUrl": "file:///etc/passwd", "models": ["m"]},
	    {"id": "p2", "name": "Local", "baseUrl": "http://127.0.0.1:11434/v1", "models": ["llama"]}
	  ],
	  "agentDefaultProviderId": "missing",
	  "agentDefaultModel": "nope"
	}`
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.AgentProvidersPresent {
		t.Fatal("a present agentProviders field must set AgentProvidersPresent")
	}
	want := []AgentProvider{
		{ID: "p1", Name: "DeepSeek", BaseURL: "https://api.deepseek.com/v1", Models: []string{"deepseek-chat"}},
		{ID: "p2", Name: "Local", BaseURL: "http://127.0.0.1:11434/v1", Models: []string{"llama"}},
	}
	if !reflect.DeepEqual(got.AgentProviders, want) {
		t.Fatalf("providers = %+v, want %+v", got.AgentProviders, want)
	}
	if got.AgentDefaultProviderID != "p1" || got.AgentDefaultModel != "deepseek-chat" {
		t.Fatalf("default = (%q, %q), want the first valid provider's first model",
			got.AgentDefaultProviderID, got.AgentDefaultModel)
	}
}

func TestEmptyAgentProvidersIsNotLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"agentProviders": [], "agentBaseUrl": "https://api.deepseek.com/v1", "agentModel": "deepseek-chat"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.AgentProvidersPresent {
		t.Fatal("empty array is a present field")
	}
	if len(got.AgentProviders) != 0 {
		t.Fatalf("empty array must not synthesise a legacy provider: %+v", got.AgentProviders)
	}
}

func TestAgentProvidersCapAndSetRoundTrip(t *testing.T) {
	in := make([]AgentProvider, AgentProviderMax+2)
	for i := range in {
		in[i] = AgentProvider{
			ID:      "p" + strings.Repeat("x", i) + "id",
			Name:    "N",
			BaseURL: "https://x.test/v1",
			Models:  []string{"m"},
		}
	}
	got, err := newStore(t).Set(Patch{AgentProviders: &in})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if len(got.AgentProviders) != AgentProviderMax {
		t.Fatalf("kept %d providers, want the %d cap", len(got.AgentProviders), AgentProviderMax)
	}
	if !got.AgentProvidersPresent {
		t.Fatal("Set must persist agentProviders as a present field")
	}
}

// The agent runtime knobs are global and conservative by default: no context
// budget of our own, no forced reasoning effort and no silent compaction.
func TestAgentRuntimeDefaults(t *testing.T) {
	got, err := newStore(t).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.AgentContextWindow != 0 {
		t.Fatalf("agentContextWindow = %d, want 0 (unlimited)", got.AgentContextWindow)
	}
	if got.AgentThinkingStrength != AgentThinkingAuto {
		t.Fatalf("agentThinkingStrength = %q, want %q", got.AgentThinkingStrength, AgentThinkingAuto)
	}
	if got.AgentContextCompression != AgentCompressionOff {
		t.Fatalf("agentContextCompression = %q, want %q", got.AgentContextCompression, AgentCompressionOff)
	}
	if Defaults.AgentContextWindow != 0 ||
		Defaults.AgentThinkingStrength != AgentThinkingAuto ||
		Defaults.AgentContextCompression != AgentCompressionOff {
		t.Fatalf("Defaults = %+v, want the conservative agent runtime defaults", Defaults)
	}
}

// A file written before these fields existed still loads with the defaults.
func TestLegacyFileGetsAgentRuntimeDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"language": "en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.AgentContextWindow != 0 ||
		got.AgentThinkingStrength != AgentThinkingAuto ||
		got.AgentContextCompression != AgentCompressionOff {
		t.Fatalf("legacy file agent runtime = %+v, want the defaults", got)
	}
}

// The context window is 0 (unlimited) or clamped into [4096, 1048576]; a
// value that is not a number at all falls back to the default.
func TestAgentContextWindowNormalisation(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{"zero means unlimited", `{"agentContextWindow": 0}`, 0},
		{"inside the range is kept", `{"agentContextWindow": 32768}`, 32768},
		{"lower bound is kept", `{"agentContextWindow": 4096}`, 4096},
		{"upper bound is kept", `{"agentContextWindow": 1048576}`, 1048576},
		{"below the range clamps up", `{"agentContextWindow": 100}`, 4096},
		{"negative clamps up", `{"agentContextWindow": -1}`, 4096},
		{"above the range clamps down", `{"agentContextWindow": 99999999}`, 1048576},
		{"fractional rounds", `{"agentContextWindow": 8192.6}`, 8193},
		{"numeric string is coerced", `{"agentContextWindow": "16384"}`, 16384},
		{"not a number falls back", `{"agentContextWindow": "abc"}`, 0},
		{"wrong type falls back", `{"agentContextWindow": {}}`, 0},
		{"absent falls back", `{}`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := New(dir).Get()
			if err != nil {
				t.Fatalf("Get(%s): %v", tc.raw, err)
			}
			if got.AgentContextWindow != tc.want {
				t.Fatalf("agentContextWindow from %s = %d, want %d", tc.raw, got.AgentContextWindow, tc.want)
			}
		})
	}
}

// Unknown enum values fall back safely instead of pinning the runtime to a
// mode the provider does not know.
func TestAgentRuntimeEnumNormalisation(t *testing.T) {
	cases := []struct {
		raw             string
		wantStrength    string
		wantCompression string
	}{
		{`{}`, AgentThinkingAuto, AgentCompressionOff},
		{`{"agentThinkingStrength": "auto"}`, AgentThinkingAuto, AgentCompressionOff},
		{`{"agentThinkingStrength": "low"}`, AgentThinkingLow, AgentCompressionOff},
		{`{"agentThinkingStrength": "medium"}`, AgentThinkingMedium, AgentCompressionOff},
		{`{"agentThinkingStrength": "high"}`, AgentThinkingHigh, AgentCompressionOff},
		{`{"agentContextCompression": "auto"}`, AgentThinkingAuto, AgentCompressionAuto},
		{`{"agentThinkingStrength": "ultra"}`, AgentThinkingAuto, AgentCompressionOff},
		{`{"agentThinkingStrength": 7}`, AgentThinkingAuto, AgentCompressionOff},
		{`{"agentContextCompression": "always"}`, AgentThinkingAuto, AgentCompressionOff},
		{`{"agentContextCompression": true}`, AgentThinkingAuto, AgentCompressionOff},
	}
	for _, tc := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(tc.raw), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := New(dir).Get()
		if err != nil {
			t.Fatalf("Get(%s): %v", tc.raw, err)
		}
		if got.AgentThinkingStrength != tc.wantStrength {
			t.Fatalf("agentThinkingStrength from %s = %q, want %q", tc.raw, got.AgentThinkingStrength, tc.wantStrength)
		}
		if got.AgentContextCompression != tc.wantCompression {
			t.Fatalf("agentContextCompression from %s = %q, want %q", tc.raw, got.AgentContextCompression, tc.wantCompression)
		}
	}
}

// Set normalises the agent runtime fields exactly like Get does.
func TestSetNormalisesAgentRuntimeFields(t *testing.T) {
	store := newStore(t)
	strength := "ultra"
	compression := "always"
	got, err := store.Set(Patch{
		AgentContextWindow:      f64p(100),
		AgentThinkingStrength:   &strength,
		AgentContextCompression: &compression,
	})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.AgentContextWindow != AgentContextWindowMin {
		t.Fatalf("agentContextWindow = %d, want %d", got.AgentContextWindow, AgentContextWindowMin)
	}
	if got.AgentThinkingStrength != AgentThinkingAuto {
		t.Fatalf("agentThinkingStrength = %q, want %q", got.AgentThinkingStrength, AgentThinkingAuto)
	}
	if got.AgentContextCompression != AgentCompressionOff {
		t.Fatalf("agentContextCompression = %q, want %q", got.AgentContextCompression, AgentCompressionOff)
	}
}

// A partial patch must only touch the field it carries: the other agent
// runtime fields and the unrelated settings survive unchanged.
func TestPartialAgentRuntimePatchKeepsOtherFields(t *testing.T) {
	store := newStore(t)
	strength := "medium"
	compression := "auto"
	if _, err := store.Set(Patch{
		AgentContextWindow:      f64p(32768),
		AgentThinkingStrength:   &strength,
		AgentContextCompression: &compression,
	}); err != nil {
		t.Fatalf("Set: %v", err)
	}

	onlyWindow := f64p(65536)
	got, err := store.Set(Patch{AgentContextWindow: onlyWindow})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.AgentContextWindow != 65536 {
		t.Fatalf("agentContextWindow = %d, want 65536", got.AgentContextWindow)
	}
	if got.AgentThinkingStrength != AgentThinkingMedium {
		t.Fatalf("agentThinkingStrength = %q, want %q (a partial patch must not clobber it)",
			got.AgentThinkingStrength, AgentThinkingMedium)
	}
	if got.AgentContextCompression != AgentCompressionAuto {
		t.Fatalf("agentContextCompression = %q, want %q (a partial patch must not clobber it)",
			got.AgentContextCompression, AgentCompressionAuto)
	}
	if got.Language != Defaults.Language || got.TerminalFontSize != Defaults.TerminalFontSize {
		t.Fatalf("unrelated settings changed: %+v", got)
	}

	// The persisted file keeps every field, not only the patched one.
	raw, err := os.ReadFile(filepath.Join(store.dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("persisted JSON invalid: %v (%q)", err, raw)
	}
	if file["agentContextWindow"] != float64(65536) ||
		file["agentThinkingStrength"] != AgentThinkingMedium ||
		file["agentContextCompression"] != AgentCompressionAuto {
		t.Fatalf("persisted agent runtime mismatch: %v", file)
	}
}
