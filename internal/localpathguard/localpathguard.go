// Package localpathguard resolves local paths and requires them to stay
// inside the user home directory. Every app entry that touches the local
// filesystem on the user's behalf — private keys, SFTP upload sources,
// download targets — goes through this guard, so the boundary check is
// implemented once and symlink escapes (including a symlinked home
// directory) cannot defeat it. Windows paths compare case-insensitively and
// volume-qualified: a path on another drive is never "inside home".
package localpathguard

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"nodeshell/internal/apperror"
)

// Sentinel failures; callers map them onto their own wording so no message
// here leaks a raw path.
var (
	// ErrPathRequired is returned for empty paths.
	ErrPathRequired = errors.New("local path is required")
	// ErrHomeUnavailable is returned when home is empty, relative or
	// unresolvable — the boundary is never left open.
	ErrHomeUnavailable = errors.New("user home directory is unavailable")
	// ErrOutsideHome is returned when the resolved path escapes home.
	ErrOutsideHome = errors.New("local path must stay inside the user home directory")
	// ErrNotReadable is returned when a path (or a download parent) cannot
	// be resolved on disk.
	ErrNotReadable = errors.New("local path is not readable")
)

// Error carries the stable UNKNOWN code for guard failures across IPC.
type Error struct {
	Code    string
	Message string
	cause   error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

func (e *Error) Unwrap() error { return e.cause }

func guardErr(sentinel error) error {
	return &Error{Code: apperror.Unknown, Message: sentinel.Error(), cause: sentinel}
}

// withinHome reports whether path equals home or lives under it. Windows
// paths are compared case-insensitively (filepath.Clean normalises
// separators but not case); the volume is part of the prefix, so a path on a
// different drive is never considered inside home. Elsewhere comparison is
// case-sensitive, matching the filesystem semantics: a sibling like ".../USER"
// is a distinct directory from ".../user" and never inside it.
func withinHome(path, home string) bool {
	if home == "" {
		return false
	}
	cleanHome := filepath.Clean(home)
	cleanPath := filepath.Clean(path)
	if runtime.GOOS == "windows" {
		cleanHome = strings.ToLower(cleanHome)
		cleanPath = strings.ToLower(cleanPath)
	}
	prefix := strings.TrimSuffix(cleanHome, string(os.PathSeparator)) + string(os.PathSeparator)
	return cleanPath == cleanHome || strings.HasPrefix(cleanPath, prefix)
}

// resolveHome validates and symlink-resolves the home directory. An empty or
// relative home rejects every path (never an open boundary).
func resolveHome(home string) (string, error) {
	if home == "" || !filepath.IsAbs(home) {
		return "", guardErr(ErrHomeUnavailable)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(home))
	if err != nil {
		return "", guardErr(ErrHomeUnavailable)
	}
	return resolved, nil
}

// ResolveExisting resolves path — symlinks included — and requires the
// result to exist and stay inside the symlink-resolved home. It returns the
// resolved absolute path. Use it for paths that must already exist (private
// keys, upload sources).
func ResolveExisting(path, home string) (string, error) {
	if path == "" {
		return "", guardErr(ErrPathRequired)
	}
	homeResolved, err := resolveHome(home)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", guardErr(ErrNotReadable)
	}
	abs = filepath.Clean(abs)
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", guardErr(ErrNotReadable)
	}
	if !withinHome(resolved, homeResolved) {
		return "", guardErr(ErrOutsideHome)
	}
	return resolved, nil
}

// ResolveTarget resolves a path that may not exist yet (a download target):
// the parent directory must exist and resolve inside home, and the final
// leaf is preserved verbatim. When the target already exists — including as
// a symlink — it is resolved fully and must stay inside home, so a download
// can never write through a symlink that escapes the boundary.
func ResolveTarget(path, home string) (string, error) {
	if path == "" {
		return "", guardErr(ErrPathRequired)
	}
	homeResolved, err := resolveHome(home)
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", guardErr(ErrNotReadable)
	}
	abs = filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		if !withinHome(resolved, homeResolved) {
			return "", guardErr(ErrOutsideHome)
		}
		return resolved, nil
	}
	parent := filepath.Dir(abs)
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", guardErr(ErrNotReadable)
	}
	if !withinHome(resolvedParent, homeResolved) {
		return "", guardErr(ErrOutsideHome)
	}
	info, err := os.Stat(resolvedParent)
	if err != nil {
		return "", guardErr(ErrNotReadable)
	}
	if !info.IsDir() {
		return "", guardErr(ErrNotReadable)
	}
	return abs, nil
}

