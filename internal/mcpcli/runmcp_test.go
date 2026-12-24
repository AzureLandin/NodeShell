package mcpcli

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/credentials"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
)

// nopCredBackend satisfies credentials.Backend without touching the OS
// keyring; the RunMCP smoke test only constructs the store, never reads it.
type nopCredBackend struct{}

func (nopCredBackend) Set(string, string, string) error   { return nil }
func (nopCredBackend) Get(string, string) (string, error) { return "", credentials.ErrNotFound }
func (nopCredBackend) Delete(string, string) error        { return nil }
func (nopCredBackend) Available() bool                    { return true }

// TestRunMCPHandshake drives the production --mcp wiring end to end over
// in-memory streams: data dir, host store, settings policy, session manager,
// SFTP service and reaper, then the stdio handshake (initialize, tools/list,
// tools/call) and a clean EOF shutdown.
func TestRunMCPHandshake(t *testing.T) {
	dir := t.TempDir()
	hostsJSON := `{"hosts":[{"id":"h1","name":"lab","host":"192.0.2.1","port":22,"username":"user","authMethod":"password","credentialsSaved":false}]}`
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(hostsJSON), 0o600); err != nil {
		t.Fatalf("write hosts fixture: %v", err)
	}

	oldDir, oldHome, oldCreds, oldGate := resolveDataDir, userHomeDir, newCredentials, newPermissionGate
	t.Cleanup(func() {
		resolveDataDir, userHomeDir, newCredentials, newPermissionGate = oldDir, oldHome, oldCreds, oldGate
	})
	resolveDataDir = func() (string, error) { return dir, nil }
	userHomeDir = func() (string, error) { return t.TempDir(), nil }
	newCredentials = func() *credentials.Store { return credentials.New(nopCredBackend{}) }
	newPermissionGate = func() permission.Gate { return permission.AllowGate{} }

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"smoke","version":"1"},"capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}`,
	}, "\n") + "\n"

	var out, errOut syncBuffer
	inR, inW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- RunMCP(context.Background(), inR, &out, &errOut) }()
	if _, err := io.WriteString(inW, input); err != nil {
		_ = inW.Close()
		t.Fatalf("write input: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countStdoutJSONLines(out.String()) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunMCP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunMCP did not return after EOF")
	}
	if errOut.String() != "" {
		t.Fatalf("stderr = %q, want clean", errOut.String())
	}
	msgs := decodeLines(t, out.String())
	if len(msgs) != 3 {
		t.Fatalf("responses = %d, want 3 (initialize, tools/list, tools/call)", len(msgs))
	}
	if r := resultOf(t, msgs[0]); r["protocolVersion"] != ProtocolVersion {
		t.Fatalf("initialize protocolVersion = %v", r["protocolVersion"])
	}
	tools := resultOf(t, msgs[1])["tools"].([]any)
	if len(tools) != 14 {
		t.Fatalf("tools count = %d, want 14", len(tools))
	}
	text := toolText(t, resultOf(t, msgs[2]))
	var hosts []map[string]any
	if err := json.Unmarshal([]byte(text), &hosts); err != nil {
		t.Fatalf("list_hosts content is not JSON: %v (%q)", err, text)
	}
	if len(hosts) != 1 || hosts[0]["id"] != "h1" {
		t.Fatalf("hosts = %v", hosts)
	}
}

func TestRunMCPExternalDoesNotConstructNativeGate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	constructed := 0
	oldDir, oldHome, oldCreds, oldGate := resolveDataDir, userHomeDir, newCredentials, newPermissionGate
	t.Cleanup(func() {
		resolveDataDir, userHomeDir, newCredentials, newPermissionGate = oldDir, oldHome, oldCreds, oldGate
	})
	resolveDataDir = func() (string, error) { return dir, nil }
	userHomeDir = func() (string, error) { return t.TempDir(), nil }
	newCredentials = func() *credentials.Store { return credentials.New(nopCredBackend{}) }
	newPermissionGate = func() permission.Gate {
		constructed++
		return permission.AllowGate{}
	}
	runMCPListHosts(t)
	if constructed != 0 {
		t.Fatalf("external mode constructed NativeGate %d times", constructed)
	}
}

