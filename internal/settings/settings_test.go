package settings

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const fullFixture = `{
  "language": "en",
  "terminalFontFamily": "Cascadia Code",
  "terminalFontSize": 16,
  "mcpIdleTimeoutMinutes": 30,
  "mcpMaxSessions": 4,
  "themePreference": "light",
  "agentBaseUrl": "https://api.deepseek.com/v1",
  "agentModel": "deepseek-chat"
}`

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(t.TempDir())
}
func TestDefaultsWhenFileMissing(t *testing.T) {
	got, err := newStore(t).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !reflect.DeepEqual(got, Defaults) {
		t.Fatalf("got %+v, want defaults %+v", got, Defaults)
	}
}
func TestInvalidLanguageFallsBackToZh(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"language": "fr"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatal(err)
	}
	if got.Language != "zh" {
		t.Fatalf("language = %q, want zh", got.Language)
	}
}
func TestInvalidThemeFallsBackToSystem(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"themePreference": "neon"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatal(err)
	}
	if got.ThemePreference != "system" {
		t.Fatalf("theme = %q, want system", got.ThemePreference)
	}
}
func TestNumericStringsCoercedLikeNumber(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"terminalFontSize": "16", "mcpMaxSessions": "abc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.TerminalFontSize != 16 {
		t.Fatalf("fontSize = %d, want 16 (Number(\"16\"))", got.TerminalFontSize)
	}
	if got.McpMaxSessions != 8 {
		t.Fatalf("mcpMaxSessions = %d, want 8 (Number(\"abc\") = NaN)", got.McpMaxSessions)
	}
}
func TestWrongTypedStringFieldsNormalizeLikeTS(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"language": 5, "terminalFontFamily": 123, "themePreference": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get with wrong-typed string fields: %v", err)
	}
	want := AppSettings{Language: "zh", TerminalFontFamily: "Hack", TerminalFontSize: 14,
		McpIdleTimeoutMinutes: 10, McpMaxSessions: 8, ThemePreference: "system",
		AgentBaseURL: Defaults.AgentBaseURL, AgentModel: Defaults.AgentModel,
		AgentProviders:         []AgentProvider{synthesiseLegacyProvider(Defaults.AgentBaseURL, Defaults.AgentModel)},
		AgentDefaultProviderID: LegacyProviderID, AgentDefaultModel: Defaults.AgentModel,
		AgentContextWindow:      Defaults.AgentContextWindow,
		AgentThinkingStrength:   Defaults.AgentThinkingStrength,
		AgentContextCompression: Defaults.AgentContextCompression,
		PermissionPolicy:        Defaults.PermissionPolicy, McpPermissionMode: Defaults.McpPermissionMode}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v (TS normalize* falls back to defaults)", got, want)
	}
}
func TestPermissionPolicyNormalisation(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`{"permissionPolicy": "allow"}`, "allow"},
		{`{"permissionPolicy": "DENY"}`, "deny"},
		{`{"permissionPolicy": "ask"}`, "ask"},
		{`{"permissionPolicy": "always"}`, "ask"},
		{`{"permissionPolicy": 7}`, "ask"},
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
		if got.PermissionPolicy != tc.want {
			t.Fatalf("permissionPolicy from %s = %q, want %q", tc.raw, got.PermissionPolicy, tc.want)
		}
	}
	deny := "deny"
	got, err := newStore(t).Set(Patch{PermissionPolicy: &deny})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.PermissionPolicy != "deny" {
		t.Fatalf("Set permissionPolicy = %q", got.PermissionPolicy)
	}
}
func TestMcpPermissionModeNormalisation(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{`{}`, "external"},
		{`{"mcpPermissionMode": "external"}`, "external"},
		{`{"mcpPermissionMode": "LOCAL"}`, "local"},
		{`{"mcpPermissionMode": "local"}`, "local"},
		{`{"mcpPermissionMode": "disabled"}`, "local"},
		{`{"mcpPermissionMode": 7}`, "external"},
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
		if got.McpPermissionMode != tc.want {
			t.Fatalf("mcpPermissionMode from %s = %q, want %q", tc.raw, got.McpPermissionMode, tc.want)
		}
	}
	local := "local"
	got, err := newStore(t).Set(Patch{McpPermissionMode: &local})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.McpPermissionMode != "local" {
		t.Fatalf("Set mcpPermissionMode = %q", got.McpPermissionMode)
	}
}
func TestNumericCoercionMatchesJSNumber(t *testing.T) {
	cases := []struct {
		name string
		raw  string // JSON value written into terminalFontSize
		want int
	}{
		// JS Number() semantics on the persisted value, then round + clamp.
		{"empty string", `""`, 10},            // Number("") = 0 -> clamp min
		{"whitespace string", `"  "`, 10},     // Number("  ") = 0 -> clamp min
		{"true", `true`, 10},                  // Number(true) = 1 -> clamp min
		{"false", `false`, 10},                // Number(false) = 0 -> clamp min
		{"empty array", `[]`, 10},             // Number([]) = 0 -> clamp min
		{"single element array", `[5]`, 10},   // Number([5]) = 5 -> clamp min
		{"hex string", `"0x10"`, 16},          // Number("0x10") = 16
		{"huge number", `1e300`, 24},          // clamp max, must not overflow int
		{"object", `{}`, 14},                  // Number({}) = NaN -> default
		{"multi element array", `[1, 2]`, 14}, // Number([1,2]) = NaN -> default
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			raw := `{"terminalFontSize": ` + tc.raw + `}`
			if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := New(dir).Get()
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			if got.TerminalFontSize != tc.want {
				t.Fatalf("terminalFontSize = %d, want %d (fixture %s)", got.TerminalFontSize, tc.want, tc.raw)
			}
		})
	}
}
func strp(s string) *string   { return &s }
func f64p(f float64) *float64 { return &f }
func isError(err error, out **Error) bool {
	if err == nil {
		return false
	}
	e, ok := err.(*Error)
	if ok {
		*out = e
	}
	return ok
}
