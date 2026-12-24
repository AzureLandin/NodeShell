// Package mcpregistration registers the native NodeShell MCP server (this
// executable with --mcp) into the four MCP client configs, replacing the
// Electron-era "node .../nodeshell-mcp.mjs" relay entries. It mirrors the
// semantics of src/main/mcp-registration.ts with the launch spec switched
// from "node <script>" to "<exe> --mcp": configs are detected as
// registered/stale/missing, merged without dropping unrelated content, and
// written atomically.
package mcpregistration

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Target identifies one MCP client config (src/shared/types.ts
// McpRegistrationTarget).
type Target string

const (
	TargetCursor     Target = "cursor"
	TargetClaudeCode Target = "claudeCode"
	TargetCodex      Target = "codex"
	TargetOpenCode   Target = "opencode"
)

// LaunchSpec is the native MCP launch contract: the NodeShell executable with
// the --mcp argument. The frontend-facing shapes are built from it
// (mcpServers {command, args}, opencode command array [exe, --mcp], TOML
// command/args).
type LaunchSpec struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// TargetStatus mirrors McpRegistrationTargetStatus in src/shared/types.ts.
// Detail is optional; an empty detail is omitted from the JSON the frontend
// receives.
type TargetStatus struct {
	ID         Target `json:"id"`
	Label      string `json:"label"`
	ConfigPath string `json:"configPath"`
	Registered bool   `json:"registered"`
	Stale      bool   `json:"stale"`
	Detail     string `json:"detail,omitempty"`
}

// Result mirrors McpRegistrationResult in src/shared/types.ts.
type Result struct {
	ID      Target `json:"id"`
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// Sentinel errors the App layer can errors.Is against. Their messages are
// generic: absolute home/config paths never cross the IPC boundary.
var (
	ErrResolveExecutable = errors.New("nodeshell: cannot resolve the NodeShell executable")
	ErrResolveHome       = errors.New("nodeshell: cannot resolve the user home directory")
	ErrInvalidConfig     = errors.New("nodeshell: MCP config is invalid")
)

// targetMeta pairs a target with its display label.
type targetMeta struct {
	id    Target
	label string
}

// uiOrder mirrors TARGET_META in mcp-registration.ts: the Settings modal
// renders statuses and register('all') writes in this order.
var uiOrder = []targetMeta{
	{id: TargetOpenCode, label: "OpenCode"},
	{id: TargetClaudeCode, label: "Claude Code"},
	{id: TargetCodex, label: "Codex"},
	{id: TargetCursor, label: "Cursor"},
}

// configPathFor returns the config path for target under home (mirrors
// configPathForTarget in mcp-registration.ts). An unknown target yields "".
func configPathFor(home string, t Target) string {
	switch t {
	case TargetCursor:
		return filepath.Join(home, ".cursor", "mcp.json")
	case TargetClaudeCode:
		return filepath.Join(home, ".claude.json")
	case TargetCodex:
		return filepath.Join(home, ".codex", "config.toml")
	case TargetOpenCode:
		return filepath.Join(home, ".config", "opencode", "opencode.json")
	}
	return ""
}

// Normalize separators everywhere, but only fold case on Windows.
func normalizePathForCompare(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		abs = filepath.Clean(p)
	}
	abs = filepath.ToSlash(filepath.Clean(abs))
	if runtime.GOOS == "windows" {
		abs = strings.ToLower(abs)
	}
	return abs
}

func pathsEqual(a, b string) bool {
	return normalizePathForCompare(a) == normalizePathForCompare(b)
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// stringArgs converts a decoded []any of strings into []string.
func stringArgs(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		s, ok := e.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// detectMcpServers inspects the mcpServers.nodeshell entry (cursor/claude).
// Registered requires the command path to equal the native executable AND
// args to carry --mcp; any other nodeshell entry is stale (including the old
// node/node.exe/bun relay and command-array forms).
func detectMcpServers(entry map[string]any, spec LaunchSpec) (registered, stale bool) {
	cmd, _ := entry["command"].(string)
	args, _ := stringArgs(entry["args"])
	if pathsEqual(cmd, spec.Command) && containsArg(args, "--mcp") {
		return true, false
	}
	return false, true
}

// detectOpenCode inspects the mcp.nodeshell entry. Registered requires the
// first command element to equal the native executable and the command array
// to carry --mcp.
func detectOpenCode(entry map[string]any, spec LaunchSpec) (registered, stale bool) {
	cmd, _ := entry["command"].([]any)
	args := make([]string, 0, len(cmd))
	for _, c := range cmd {
		if s, ok := c.(string); ok {
			args = append(args, s)
		}
	}
	first := ""
	if len(cmd) > 0 {
		first, _ = cmd[0].(string)
	}
	if pathsEqual(first, spec.Command) && containsArg(args, "--mcp") {
		return true, false
	}
	return false, true
}

// tomlQuote renders s as a TOML basic string, escaping backslashes, quotes
// and control characters so Windows drive paths round-trip.
func tomlQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// mergeJSON parses existing (empty means a fresh document) and lets apply
// mutate the root, then re-marshals with 2-space indentation. Invalid JSON,
// null and non-object input yield ErrInvalidConfig so the caller never
// overwrites a corrupt config.
func mergeJSON(existing string, apply func(root map[string]any) error) (string, error) {
	root := map[string]any{}
	if strings.TrimSpace(existing) != "" {
		var err error
		root, err = parseJSONObject(existing)
		if err != nil {
			return "", err
		}
	}
	if err := apply(root); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

func jsonServer(root map[string]any, group string, create bool) (map[string]any, error) {
	for _, key := range []string{group, "nodeshell"} {
		value, exists := root[key]
		if !exists {
			if !create {
				return nil, nil
			}
			value = map[string]any{}
			root[key] = value
		}
		next, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: %s must be an object", ErrInvalidConfig, key)
		}
		root = next
	}
	return root, nil
}

// mergeMcpServersJSON merges the native spec into the cursor/claude
// mcpServers object, preserving every other server and root field.
func mergeMcpServersJSON(existing string, spec LaunchSpec) (string, error) {
	return mergeJSON(existing, func(root map[string]any) error {
		entry, err := jsonServer(root, "mcpServers", true)
		if err != nil {
			return err
		}
		entry["command"], entry["args"] = spec.Command, spec.Args
		return nil
	})
}

// mergeOpenCodeJSON merges the native spec into the opencode mcp object,
// preserving root fields ($schema included unless absent) and other servers.
func mergeOpenCodeJSON(existing string, spec LaunchSpec) (string, error) {
	return mergeJSON(existing, func(root map[string]any) error {
		entry, err := jsonServer(root, "mcp", true)
		if err != nil {
			return err
		}
		entry["type"], entry["enabled"] = "local", true
		entry["command"] = append([]string{spec.Command}, spec.Args...)
		if _, has := root["$schema"]; !has {
			root["$schema"] = "https://opencode.ai/config.json"
		}
		return nil
	})
}

// renderCodexBlock renders the [mcp_servers.nodeshell] block with the file's
// line ending.
func renderCodexBlock(spec LaunchSpec, eol string) string {
	return "[mcp_servers.nodeshell]" + eol +
		"command = " + tomlQuote(spec.Command) + eol +
		"args = " + tomlArgs(spec.Args) + eol
}

func tomlArgs(values []string) string {
	args := make([]string, len(values))
	for i, a := range values {
		args[i] = tomlQuote(a)
	}
	return "[" + strings.Join(args, ", ") + "]"
}

// detectEOL picks the file's dominant line ending so appended/replaced blocks
// match the rest of the document.
func detectEOL(text string) string {
	if strings.Contains(text, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

// ManualSnippets holds paste-ready configs for other MCP clients. Each string
// has no trailing newline (TS parity with the original clipboard snippet).
type ManualSnippets struct {
	Standard string `json:"standard"`
	VSCode   string `json:"vscode"`
	OpenCode string `json:"opencode"`
	Codex    string `json:"codex"`
}

// ManualConfig is the other-client kit: the native launch spec plus one
// snippet per paste format. The four one-click targets stay separate.
type ManualConfig struct {
	Command  string         `json:"command"`
	Args     []string       `json:"args"`
	Snippets ManualSnippets `json:"snippets"`
}

type stdioSnippetServer struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type vscodeSnippetServer struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

type openCodeSnippetServer struct {
	Type    string   `json:"type"`
	Command []string `json:"command"`
	Enabled bool     `json:"enabled"`
}

func marshalSnippet(v any) string {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ""
	}
	return string(out)
}

// clipboardSnippet mirrors buildClipboardSnippet: a copy-paste mcpServers
// JSON for manual configuration, without a trailing newline (TS parity).
func clipboardSnippet(spec LaunchSpec) string {
	return snippetStandard(spec)
}

func snippetStandard(spec LaunchSpec) string {
	return marshalSnippet(struct {
		McpServers map[string]stdioSnippetServer `json:"mcpServers"`
	}{
		McpServers: map[string]stdioSnippetServer{
			"nodeshell": {Command: spec.Command, Args: spec.Args},
		},
	})
}

func snippetVSCode(spec LaunchSpec) string {
	return marshalSnippet(struct {
		Servers map[string]vscodeSnippetServer `json:"servers"`
	}{
		Servers: map[string]vscodeSnippetServer{
			"nodeshell": {Type: "stdio", Command: spec.Command, Args: spec.Args},
		},
	})
}

func snippetOpenCode(spec LaunchSpec) string {
	command := append([]string{spec.Command}, spec.Args...)
	return marshalSnippet(struct {
		Mcp map[string]openCodeSnippetServer `json:"mcp"`
	}{
		Mcp: map[string]openCodeSnippetServer{
			"nodeshell": {Type: "local", Command: command, Enabled: true},
		},
	})
}

func snippetCodex(spec LaunchSpec) string {
	return strings.TrimRight(renderCodexBlock(spec, "\n"), "\n")
}

func manualConfig(spec LaunchSpec) ManualConfig {
	return ManualConfig{
		Command: spec.Command,
		Args:    append([]string{}, spec.Args...),
		Snippets: ManualSnippets{
			Standard: snippetStandard(spec),
			VSCode:   snippetVSCode(spec),
			OpenCode: snippetOpenCode(spec),
			Codex:    snippetCodex(spec),
		},
	}
}

// Service registers the native MCP launcher into client configs. It is
// stateless; the executable and home seams default to os.Executable /
// os.UserHomeDir and are injectable for tests.
type Service struct {
	execPath     func() (string, error)
	homeDir      func() (string, error)
	beforeCommit func() // test seam for a writer that does not use our lock
}

// New returns a Service resolving the executable and home from the OS.
func New() *Service {
	return &Service{execPath: os.Executable, homeDir: os.UserHomeDir}
}

// NewWithSeams returns a Service pinned to the given executable and home
// resolvers (test injection).
func NewWithSeams(execPath, homeDir func() (string, error)) *Service {
	return &Service{execPath: execPath, homeDir: homeDir}
}

func (s *Service) launchSpec() (LaunchSpec, error) {
	exe, err := s.execPath()
	if err != nil {
		return LaunchSpec{}, ErrResolveExecutable
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		return LaunchSpec{}, ErrResolveExecutable
	}
	return LaunchSpec{Command: abs, Args: []string{"--mcp"}}, nil
}

func (s *Service) home() (string, error) {
	home, err := s.homeDir()
	if err != nil {
		return "", ErrResolveHome
	}
	return home, nil
}

// Status returns the registration state of every target in UI order. Read and
// parse failures surface as per-target details (TS parity) — the call itself
// only fails to resolve the executable/home, which also becomes a detail.
func (s *Service) Status() []TargetStatus {
	spec, specErr := s.launchSpec()
	home, homeErr := s.home()
	out := make([]TargetStatus, 0, len(uiOrder))
	for _, meta := range uiOrder {
		st := TargetStatus{ID: meta.id, Label: meta.label}
		switch {
		case homeErr != nil:
			st.Detail = ErrResolveHome.Error()
		case specErr != nil:
			st.Detail = specErr.Error()
		default:
			st.ConfigPath = configPathFor(home, meta.id)
			st.Registered, st.Stale, st.Detail = s.detect(meta.id, st.ConfigPath, spec)
		}
		out = append(out, st)
	}
	return out
}

// detect reads one target's config and classifies it against the native spec.
func (s *Service) detect(t Target, path string, spec LaunchSpec) (registered, stale bool, detail string) {
	text, err := readTextIfExists(path)
	if err != nil {
		return false, false, err.Error()
	}
	if text == "" {
		return false, false, ""
	}
	switch t {
	case TargetCodex:
		registered, stale, err = detectCodex(text, spec)
		if err != nil {
			return false, false, err.Error()
		}
		return registered, stale, ""
	default:
		root, err := parseJSONObject(text)
		if err != nil {
			return false, false, err.Error()
		}
		group := "mcpServers"
		if t == TargetOpenCode {
			group = "mcp"
		}
		entry, err := jsonServer(root, group, false)
		if err != nil {
			return false, false, err.Error()
		}
		if entry == nil {
			return false, false, ""
		}
		if t == TargetOpenCode {
			registered, stale = detectOpenCode(entry, spec)
		} else {
			registered, stale = detectMcpServers(entry, spec)
		}
		return registered, stale, ""
	}
}

// Register writes the native spec into target ("all" for every client in UI
// order) and returns one Result per target. Targets are merged and written
// independently: a failure surfaces in its Result without rolling back the
// targets already written (TS parity). The call errors only when the
// executable or home cannot be resolved.
func (s *Service) Register(target string) ([]Result, error) {
	spec, err := s.launchSpec()
	if err != nil {
		return nil, err
	}
	home, err := s.home()
	if err != nil {
		return nil, err
	}
	if target == "all" {
		results := make([]Result, 0, len(uiOrder))
		for _, meta := range uiOrder {
			results = append(results, s.registerOne(meta.id, home, spec))
		}
		return results, nil
	}
	t := Target(target)
	if configPathFor(home, t) == "" {
		return []Result{{ID: t, OK: false, Message: "nodeshell: unknown MCP registration target"}}, nil
	}
	return []Result{s.registerOne(t, home, spec)}, nil
}

// ClipboardSnippet returns a JSON mcpServers block for manual configuration,
// built from the native spec (exe + --mcp). Equivalent to ManualConfig's
// standard snippet.
func (s *Service) ClipboardSnippet() (string, error) {
	spec, err := s.launchSpec()
	if err != nil {
		return "", err
	}
	return clipboardSnippet(spec), nil
}

// ManualConfig returns the native launch spec and paste-ready snippets for
// other MCP clients (standard mcpServers JSON, VS Code servers, OpenCode,
// Codex TOML).
func (s *Service) ManualConfig() (ManualConfig, error) {
	spec, err := s.launchSpec()
	if err != nil {
		return ManualConfig{}, err
	}
	return manualConfig(spec), nil
}

// readTextIfExists treats an absent config as empty, but not a broken symlink.
func readTextIfExists(path string) (string, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errReadConfig
	}
	snapshot, err := snapshotConfig(path)
	return string(snapshot.data), err
}

// parseJSONObject parses a JSON object, rejecting invalid JSON and null.
func parseJSONObject(text string) (map[string]any, error) {
	var root map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil || root == nil {
		return nil, ErrInvalidConfig
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, ErrInvalidConfig
	}
	return root, nil
}