func TestRunMCPLocalConstructsNativeGate(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"mcpPermissionMode":"local"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	constructed := 0
	oldDir, oldHome, oldCreds, oldGate := resolveDataDir, userHomeDir, newCredentials, newPermissionGate
	t.Cleanup(func() {
		resolveDataDir, userHomeDir, newCredentials, newPermissionGate = oldDir, oldHome, oldCreds, oldGate
	})
	resolveDataDir = func() (string, error) { return dir, nil }
	userHomeDir = func() (string, error) { return t.TempDir(), nil }
	newCredentials = func() *credentials.Store { return credentials.New(nopCredBackend{}) }
	newPermissionGate = func() permission.Gate {
		constructed++
		return permission.AllowGate{}
	}
	runMCPListHosts(t)
	if constructed != 1 {
		t.Fatalf("local mode constructed NativeGate %d times, want 1", constructed)
	}
}

func runMCPListHosts(t *testing.T) {
	t.Helper()
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"smoke","version":"1"},"capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}`,
	}, "\n") + "\n"
	var out, errOut syncBuffer
	inR, inW := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- RunMCP(context.Background(), inR, &out, &errOut) }()
	if _, err := io.WriteString(inW, input); err != nil {
		_ = inW.Close()
		t.Fatalf("write input: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countStdoutJSONLines(out.String()) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = inW.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunMCP: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunMCP did not return after EOF")
	}
	if errOut.String() != "" {
		t.Fatalf("stderr = %q, want clean", errOut.String())
	}
}

func TestRunMCPSettingsReadFailureRequiresLocalPermission(t *testing.T) {
	for _, state := range []string{"missing", "corrupt", "unreadable"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "hosts.json"), []byte(`{"hosts":[{"id":"h1","name":"lab","host":"192.0.2.1","port":22,"username":"user","authMethod":"password"}]}`), 0o600); err != nil {
				t.Fatal(err)
			}
			settingsPath := filepath.Join(dir, "settings.json")
			switch state {
			case "corrupt":
				if err := os.WriteFile(settingsPath, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unreadable":
				if err := os.Mkdir(settingsPath, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			oldDir, oldHome, oldCreds, oldMgr, oldGate := resolveDataDir, userHomeDir, newCredentials, newSessionManager, newPermissionGate
			t.Cleanup(func() {
				resolveDataDir, userHomeDir, newCredentials, newSessionManager, newPermissionGate = oldDir, oldHome, oldCreds, oldMgr, oldGate
			})
			resolveDataDir = func() (string, error) { return dir, nil }
			userHomeDir = func() (string, error) { return home, nil }
			newCredentials = func() *credentials.Store { return credentials.New(nopCredBackend{}) }
			m := newFakeManager()
			m.execOut = "allowed"
			newSessionManager = func(sessions.Deps) mcpManager { return m }
			constructed, asked := 0, 0
			newPermissionGate = func() permission.Gate {
				constructed++
				return recordingPermGate{fn: func(req permission.Request) permission.Decision {
					asked++
					return permission.DecisionDeny
				}}
			}
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			t.Cleanup(func() { _ = inW.Close(); _ = outR.Close(); _ = outW.Close() })
			var errOut syncBuffer
			ms := &mcpSession{t: t, inW: inW, outR: bufio.NewReader(outR), outW: outW, done: make(chan error, 1)}
			go func() { ms.done <- RunMCP(context.Background(), inR, outW, &errOut) }()
			resultOf(t, ms.send(initializeRequest))
			conn := resultOf(t, ms.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1"}}}`))
			var connect ConnectResult
			if err := json.Unmarshal([]byte(toolText(t, conn)), &connect); err != nil || connect.SessionID == "" {
				t.Fatalf("connect = %v, %v", conn, err)
			}
			result := resultOf(t, ms.send(toolRunRequest(2, connect.SessionID, "echo test")))
			if err := ms.close(); err != nil {
				t.Fatal(err)
			}
			text := toolText(t, result)
			if state == "missing" {
				if constructed != 0 || asked != 0 || errOut.Len() != 0 || result["isError"] == true || text != "allowed" {
					t.Fatalf("missing settings: gate=%d asks=%d stderr=%q result=%v", constructed, asked, errOut.String(), result)
				}
			} else if constructed != 1 || asked != 1 || !strings.Contains(errOut.String(), "using local permissions") || result["isError"] != true || !strings.Contains(text, apperror.PermissionDenied) {
				t.Fatalf("settings failure: gate=%d asks=%d stderr=%q result=%v", constructed, asked, errOut.String(), result)
			}
		})
	}
}