// Boundary pins the canonical home directory. Canonical paths are used only
// as names: every filesystem operation uses the pinned handle. This permits
// absolute input symlinks to in-home paths without asking Root to follow one.
type Boundary struct {
	root *os.Root
	home string
}

func OpenHome(home string) (*Boundary, error) {
	resolved, err := resolveHome(home)
	if err != nil {
		return nil, err
	}
	before, err := os.Lstat(resolved)
	if err != nil || !before.IsDir() {
		return nil, guardErr(ErrHomeUnavailable)
	}
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, guardErr(ErrHomeUnavailable)
	}
	after, err := root.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = root.Close()
		return nil, guardErr(ErrHomeUnavailable)
	}
	return &Boundary{root: root, home: resolved}, nil
}

func (b *Boundary) Close() error { return b.root.Close() }

func (b *Boundary) relative(absolute string) (string, error) {
	if !withinHome(absolute, b.home) {
		return "", guardErr(ErrOutsideHome)
	}
	rel, err := filepath.Rel(b.home, absolute)
	if err != nil || !filepath.IsLocal(rel) {
		return "", guardErr(ErrOutsideHome)
	}
	return rel, nil
}

func (b *Boundary) existing(path string) (string, string, error) {
	if path == "" {
		return "", "", guardErr(ErrPathRequired)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", "", guardErr(ErrNotReadable)
	}
	absolute, err := filepath.Abs(resolved)
	if err != nil {
		return "", "", guardErr(ErrNotReadable)
	}
	rel, err := b.relative(absolute)
	return rel, absolute, err
}

// OpenExisting opens an existing local source and stats the actual handle.
// Callers must require a regular file before reading from it.
func OpenExisting(path, home string) (*os.File, string, os.FileInfo, error) {
	if path == "" {
		return nil, "", nil, guardErr(ErrPathRequired)
	}
	b, err := OpenHome(home)
	if err != nil {
		return nil, "", nil, err
	}
	defer b.Close()
	return b.OpenExisting(path)
}

func (b *Boundary) OpenExisting(path string) (*os.File, string, os.FileInfo, error) {
	rel, absolute, err := b.existing(path)
	if err != nil {
		return nil, "", nil, err
	}
	f, info, err := openSource(b.root, rel)
	return f, absolute, info, err
}

