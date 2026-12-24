package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestGetFromFullFixture(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(fullFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	want := AppSettings{Language: "en", TerminalFontFamily: "Cascadia Code", TerminalFontSize: 16,
		McpIdleTimeoutMinutes: 30, McpMaxSessions: 4, ThemePreference: "light",
		AgentBaseURL: "https://api.deepseek.com/v1", AgentModel: "deepseek-chat",
		AgentProviders: []AgentProvider{{
			ID: LegacyProviderID, Name: LegacyProviderName,
			BaseURL: "https://api.deepseek.com/v1", Models: []string{"deepseek-chat"},
		}},
		AgentDefaultProviderID: LegacyProviderID, AgentDefaultModel: "deepseek-chat",
		AgentContextWindow:      Defaults.AgentContextWindow,
		AgentThinkingStrength:   Defaults.AgentThinkingStrength,
		AgentContextCompression: Defaults.AgentContextCompression,
		PermissionPolicy:        Defaults.PermissionPolicy, McpPermissionMode: Defaults.McpPermissionMode}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
func TestPartialFixtureFillsDefaults(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"language": "en"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Language != "en" || got.TerminalFontFamily != "Hack" || got.TerminalFontSize != 14 ||
		got.McpIdleTimeoutMinutes != 10 || got.McpMaxSessions != 8 || got.ThemePreference != "system" ||
		got.PermissionPolicy != "ask" || got.McpPermissionMode != "external" {
		t.Fatalf("partial merge mismatch: %+v", got)
	}
	if len(got.AgentProviders) != 1 || got.AgentProviders[0].ID != LegacyProviderID {
		t.Fatalf("old file without agentProviders must synthesise a legacy provider: %+v", got.AgentProviders)
	}
}
func TestClampsValues(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"language": "zh", "terminalFontFamily": "  ", "terminalFontSize": 8, "mcpIdleTimeoutMinutes": 0, "mcpMaxSessions": 99}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := New(dir)
	got, err := store.Get()
	if err != nil {
		t.Fatal(err)
	}
	want := AppSettings{Language: "zh", TerminalFontFamily: "Hack", TerminalFontSize: 10,
		McpIdleTimeoutMinutes: 1, McpMaxSessions: 32, ThemePreference: "system",
		AgentBaseURL: Defaults.AgentBaseURL, AgentModel: Defaults.AgentModel,
		AgentProviders:         []AgentProvider{synthesiseLegacyProvider(Defaults.AgentBaseURL, Defaults.AgentModel)},
		AgentDefaultProviderID: LegacyProviderID, AgentDefaultModel: Defaults.AgentModel,
		AgentContextWindow:      Defaults.AgentContextWindow,
		AgentThinkingStrength:   Defaults.AgentThinkingStrength,
		AgentContextCompression: Defaults.AgentContextCompression,
		PermissionPolicy:        Defaults.PermissionPolicy, McpPermissionMode: Defaults.McpPermissionMode}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("clamp mismatch: got %+v want %+v", got, want)
	}
	after, err := store.Set(Patch{TerminalFontSize: f64p(99), McpIdleTimeoutMinutes: f64p(200)})
	if err != nil {
		t.Fatal(err)
	}
	if after.TerminalFontSize != 24 || after.McpIdleTimeoutMinutes != 120 {
		t.Fatalf("set clamp mismatch: %+v", after)
	}
}
func TestSetMergesAndPersists(t *testing.T) {
	store := newStore(t)
	got, err := store.Set(Patch{Language: strp("en"), TerminalFontSize: f64p(16)})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got.Language != "en" || got.TerminalFontSize != 16 || got.ThemePreference != "system" {
		t.Fatalf("set result mismatch: %+v", got)
	}
	raw, err := os.ReadFile(filepath.Join(store.dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("persisted JSON invalid: %v (%q)", err, raw)
	}
	if file["language"] != "en" || file["terminalFontFamily"] != "Hack" || file["mcpMaxSessions"] != float64(8) {
		t.Fatalf("persisted mismatch: %v", file)
	}
}
func TestCorruptFileReadErrorWithoutOverwrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(dir).Get()
	var e *Error
	if !isError(err, &e) || e.Code != "CONFIG_READ_FAILED" {
		t.Fatalf("error = %v, want CONFIG_READ_FAILED", err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != "{not-json" {
		t.Fatalf("corrupt file was overwritten: %q", raw)
	}
}
func TestUnknownFieldsIgnored(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"language": "en", "futureSetting": {"a": 1}, "mcpIdleTimeoutMinutes": 12}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("Get with unknown fields: %v", err)
	}
	if got.Language != "en" || got.McpIdleTimeoutMinutes != 12 {
		t.Fatalf("mismatch: %+v", got)
	}
}
func TestNullShapeIsCorruptArrayYieldsDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(path, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(dir).Get(); err == nil {
		t.Fatal("null file must be CONFIG_READ_FAILED (TS: !parsed)")
	}
	if err := os.WriteFile(path, []byte(`[{"language": "en"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := New(dir).Get()
	if err != nil {
		t.Fatalf("array file: %v", err)
	}
	if !reflect.DeepEqual(got, Defaults) {
		t.Fatalf("array file should normalize to defaults (TS typeof check), got %+v", got)
	}
}
func TestConcurrentSetGetNoRaceOrWriteFailures(t *testing.T) {
	dir := t.TempDir()
	store := New(dir)
	const writers, readers, iters = 4, 4, 20
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				lang := "zh"
				if (n+j)%2 == 0 {
					lang = "en"
				}
				if _, err := store.Set(Patch{Language: &lang}); err != nil {
					t.Errorf("Set: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				if _, err := store.Get(); err != nil {
					t.Errorf("Get: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	raw, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("final settings file corrupt after concurrent Set/Get: %v (%q)", err, raw)
	}
	if file["language"] != "zh" && file["language"] != "en" {
		t.Fatalf("final language = %v, want zh or en", file["language"])
	}
}
func TestConfigErrorsDoNotLeakLocalPath(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Store{dir: dir, path: path}
	var e *Error
	_, err := s.Get()
	if !isError(err, &e) || e.Code != "CONFIG_READ_FAILED" {
		t.Fatalf("read error = %v, want CONFIG_READ_FAILED", err)
	}
	if e.Message != "Failed to read settings" || strings.Contains(e.Message, dir) || strings.Contains(e.Message, "settings.json") {
		t.Fatalf("read error leaked a path or changed the message: %q", e.Message)
	}

	err = s.write(AppSettings{})
	if !isError(err, &e) || e.Code != "CONFIG_WRITE_FAILED" {
		t.Fatalf("write error = %v, want CONFIG_WRITE_FAILED", err)
	}
	if e.Message != "Failed to write settings" || strings.Contains(e.Message, dir) || strings.Contains(e.Message, "settings.json") {
		t.Fatalf("write error leaked a path or changed the message: %q", e.Message)
	}
}
