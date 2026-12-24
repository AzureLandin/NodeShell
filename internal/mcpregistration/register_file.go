package mcpregistration

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"

	"nodeshell/internal/atomicfile"
)

var (
	errReadConfig     = errors.New("nodeshell: cannot read the MCP config file")
	errWriteConfig    = errors.New("nodeshell: cannot write the MCP config file")
	errConfigLink     = errors.New("nodeshell: the MCP config symbolic link must resolve to a regular file")
	errConfigConflict = errors.New("nodeshell: the MCP config changed during registration; try again")
)

// atomicWrite is an optional seam for tests that inject a write failure.
var atomicWrite func(path string, data []byte) error

type configSnapshot struct {
	target string
	entry  os.FileInfo // configuration path itself, possibly a symlink
	file   os.FileInfo // resolved target, nil if absent
	data   []byte
}

func snapshotConfig(path string) (configSnapshot, error) {
	entry, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return configSnapshot{}, errReadConfig
		}
		return configSnapshot{target: filepath.Join(dir, filepath.Base(path))}, nil
	}
	if err != nil {
		return configSnapshot{}, errReadConfig
	}
	linked := entry.Mode()&os.ModeSymlink != 0
	if !linked && !entry.Mode().IsRegular() {
		return configSnapshot{}, errReadConfig
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		if linked {
			return configSnapshot{}, errConfigLink
		}
		return configSnapshot{}, errConfigConflict
	}
	before, err := os.Lstat(target)
	if err != nil || !before.Mode().IsRegular() {
		if linked {
			return configSnapshot{}, errConfigLink
		}
		return configSnapshot{}, errConfigConflict
	}
	if !linked && !sameVersion(entry, before) {
		return configSnapshot{}, errConfigConflict
	}
	f, err := os.Open(target)
	if err != nil {
		return configSnapshot{}, errReadConfig
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameVersion(before, opened) {
		return configSnapshot{}, errConfigConflict
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return configSnapshot{}, errReadConfig
	}
	after, err := f.Stat()
	if err != nil || !sameVersion(opened, after) || int64(len(data)) != after.Size() {
		return configSnapshot{}, errConfigConflict
	}
	return configSnapshot{target: target, entry: entry, file: after, data: data}, nil
}

func sameVersion(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (a configSnapshot) matches(b configSnapshot) bool {
	return pathsEqual(a.target, b.target) && sameVersion(a.entry, b.entry) &&
		sameVersion(a.file, b.file) && bytes.Equal(a.data, b.data)
}

func (s *Service) registerOne(t Target, home string, spec LaunchSpec) Result {
	path := configPathFor(home, t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return Result{ID: t, Message: errWriteConfig.Error()}
	}
	for range 3 {
		err := s.registerAttempt(t, path, spec)
		if err == nil {
			return Result{ID: t, OK: true, Message: "Registered in " + path}
		}
		if !errors.Is(err, errConfigConflict) {
			return Result{ID: t, Message: err.Error()}
		}
	}
	return Result{ID: t, Message: errConfigConflict.Error()}
}

func (s *Service) registerAttempt(t Target, path string, spec LaunchSpec) error {
	resolved, err := snapshotConfig(path)
	if err != nil {
		return err
	}
	lock, err := atomicfile.Lock(resolved.target + ".nodeshell.lock")
	if err != nil {
		return errWriteConfig
	}
	defer lock.Close()
	baseline, err := snapshotConfig(path)
	if err != nil || !pathsEqual(resolved.target, baseline.target) {
		return errConfigConflict
	}
	var next string
	switch t {
	case TargetCodex:
		next, err = mergeCodexTOML(string(baseline.data), spec)
	case TargetOpenCode:
		next, err = mergeOpenCodeJSON(string(baseline.data), spec)
	default:
		next, err = mergeMcpServersJSON(string(baseline.data), spec)
	}
	if err != nil {
		return err
	}
	check := func() error {
		if s.beforeCommit != nil {
			s.beforeCommit()
		}
		current, err := snapshotConfig(path)
		if err != nil || !baseline.matches(current) {
			return errConfigConflict
		}
		return nil
	}
	// The sidecar serializes our writers. For clients that ignore it, validate
	// after staging the temp file and as close to the rename as possible.
	if atomicWrite != nil {
		if err := check(); err != nil {
			return err
		}
		err = atomicWrite(baseline.target, []byte(next))
	} else {
		err = atomicfile.WriteChecked(baseline.target, []byte(next), check)
	}
	if err != nil && !errors.Is(err, errConfigConflict) {
		return errWriteConfig
	}
	return err
}