// OpenTree pins a directory for recursive reads and rejects a replacement
// between opening the source and establishing the subtree boundary.
func (b *Boundary) OpenTree(absolute string, expected os.FileInfo) (*os.Root, error) {
	rel, err := b.relative(absolute)
	if err != nil {
		return nil, err
	}
	root, err := b.root.OpenRoot(rel)
	if err != nil {
		return nil, guardErr(ErrNotReadable)
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(expected, info) {
		_ = root.Close()
		return nil, guardErr(ErrNotReadable)
	}
	return root, nil
}

func openSource(root *os.Root, relative string) (*os.File, os.FileInfo, error) {
	f, err := root.OpenFile(relative, os.O_RDONLY|nonblockingRead, 0)
	if err != nil {
		return nil, nil, guardErr(ErrNotReadable)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, guardErr(ErrNotReadable)
	}
	return f, info, nil
}

// OpenTreeFile opens the file collected during traversal. No substituted
// file (including a symlink to a different in-tree file) is streamed.
func OpenTreeFile(root *os.Root, relative string, expected os.FileInfo) (*os.File, os.FileInfo, error) {
	f, info, err := openSource(root, relative)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(expected, info) {
		_ = f.Close()
		return nil, nil, guardErr(ErrNotReadable)
	}
	return f, info, nil
}

// TargetPath canonicalizes a target parent but never follows its final leaf.
// ResolveTarget keeps its existing semantics for callers that only resolve.
func (b *Boundary) TargetPath(path string) (rel, absolute string, err error) {
	if path == "" {
		return "", "", guardErr(ErrPathRequired)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", guardErr(ErrNotReadable)
	}
	// The home directory itself is a valid recursive download destination.
	if filepath.Clean(abs) == b.home {
		return ".", b.home, nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", "", guardErr(ErrNotReadable)
	}
	absolute = filepath.Join(parent, filepath.Base(abs))
	rel, err = b.relative(absolute)
	return rel, absolute, err
}

// MkdirAll makes tree directories through the home handle; a symlink at the
// destination itself is not accepted as a directory.
func (b *Boundary) MkdirAll(rel string) error {
	if info, err := b.root.Lstat(rel); err == nil && !info.IsDir() {
		return guardErr(ErrNotReadable)
	}
	if err := b.root.MkdirAll(rel, 0o755); err != nil {
		return guardErr(ErrNotReadable)
	}
	info, err := b.root.Lstat(rel)
	if err != nil || !info.IsDir() {
		return guardErr(ErrNotReadable)
	}
	return nil
}

// DownloadTarget owns the containing directory for temporary-file cleanup.
// The final rename still runs against the home handle, not a bare pathname.
type DownloadTarget struct {
	b        *Boundary
	dir      *os.Root
	rel      string
	temp     string
	tempInfo os.FileInfo
}

func (b *Boundary) DownloadTarget(rel string) (*DownloadTarget, error) {
	if rel == "." {
		return nil, guardErr(ErrNotReadable)
	}
	dir, err := b.root.OpenRoot(filepath.Dir(rel))
	if err != nil {
		return nil, guardErr(ErrNotReadable)
	}
	t := &DownloadTarget{b: b, dir: dir, rel: rel}
	if _, err := t.mode(); err != nil {
		_ = t.Close()
		return nil, err
	}
	return t, nil
}

func (t *DownloadTarget) mode() (*os.FileMode, error) {
	info, err := t.dir.Lstat(filepath.Base(t.rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return nil, guardErr(ErrNotReadable)
	}
	mode := info.Mode().Perm()
	return &mode, nil
}

func (t *DownloadTarget) checkParent() error {
	current, err := t.b.root.Stat(filepath.Dir(t.rel))
	if err != nil {
		return guardErr(ErrNotReadable)
	}
	original, err := t.dir.Stat(".")
	if err != nil || !os.SameFile(current, original) {
		return guardErr(ErrNotReadable)
	}
	return nil
}

func (t *DownloadTarget) CreateTemp() (*os.File, error) {
	if err := t.checkParent(); err != nil {
		return nil, err
	}
	// crypto/rand plus EXCL ensures no preexisting path can be opened.
	for range 8 {
		var suffix [16]byte
		_, _ = rand.Read(suffix[:])
		name := ".nodeshell-download-" + hex.EncodeToString(suffix[:])
		f, err := t.b.root.OpenFile(filepath.Join(filepath.Dir(t.rel), name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, guardErr(ErrNotReadable)
		}
		t.temp = name
		t.tempInfo, err = f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, guardErr(ErrNotReadable)
		}
		return f, nil
	}
	return nil, guardErr(ErrNotReadable)
}

// Commit rechecks the leaf and applies permissions through the file handle.
// Root.Rename replaces an existing file on Windows as well as Unix; never
// unlink the existing target as a fallback. A racing symlink is not followed.
func (t *DownloadTarget) Commit(f *os.File) error {
	defer f.Close()
	if err := t.checkParent(); err != nil {
		return err
	}
	mode, err := t.mode()
	if err != nil {
		return err
	}
	if mode != nil {
		if err := f.Chmod(*mode); err != nil {
			return guardErr(ErrNotReadable)
		}
	}
	if err := f.Sync(); err != nil {
		return guardErr(ErrNotReadable)
	}
	info, err := f.Stat()
	if err != nil {
		return guardErr(ErrNotReadable)
	}
	tempRel := filepath.Join(filepath.Dir(t.rel), t.temp)
	named, err := t.b.root.Lstat(tempRel)
	if err != nil || !os.SameFile(info, named) {
		return guardErr(ErrNotReadable)
	}
	if err := f.Close(); err != nil {
		return guardErr(ErrNotReadable)
	}
	if err := t.b.root.Rename(tempRel, t.rel); err != nil {
		return guardErr(ErrNotReadable)
	}
	t.temp = ""
	return nil
}

func (t *DownloadTarget) Close() error {
	if t.temp != "" {
		// Close may run after the parent pathname was replaced. Remove only
		// our temp, either through its original directory or through home.
		remove := func(root *os.Root, name string) {
			if info, err := root.Lstat(name); err == nil && os.SameFile(info, t.tempInfo) {
				_ = root.Remove(name)
			}
		}
		remove(t.dir, t.temp)
		remove(t.b.root, filepath.Join(filepath.Dir(t.rel), t.temp))
	}
	return t.dir.Close()
}
