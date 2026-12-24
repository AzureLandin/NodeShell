// Package knownhosts persists verified host key fingerprints in
// known_hosts.json as a host:port -> fingerprint map, compatible with the
// Electron build.
package knownhosts

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"nodeshell/internal/apperror"
	"nodeshell/internal/atomicfile"
)

// ErrNotLoaded is returned by the synchronous check when the cache has not
// been loaded yet (the async Check auto-loads, mirroring the TS store).
var ErrNotLoaded = errors.New("KnownHosts cache not loaded; call load() first")

// Error carries the stable config error code the frontend maps onto
// AppError.code (CONFIG_READ_FAILED, CONFIG_WRITE_FAILED). Messages are
// generic — a filesystem path is never surfaced to the frontend.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// ErrorCode lets apperror.Format carry the stable code across IPC.
func (e *Error) ErrorCode() string { return e.Code }

// CheckResult mirrors the TS HostKeyCheck union: status is one of
// "unknown", "ok" or "changed"; Previous is only set for "changed".
type CheckResult struct {
	Status   string `json:"status"`
	Previous string `json:"previous,omitempty"`
}

// Store keeps a fingerprint per "host:port" key.
type Store struct {
	mu     sync.Mutex
	path   string
	cache  map[string]string // nil until Load
	disk   [sha256.Size]byte
	writer func(path string, v any) error
}

// New returns a Store backed by <dir>/known_hosts.json.
func New(dir string) *Store {
	return &Store{path: filepath.Join(dir, "known_hosts.json")}
}

// write persists v atomically through the package-internal writer seam
// using the already encoded JSON when there is no test writer.
func (s *Store) write(v any, encoded []byte) error {
	if s.writer != nil {
		return s.writer(s.path, v)
	}
	return atomicfile.Write(s.path, encoded)
}

// Load reads the store into memory (call once at process start).
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := s.read()
	if err != nil {
		return err
	}
	return s.refreshLocked(raw)
}

// Check returns a verdict after checking for changes made by other processes.
func (s *Store) Check(host string, port int, fingerprint string) (CheckResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := s.read()
	if err != nil {
		return CheckResult{}, err
	}
	if s.cache == nil || s.disk != fileDigest(raw) {
		lock, err := atomicfile.LockExisting(s.path + ".lock")
		switch {
		case err == nil:
			defer lock.Close()
			raw, err = s.read()
			if err != nil {
				return CheckResult{}, err
			}
		case errors.Is(err, os.ErrNotExist), errors.Is(err, os.ErrPermission):
			// A standalone or read-only store can use the atomic snapshot
			// from the initial read without creating a sidecar or writing.
		default:
			return CheckResult{}, &Error{Code: apperror.ConfigReadFailed, Message: "Failed to read known hosts"}
		}
		if err := s.refreshLocked(raw); err != nil {
			return CheckResult{}, err
		}
	}
	return s.checkLocked(host, port, fingerprint), nil
}

func (s *Store) refreshLocked(raw []byte) error {
	digest := fileDigest(raw)
	if s.cache != nil && s.disk == digest {
		return nil
	}
	cache, err := parse(raw)
	if err != nil {
		return err
	}
	s.cache, s.disk = cache, digest
	return nil
}

// CheckSync returns the verdict from memory without touching disk; it fails
// when the cache is not loaded (the TS checkSync throws in that case).
func (s *Store) CheckSync(host string, port int, fingerprint string) (CheckResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cache == nil {
		return CheckResult{}, ErrNotLoaded
	}
	return s.checkLocked(host, port, fingerprint), nil
}

// Remember records the fingerprint for host:port and persists the store.
// Copy-on-write: the cache is replaced only after the write succeeds, so a
// failed write never leaves a trusted-in-memory, absent-on-disk fingerprint.
func (s *Store) Remember(host string, port int, fingerprint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeErr := &Error{Code: apperror.ConfigWriteFailed, Message: "Failed to write known hosts"}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return writeErr
	}
	lock, err := atomicfile.Lock(s.path + ".lock")
	if err != nil {
		return writeErr
	}
	defer lock.Close()

	raw, err := s.read()
	if err != nil {
		return err
	}
	next, err := parse(raw)
	if err != nil {
		return err
	}
	next[fmt.Sprintf("%s:%d", host, port)] = fingerprint
	encoded, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return writeErr
	}
	if err := s.write(next, encoded); err != nil {
		return writeErr
	}
	s.cache, s.disk = next, fileDigest(encoded)
	return nil
}

func (s *Store) checkLocked(host string, port int, fingerprint string) CheckResult {
	previous, ok := s.cache[fmt.Sprintf("%s:%d", host, port)]
	if !ok {
		return CheckResult{Status: "unknown"}
	}
	if previous == fingerprint {
		return CheckResult{Status: "ok"}
	}
	return CheckResult{Status: "changed", Previous: previous}
}

func (s *Store) read() ([]byte, error) {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, &Error{Code: apperror.ConfigReadFailed, Message: "Failed to read known hosts"}
	}
	return raw, nil
}

func fileDigest(raw []byte) [sha256.Size]byte {
	if raw == nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(raw)
}

func parse(raw []byte) (map[string]string, error) {
	file := map[string]string{}
	if raw == nil {
		return file, nil
	}
	corrupt := &Error{Code: apperror.ConfigReadFailed, Message: "Known hosts file is corrupt"}
	var entries map[string]*string
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, corrupt
	}
	for host, fingerprint := range entries {
		if fingerprint == nil {
			return nil, corrupt
		}
		file[host] = *fingerprint
	}
	return file, nil
}
