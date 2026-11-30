package agentconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"nodeshell/internal/agent"
	"nodeshell/internal/credentials"
	"nodeshell/internal/settings"
)

type spyKeyring struct {
	mu       sync.Mutex
	values   map[string]string
	getCount map[string]int
	maxValue int
	getErr   error
}

func newSpyKeyring() *spyKeyring {
	return &spyKeyring{
		values:   map[string]string{},
		getCount: map[string]int{},
	}
}

func (f *spyKeyring) key(service, account string) string { return service + ":" + account }

func (f *spyKeyring) Set(service, account, value string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.maxValue > 0 && len(value) > f.maxValue {
		return credentials.ErrTooLarge
	}
	f.values[f.key(service, account)] = value
	return nil
}

func (f *spyKeyring) Get(service, account string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.key(service, account)
	f.getCount[k]++
	if f.getErr != nil {
		return "", f.getErr
	}
	v, ok := f.values[k]
	if !ok {
		return "", credentials.ErrNotFound
	}
	return v, nil
}

func (f *spyKeyring) Delete(service, account string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := f.key(service, account)
	if _, ok := f.values[k]; !ok {
		return credentials.ErrNotFound
	}
	delete(f.values, k)
	return nil
}

func (f *spyKeyring) Available() bool { return true }

func (f *spyKeyring) getsFor(account string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCount[f.key(credentials.ServiceName, account)]
}

func (f *spyKeyring) snapshot() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]string, len(f.values))
	for k, v := range f.values {
		out[k] = v
	}
	return out
}

func newTestService(t *testing.T) (*Service, *spyKeyring, string) {
	t.Helper()
	dir := t.TempDir()
	keys := newSpyKeyring()
	return New(settings.New(dir), keys), keys, dir
}

func TestStatusFreshAndDefaultModelFallback(t *testing.T) {
	svc, _, _ := newTestService(t)

	got, err := svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.Configured || len(got.Providers) != 0 {
		t.Fatalf("fresh status = %+v, want empty unconfigured", got)
	}

	p1, err := svc.UpsertProvider(ProviderInput{
		Name: "P1", BaseURL: "https://p1.test/v1", Models: []string{"m1"},
	})
	if err != nil {
		t.Fatalf("UpsertProvider p1: %v", err)
	}
	p2, err := svc.UpsertProvider(ProviderInput{
		Name: "P2", BaseURL: "https://p2.test/v1", Models: []string{"m2"},
	})
	if err != nil {
		t.Fatalf("UpsertProvider p2: %v", err)
	}
	id1 := p1.Providers[0].ID
	id2 := p2.Providers[1].ID

	// No keys yet: default falls back to first provider/model.
	if p2.DefaultProviderID != id1 || p2.DefaultModel != "m1" {
		t.Fatalf("default without keys = (%q, %q), want (%q, m1)", p2.DefaultProviderID, p2.DefaultModel, id1)
	}

	// Set key on p2 and remove p1 -> fallback picks configured p2.
	if _, err := svc.SetProviderKey(id2, "sk-p2"); err != nil {
		t.Fatalf("SetProviderKey: %v", err)
	}
	afterDel, err := svc.DeleteProvider(id1)
	if err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	if afterDel.DefaultProviderID != id2 || afterDel.DefaultModel != "m2" {
		t.Fatalf("default after delete = (%q, %q), want (%q, m2)", afterDel.DefaultProviderID, afterDel.DefaultModel, id2)
	}
}

func TestUpsertMaxProviderLimit(t *testing.T) {
	svc, _, _ := newTestService(t)
	for i := 0; i < settings.AgentProviderMax; i++ {
		if _, err := svc.UpsertProvider(ProviderInput{
			Name:    fmt.Sprintf("P%d", i),
			BaseURL: "https://x.test/v1",
			Models:  []string{"m"},
		}); err != nil {
			t.Fatalf("UpsertProvider #%d: %v", i, err)
		}
	}
	if _, err := svc.UpsertProvider(ProviderInput{
		Name: "Overflow", BaseURL: "https://x.test/v1", Models: []string{"m"},
	}); err == nil {
		t.Fatal("exceeding AgentProviderMax must fail")
	}
}

