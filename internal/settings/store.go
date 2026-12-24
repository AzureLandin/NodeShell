package settings

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"unicode"

	"nodeshell/internal/apperror"
	"nodeshell/internal/atomicfile"
)

// Store reads and writes settings.json. Like the TS store it has no cache:
// every Get re-reads disk. Set is a read-modify-write of the file, so a mutex
// serialises Get/Set to prevent concurrent writers from overwriting each other
// or colliding on the atomic rename.
type Store struct {
	dir  string
	path string
	mu   sync.Mutex
}

// New returns a Store backed by <dir>/settings.json.
func New(dir string) *Store {
	return &Store{dir: dir, path: filepath.Join(dir, "settings.json")}
}

// Get returns normalized settings, or the defaults when the file is missing.
func (s *Store) Get() (AppSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.get()
}

// get is Get without locking; Set calls it while already holding the mutex.
func (s *Store) get() (AppSettings, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Defaults, nil
		}
		return AppSettings{}, &Error{Code: apperror.ConfigReadFailed, Message: "Failed to read settings"}
	}
	file, err := parseFile(raw)
	if err != nil {
		return AppSettings{}, err
	}
	return normalizeSettings(file), nil
}

// Set merges patch over the current settings, normalizes, persists and
// returns the resulting settings.
func (s *Store) Set(patch Patch) (AppSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.get()
	if err != nil {
		return AppSettings{}, err
	}
	next := normalizeValues(applyPatch(current, patch))
	if err := s.write(next); err != nil {
		return AppSettings{}, err
	}
	return next, nil
}

func applyStr(dst, src *string) {
	if src != nil {
		*dst = *src
	}
}

func applyFloat(dst, src *float64) {
	if src != nil {
		*dst = *src
	}
}

func applyPatch(current AppSettings, patch Patch) rawValues {
	v := rawValues{
		language:                current.Language,
		terminalFontFamily:      current.TerminalFontFamily,
		terminalFontSize:        float64(current.TerminalFontSize),
		mcpIdleTimeoutMinutes:   float64(current.McpIdleTimeoutMinutes),
		mcpMaxSessions:          float64(current.McpMaxSessions),
		themePreference:         current.ThemePreference,
		agentBaseURL:            current.AgentBaseURL,
		agentModel:              current.AgentModel,
		agentProviders:          current.AgentProviders,
		agentProvidersPresent:   true,
		agentDefaultProviderID:  current.AgentDefaultProviderID,
		agentDefaultModel:       current.AgentDefaultModel,
		agentContextWindow:      float64(current.AgentContextWindow),
		agentThinkingStrength:   current.AgentThinkingStrength,
		agentContextCompression: current.AgentContextCompression,
		permissionPolicy:        current.PermissionPolicy,
		mcpPermissionMode:       current.McpPermissionMode,
	}
	applyStr(&v.language, patch.Language)
	applyStr(&v.terminalFontFamily, patch.TerminalFontFamily)
	applyFloat(&v.terminalFontSize, patch.TerminalFontSize)
	applyFloat(&v.mcpIdleTimeoutMinutes, patch.McpIdleTimeoutMinutes)
	applyFloat(&v.mcpMaxSessions, patch.McpMaxSessions)
	applyStr(&v.themePreference, patch.ThemePreference)
	applyStr(&v.agentBaseURL, patch.AgentBaseURL)
	applyStr(&v.agentModel, patch.AgentModel)
	if patch.AgentProviders != nil {
		v.agentProviders = normalizeProviderList(*patch.AgentProviders)
	}
	applyStr(&v.agentDefaultProviderID, patch.AgentDefaultProviderID)
	applyStr(&v.agentDefaultModel, patch.AgentDefaultModel)
	applyFloat(&v.agentContextWindow, patch.AgentContextWindow)
	applyStr(&v.agentThinkingStrength, patch.AgentThinkingStrength)
	applyStr(&v.agentContextCompression, patch.AgentContextCompression)
	applyStr(&v.permissionPolicy, patch.PermissionPolicy)
	applyStr(&v.mcpPermissionMode, patch.McpPermissionMode)
	return v
}

func (s *Store) write(data AppSettings) error {
	if err := atomicfile.WriteJSON(s.path, data); err != nil {
		return &Error{Code: apperror.ConfigWriteFailed, Message: "Failed to write settings"}
	}
	return nil
}

// parseFile mirrors the TS read: invalid JSON or a non-object top level is
// CONFIG_READ_FAILED; an array passes the TS typeof check and yields defaults.
func parseFile(raw []byte) (fileSettings, error) {
	tok := firstToken(raw)
	if tok == '[' {
		return fileSettings{}, nil
	}
	var file fileSettings
	if tok != '{' || json.Unmarshal(raw, &file) != nil {
		return fileSettings{}, &Error{Code: apperror.ConfigReadFailed, Message: "Settings file is corrupt"}
	}
	file.rawWasObject = true
	return file, nil
}

func firstToken(raw []byte) byte {
	for _, b := range raw {
		if !unicode.IsSpace(rune(b)) {
			return b
		}
	}
	return 0
}
