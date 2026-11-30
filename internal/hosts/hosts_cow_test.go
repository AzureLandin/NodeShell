package hosts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// A snapshot taken before a write must be unaffected by later writes, and a
// later read must observe the new snapshot.
func TestSnapshotIsolationAcrossWrites(t *testing.T) {
	store := newStore(t)
	h1, err := store.Create(HostInput{Name: "a", Host: "h1", Port: 22, Username: "u", AuthMethod: "password"})
	if err != nil {
		t.Fatal(err)
	}
	snap1, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1) != 1 {
		t.Fatalf("snap1 len = %d, want 1", len(snap1))
	}

	h2, err := store.Create(HostInput{Name: "b", Host: "h2", Port: 22, Username: "u", AuthMethod: "password"})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1) != 1 || snap1[0].Id != h1.Id || snap1[0].Name != "a" {
		t.Fatalf("snap1 mutated by later Create: %+v", snap1)
	}
	snap2, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2) != 2 {
		t.Fatalf("snap2 len = %d, want 2", len(snap2))
	}

	if _, err := store.Update(h1.Id, Patch{Name: strp("a2")}); err != nil {
		t.Fatal(err)
	}
	if snap2[0].Name == "a2" && snap2[0].Id == h1.Id || snap1[0].Name != "a" {
		t.Fatalf("old snapshots mutated by Update: snap1=%+v snap2=%+v", snap1, snap2)
	}
	snap3, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]HostConfig{}
	for _, h := range snap3 {
		byID[h.Id] = h
	}
	if byID[h1.Id].Name != "a2" || byID[h2.Id].Name != "b" {
		t.Fatalf("snap3 mismatch: %+v", snap3)
	}

	if err := store.Remove(h2.Id); err != nil {
		t.Fatal(err)
	}
	if len(snap3) != 2 {
		t.Fatalf("snap3 mutated by Remove: %+v", snap3)
	}
	snap4, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap4) != 1 || snap4[0].Id != h1.Id {
		t.Fatalf("snap4 = %+v, want only %s", snap4, h1.Id)
	}

	// Mutating a returned snapshot must not leak into the store.
	snap4[0].Name = "tampered"
	again, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Name != "a2" {
		t.Fatalf("mutation leaked: %+v", again)
	}
}

// Mixed readers and writers (create + update + get) must run race-free and
// every successful write must survive.
func TestConcurrentMixedReadWriteRace(t *testing.T) {
	store := newStore(t)
	const writers, perWriter, readers, iters = 4, 10, 4, 40
	var wg sync.WaitGroup
	errs := make(chan error, writers*perWriter*2+readers*iters*2)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				h, err := store.Create(HostInput{Name: "h", Host: "h", Port: 22, Username: "u", AuthMethod: "password"})
				if err != nil {
					errs <- err
					return
				}
				name := "updated"
				if _, err := store.Update(h.Id, Patch{Name: &name}); err != nil {
					errs <- err
					return
				}
				if _, _, err := store.GetByID(h.Id); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iters; j++ {
				snap, err := store.List()
				if err != nil {
					errs <- err
					return
				}
				// Touch the snapshot to prove it is safely detached.
				for i := range snap {
					snap[i].Name = "reader-mutated"
				}
				if len(snap) > 0 {
					if _, _, err := store.GetByID(snap[0].Id); err != nil {
						errs <- err
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent op: %v", err)
	}
	got, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != writers*perWriter {
		t.Fatalf("List has %d hosts, want %d", len(got), writers*perWriter)
	}
	for _, h := range got {
		if h.Name != "updated" {
			t.Fatalf("host %+v missed its update", h)
		}
	}
}

// Passwords, API keys, and other secrets must never enter the cache, the
// persisted file, or HostInput: credentials live in the OS keyring and
// HostForm keeps password fields default-empty.
func TestNoSecretsInCacheOrInput(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(HostInput{}), reflect.TypeOf(HostConfig{})} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			lower := strings.ToLower(f.Name + " " + f.Tag.Get("json"))
			for _, banned := range []string{"password", "passwd", "apikey", "api_key", "secret", "token"} {
				if strings.Contains(lower, banned) {
					t.Fatalf("%s.%s carries a secret marker %q", typ.Name(), f.Name, banned)
				}
			}
		}
	}
	dir := t.TempDir()
	store := New(dir)
	if _, err := store.Create(HostInput{Name: "lab", Host: "h", Port: 22, Username: "u", AuthMethod: "privateKey", PrivateKeyPath: "/home/u/.ssh/id"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "hosts.json"))
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(raw))
	for _, banned := range []string{"password", "passwd", "apikey", "api_key", "secret", "token"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("persisted hosts.json contains %q: %s", banned, raw)
		}
	}
	var file hostsFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("persisted JSON invalid: %v", err)
	}
}