func TestLegacyMigrationRunsOnceOnly(t *testing.T) {
	svc, keys, dir := newTestService(t)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(
		`{"agentBaseUrl":"https://api.deepseek.com/v1","agentModel":"deepseek-chat"}`,
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := keys.Set(credentials.ServiceName, KeyAccount, "sk-legacy"); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !got.Configured || len(got.Providers) != 1 || got.Providers[0].ID != settings.LegacyProviderID {
		t.Fatalf("unexpected migrated status: %+v", got)
	}
	firstCount := keys.getsFor(KeyAccount)
	if firstCount != 1 {
		t.Fatalf("legacy key lookup count = %d, want 1", firstCount)
	}

	// Subsequent Status and ConfigFor calls must not touch the legacy keyring account again.
	for i := 0; i < 3; i++ {
		if _, err := svc.Status(); err != nil {
			t.Fatalf("Status #%d: %v", i, err)
		}
		cfg, err := svc.ConfigFor(settings.LegacyProviderID, "deepseek-chat")
		if err != nil {
			t.Fatalf("ConfigFor #%d: %v", i, err)
		}
		if cfg.APIKey != "sk-legacy" {
			t.Fatalf("ConfigFor APIKey = %q, want sk-legacy", cfg.APIKey)
		}
	}
	if gotCount := keys.getsFor(KeyAccount); gotCount != firstCount {
		t.Fatalf("legacy key lookup count grew from %d to %d", firstCount, gotCount)
	}
}

// Regression: when settings already list non-legacy providers, the old
// unprefixed key has no reachable destination. Migrating it into
// agent-api-key:legacy would orphan the secret, so the stale account must be
// deleted instead.
func TestMigrationWithExistingProvidersDropsStaleLegacyKey(t *testing.T) {
	svc, keys, dir := newTestService(t)
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(
		`{"agentProviders":[{"id":"p1","name":"P1","baseUrl":"https://p1.test/v1","models":["m1"]}]}`,
	), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := keys.Set(credentials.ServiceName, KeyAccount, "sk-stale-legacy"); err != nil {
		t.Fatal(err)
	}

	st, err := svc.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.Providers) != 1 || st.Providers[0].ID != "p1" {
		t.Fatalf("providers = %+v, want only p1", st.Providers)
	}
	snap := keys.snapshot()
	if got, ok := snap[credentials.ServiceName+":"+KeyAccountFor(settings.LegacyProviderID)]; ok {
		t.Fatalf("orphaned agent-api-key:legacy entry left behind: %q", got)
	}
	if _, ok := snap[credentials.ServiceName+":"+KeyAccount]; ok {
		t.Fatal("stale unprefixed KeyAccount was not removed")
	}
}

func TestConcurrentUpsertAndDeleteUnderRace(t *testing.T) {
	svc, _, _ := newTestService(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			st, err := svc.UpsertProvider(ProviderInput{
				Name:    fmt.Sprintf("P-%d", idx),
				BaseURL: "https://x.test/v1",
				Models:  []string{"m"},
			})
			if err != nil {
				return
			}
			for _, p := range st.Providers {
				if p.Name == fmt.Sprintf("P-%d", idx) {
					_, _ = svc.SetProviderKey(p.ID, "sk-test")
					_, _ = svc.DeleteProvider(p.ID)
					break
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestDeleteProviderRollsBackKeyringOnSettingsWriteFailure(t *testing.T) {
	svc, keys, dir := newTestService(t)
	st, err := svc.UpsertProvider(ProviderInput{
		Name: "P", BaseURL: "https://x.test/v1", Models: []string{"m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := st.Providers[0].ID
	if _, err := svc.SetProviderKey(id, "sk-keep-me"); err != nil {
		t.Fatal(err)
	}

	// Block atomicfile writes cross-platform: read-only target blocks
	// MoveFileEx on Windows, and read-only dir blocks CreateTemp on POSIX.
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.Chmod(settingsPath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		_ = os.Chmod(settingsPath, 0o600)
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(dir, 0o700)
		_ = os.Chmod(settingsPath, 0o600)
	})

	if _, err := svc.DeleteProvider(id); err == nil {
		t.Fatal("DeleteProvider must fail when settings.json cannot be written")
	}

	// Restore permissions and verify the key was rolled back into the keyring.
	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(settingsPath, 0o600)
	if got := keys.snapshot()[credentials.ServiceName+":"+KeyAccountFor(id)]; got != "sk-keep-me" {
		t.Fatalf("rolled-back key = %q, want sk-keep-me", got)
	}
	cfg, err := svc.ConfigFor(id, "m")
	if err != nil || cfg.APIKey != "sk-keep-me" {
		t.Fatalf("ConfigFor after failed delete = (%+v, %v), want sk-keep-me", cfg, err)
	}
}

func TestLargeAndOversizedKeysWithWindowsCap(t *testing.T) {
	svc, keys, _ := newTestService(t)
	keys.maxValue = 2560 // simulate Windows Credential Manager blob cap

	st, err := svc.UpsertProvider(ProviderInput{
		Name: "P", BaseURL: "https://x.test/v1", Models: []string{"m"},
	})
	if err != nil {
		t.Fatal(err)
	}
	id := st.Providers[0].ID

	// Reject > 4096 bytes.
	if _, err := svc.SetProviderKey(id, strings.Repeat("x", KeyMaxLen+1)); err == nil {
		t.Fatal("expected error for key > 4096 bytes")
	}

	// Keys > 2560 and <= 4096 must round-trip via chunked storage.
	largeKey := strings.Repeat("a", 3500)
	st, err = svc.SetProviderKey(id, largeKey)
	if err != nil {
		t.Fatalf("SetProviderKey(3500): %v", err)
	}
	if !st.Configured || !st.Providers[0].HasKey {
		t.Fatalf("status after large key = %+v, want configured", st)
	}
	cfg, err := svc.ConfigFor(id, "m")
	if err != nil {
		t.Fatalf("ConfigFor(largeKey): %v", err)
	}
	if cfg.APIKey != largeKey {
		t.Fatalf("round-tripped key len = %d, want %d", len(cfg.APIKey), len(largeKey))
	}

	// Clearing a chunked key must remove primary + chunks.
	if _, err := svc.SetProviderKey(id, ""); err != nil {
		t.Fatalf("clear large key: %v", err)
	}
	if len(keys.snapshot()) != 0 {
		t.Fatalf("keyring not empty after clearing chunked key: %v", keys.snapshot())
	}
	if _, err := svc.ConfigFor(id, "m"); !errors.Is(err, agent.ErrNotConfigured) {
		t.Fatalf("ConfigFor after clear = %v, want agent.ErrNotConfigured", err)
	}
}
