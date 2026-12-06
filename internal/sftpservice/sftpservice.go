// Package sftpservice owns the per-session SFTP file operations: list, cwd,
// chdir, mkdir, rename, recursive remove, upload and download with transfer
// progress events, plus capped text read/write for MCP and the GUI editor.
// Remote paths are POSIX-normalised with the path package; local paths
// (upload sources, download targets) are checked against the user home
// directory through localpathguard. It depends only on the sshclient SFTP
// surface and a session resolver — never on Wails or the sessions package.
package sftpservice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/pkg/sftp"

	"nodeshell/internal/apperror"
	"nodeshell/internal/atomicfile"
	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

const (
	// EventTransferProgress is the Wails event name for transfer progress
	// (matches IPC.sftpTransferProgress in the frontend).
	EventTransferProgress = "sftp:transferProgress"
	// MaxDirectoryTransferFiles bounds recursive directory uploads/downloads.
	MaxDirectoryTransferFiles = 2000
	maxTreeDepth              = 64
)

// OpenFiler is an optional extension of sshclient.SFTPClient for opening a
// remote file with explicit flags (used by append writes).
type OpenFiler interface {
	OpenFile(path string, f int) (io.WriteCloser, error)
}

// ReadRangeResult is the outcome of a paged remote text read.
type ReadRangeResult struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Offset     int64  `json:"offset"`
	End        int64  `json:"end"`
	TotalSize  int64  `json:"totalSize"`
	NextOffset *int64 `json:"nextOffset,omitempty"`
	EOF        bool   `json:"eof"`
}

// WriteTextOptions configures WriteTextWithOptions.
type WriteTextOptions struct {
	Append bool
	Mode   *os.FileMode
}

// TreeTransferResult summarizes an UploadPathTree or DownloadPathTree call.
type TreeTransferResult struct {
	FilesTransferred int
	Skipped          int
	IsDirectory      bool
	TargetPath       string
}

// Entry is one directory listing row (matches SftpEntry in the adapter).
type Entry struct {
	Name        string `json:"name"`
	Path        string `json:"path"`
	IsDirectory bool   `json:"isDirectory"`
	Size        int64  `json:"size"`
	ModifyTime  int64  `json:"modifyTime"` // Unix milliseconds
}

// ProgressEvent matches SftpTransferProgressEvent in the frontend. A failed
// transfer still emits done=true (Electron parity), then the error surfaces
// through the binding.
type ProgressEvent struct {
	SessionID   string `json:"sessionId"`
	Direction   string `json:"direction"` // "up" | "down"
	Name        string `json:"name"`
	Transferred int64  `json:"transferred"`
	Total       int64  `json:"total"`
	Done        bool   `json:"done"`
}

// Error carries a stable code for SFTP failures. Messages never include the
// remote path or a local absolute path, so nothing sensitive crosses IPC.
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

func errf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// EventSink is the progress-event seam; the production implementation emits
// through the Wails runtime, tests record into a slice. A nil sink is a
// no-op.
type EventSink interface {
	Emit(event string, payload any)
}

type nopSink struct{}

func (nopSink) Emit(string, any) {}

// SFTPOpener opens an SFTP client over a session's SSH connection
// (*sessions.Manager satisfies it).
type SFTPOpener interface {
	NewSFTPClient(sessionID string) (sshclient.SFTPClient, error)
}

// Deps wires a Service. Home is the symlink-resolved user home boundary for
// local paths; an empty Home rejects every local path.
type Deps struct {
	Opener SFTPOpener
	Sink   EventSink
	Home   string
	UUID   func() string
}

// Service owns one lazily-created, reused SFTP client per session plus the
// session's current remote working directory.
type Service struct {
	opener   SFTPOpener
	sink     EventSink
	home     string
	uuid     func() string
	mu       sync.Mutex
	sessions map[string]*Session
}

// New builds a Service.
func New(d Deps) *Service {
	if d.Sink == nil {
		d.Sink = nopSink{}
	}
	if d.UUID == nil {
		d.UUID = uuid.NewString
	}
	return &Service{
		opener:   d.Opener,
		sink:     d.Sink,
		home:     d.Home,
		uuid:     d.UUID,
		sessions: map[string]*Session{},
	}
}

// Session is one session's SFTP handle: a lazily-created, reused client plus
// the pinned current working directory. ensure() is the lazy-once seam; the
// client is replaced only by Dispose, Interrupt, or broken-client recovery.
type Session struct {
	sessionID string
	opener    SFTPOpener
	mu        sync.Mutex
	client    sshclient.SFTPClient
	cwd       string
	opening   chan struct{}
	disposed  bool
}

// session returns (creating if needed) the handle for a session id.
func (s *Service) session(id string) (*Session, error) {
	if s.opener == nil {
		return nil, errf(apperror.Unknown, "SFTP is not initialised")
	}
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		ss = &Session{sessionID: id, opener: s.opener}
		s.sessions[id] = ss
	}
	s.mu.Unlock()
	return ss, nil
}

// dropIfUnused removes an empty never-opened Session from s.sessions so calls
// with invalid or closed session IDs do not leak map entries.
func (s *Service) dropIfUnused(id string, ss *Session) {
	ss.mu.Lock()
	unused := ss.client == nil && ss.cwd == "" && ss.opening == nil
	ss.mu.Unlock()
	if !unused {
		return
	}
	s.mu.Lock()
	if s.sessions[id] == ss {
		delete(s.sessions, id)
	}
	s.mu.Unlock()
}

// ensureSession resolves the session handle and ensures an active SFTP client.
// If ensure fails on a fresh never-opened handle, the ghost entry is removed.
func (s *Service) ensureSession(id string) (*Session, sshclient.SFTPClient, string, error) {
	ss, err := s.session(id)
	if err != nil {
		return nil, nil, "", err
	}
	client, cwd, err := ss.ensure()
	if err != nil {
		s.dropIfUnused(id, ss)
		return nil, nil, "", err
	}
	return ss, client, cwd, nil
}

// ensure lazily opens the SFTP client once and pins the initial cwd to the
// realpath of "." (mirrors the Electron ensure). Concurrent callers share
// the first open via singleflight (ss.opening); ss.mu is never held across
// NewSFTPClient or RealPath so Dispose/Interrupt/DisposeAll never deadlock.
func (ss *Session) ensure() (sshclient.SFTPClient, string, error) {
	for {
		ss.mu.Lock()
		if ss.disposed {
			ss.mu.Unlock()
			return nil, "", errf(apperror.SessionNotFound, "Session not found")
		}
		if ss.client != nil {
			c, cwd := ss.client, ss.cwd
			ss.mu.Unlock()
			return c, cwd, nil
		}
		if ch := ss.opening; ch != nil {
			ss.mu.Unlock()
			<-ch
			continue
		}
		ch := make(chan struct{})
		ss.opening = ch
		needCwd := ss.cwd == ""
		ss.mu.Unlock()

		client, err := ss.opener.NewSFTPClient(ss.sessionID)
		var cwd string
		if err == nil && needCwd {
			var rpErr error
			cwd, rpErr = client.RealPath(".")
			if rpErr != nil {
				_ = client.Close()
				client = nil
				err = errf(apperror.Unknown, "Failed to resolve remote home directory")
			}
		}

		ss.mu.Lock()
		ss.opening = nil
		close(ch)
		if err != nil {
			ss.mu.Unlock()
			return nil, "", err
		}
		if ss.disposed {
			ss.mu.Unlock()
			_ = client.Close()
			return nil, "", errf(apperror.SessionNotFound, "Session not found")
		}
		ss.client = client
		if ss.cwd == "" {
			ss.cwd = cwd
		}
		resCwd := ss.cwd
		ss.mu.Unlock()
		return client, resCwd, nil
	}
}

func isBrokenClientError(err error) bool {
	return errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed)
}

// invalidateIfBroken clears ss.client (preserving ss.cwd) when err indicates
// the underlying SFTP transport died, so the next operation transparently
// reopens a fresh client.
func (ss *Session) invalidateIfBroken(client sshclient.SFTPClient, err error) {
	if client == nil || !isBrokenClientError(err) {
		return
	}
	ss.mu.Lock()
	var toClose sshclient.SFTPClient
	if ss.client == client {
		toClose = client
		ss.client = nil
	}
	ss.mu.Unlock()
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (ss *Session) mapErr(client sshclient.SFTPClient, err error) error {
	if err == nil {
		return nil
	}
	ss.invalidateIfBroken(client, err)
	return mapRemoteErr(err)
}

// setCwd updates the pinned cwd after a successful chdir.
func (ss *Session) setCwd(cwd string) {
	ss.mu.Lock()
	ss.cwd = cwd
	ss.mu.Unlock()
}

// Dispose closes the session's SFTP client and drops the handle, so a later
// call resolves a fresh client (and fails with SESSION_NOT_FOUND once the
// SSH session itself is gone).
func (s *Service) Dispose(sessionID string) {
	s.mu.Lock()
	ss := s.sessions[sessionID]
	delete(s.sessions, sessionID)
	s.mu.Unlock()
	if ss == nil {
		return
	}
	ss.mu.Lock()
	ss.disposed = true
	c := ss.client
	ss.client = nil
	ss.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// Interrupt closes the cached SFTP client so an in-flight pkg/sftp call
// unblocks, but keeps the session handle and its pinned cwd. The next
// operation opens a fresh client at the same directory. Guest (in-app Agent)
// cancel uses this: Dispose would drop the handle the GUI panel shares and
// snap the panel back to remote home.
func (s *Service) Interrupt(sessionID string) {
	s.mu.Lock()
	ss := s.sessions[sessionID]
	s.mu.Unlock()
	if ss == nil {
		return
	}
	ss.mu.Lock()
	c := ss.client
	ss.client = nil
	ss.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// DisposeAll releases every session handle (app shutdown).
func (s *Service) DisposeAll() {
	s.mu.Lock()
	all := make([]*Session, 0, len(s.sessions))
	for _, ss := range s.sessions {
		all = append(all, ss)
	}
	s.sessions = map[string]*Session{}
	s.mu.Unlock()
	for _, ss := range all {
		ss.mu.Lock()
		ss.disposed = true
		c := ss.client
		ss.client = nil
		ss.mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
	}
}

// JoinRemote normalises a remote path name against cwd, POSIX-style: a
// leading "/" is absolute, anything else is joined under cwd; "." and ".."
// segments resolve; backslashes are treated as separators (legacy
// compatibility). The result always starts with "/" and never ends with "/"
// (except "/" itself). Pure and shared with the tests.
func JoinRemote(cwd, name string) string {
	var raw string
	if strings.HasPrefix(name, "/") {
		raw = name
	} else {
		base := strings.TrimSuffix(cwd, "/")
		raw = base + "/" + name
	}
	parts := strings.Split(strings.ReplaceAll(raw, "\\", "/"), "/")
	stack := make([]string, 0, len(parts))
	for _, part := range parts {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		default:
			stack = append(stack, part)
		}
	}
	return "/" + strings.Join(stack, "/")
}

// ResolveRemotePath normalises remotePath into an absolute POSIX path using
// the session's current working directory when remotePath is relative.
func (s *Service) ResolveRemotePath(sessionID, remotePath string) string {
	if strings.HasPrefix(remotePath, "/") {
		return path.Clean(remotePath)
	}
	if cwd, err := s.Cwd(sessionID); err == nil && cwd != "" {
		return JoinRemote(cwd, remotePath)
	}
	return path.Clean("/" + remotePath)
}

// withinRoot reports whether p equals root or is a descendant of root
// (POSIX). Both are canonical: absolute, "/"-separated, no trailing slash.
func withinRoot(p, root string) bool {
	if p == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return strings.HasPrefix(p, root+"/")
}

// List returns the listing of the session's current remote directory, or of
// the joined remotePath when given. Directories sort first, then by name;
// symlinks are followed (matches the Electron listing), and a symlink whose
// target cannot be stat'ed surfaces as a plain file entry.
func (s *Service) List(sessionID, remotePath string) ([]Entry, error) {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return nil, err
	}
	target := cwd
	if remotePath != "" {
		target = JoinRemote(cwd, remotePath)
	}
	resolved := target
	if remotePath != "" {
		r, err := client.RealPath(target)
		if err != nil {
			return nil, ss.mapErr(client, err)
		}
		resolved = r
	}
	listed, err := client.ReadDir(resolved)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}

	entries := make([]Entry, 0, len(listed))
	var symlinks []string
	for _, fi := range listed {
		name := fi.Name()
		if name == "." || name == ".." {
			continue
		}
		if isLink(fi) {
			symlinks = append(symlinks, name)
			continue
		}
		entries = append(entries, entryFromListing(resolved, fi))
	}
	if len(symlinks) > 0 {
		entries = append(entries, resolveSymlinkEntries(resolved, symlinks, client)...)
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDirectory != entries[j].IsDirectory {
			return entries[i].IsDirectory
		}
		return entries[i].Name < entries[j].Name
	})
	return entries, nil
}

const maxListStatConcurrency = 8

// resolveSymlinkEntries stats symlinks with bounded concurrency while keeping
// output order deterministic prior to sorting.
func resolveSymlinkEntries(dir string, symlinks []string, client sshclient.SFTPClient) []Entry {
	out := make([]Entry, len(symlinks))
	if len(symlinks) == 1 {
		out[0] = statSymlinkEntry(dir, symlinks[0], client)
		return out
	}
	workers := maxListStatConcurrency
	if len(symlinks) < workers {
		workers = len(symlinks)
	}
	jobs := make(chan int, len(symlinks))
	for i := range symlinks {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for idx := range jobs {
				out[idx] = statSymlinkEntry(dir, symlinks[idx], client)
			}
		}()
	}
	wg.Wait()
	return out
}

func statSymlinkEntry(dir, name string, client sshclient.SFTPClient) Entry {
	full := JoinRemote(dir, name)
	fi, err := client.Stat(full) // follows the link
	if err != nil {
		return Entry{Name: name, Path: full}
	}
	return entryFromListing(dir, fi)
}

// Cwd returns the session's current remote directory.
func (s *Service) Cwd(sessionID string) (string, error) {
	_, _, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return "", err
	}
	return cwd, nil
}

// Chdir resolves remotePath against the current directory, requires it to be
// a directory, and returns the new cwd.
func (s *Service) Chdir(sessionID, remotePath string) (string, error) {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return "", err
	}
	next := JoinRemote(cwd, remotePath)
	resolved, err := client.RealPath(next)
	if err != nil {
		return "", ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolved)
	if err != nil {
		return "", ss.mapErr(client, err)
	}
	if !isDir(fi) {
		return "", errf(apperror.Unknown, "Not a directory")
	}
	ss.setCwd(resolved)
	return resolved, nil
}

// Mkdir creates one directory under the session's current remote directory.
func (s *Service) Mkdir(sessionID, name string) error {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return err
	}
	target, err := resolveMutable(ss, client, JoinRemote(cwd, name))
	if err != nil {
		return err
	}
	return ss.mapErr(client, client.Mkdir(target))
}

// Rename moves fromName to toName under the session's current remote
// directory.
func (s *Service) Rename(sessionID, fromName, toName string) error {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return err
	}
	from, err := client.RealPath(JoinRemote(cwd, fromName))
	if err != nil {
		return ss.mapErr(client, err)
	}
	to, err := resolveMutable(ss, client, JoinRemote(cwd, toName))
	if err != nil {
		return err
	}
	return ss.mapErr(client, client.Rename(from, to))
}

// Remove deletes the remote path recursively. The target must resolve inside
// the session's current remote directory; "/", ".", "..", empty names and
// any name that normalises to the current directory ("./", "x/..") are
// rejected outright, as is a target whose realpath lands on the resolved
// cwd. Symlinks are unlinked, never followed — a symlink to a directory can
// never cause recursion outside the explicit target subtree.
func (s *Service) Remove(sessionID, remotePath string) error {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return err
	}
	switch remotePath {
	case "", ".", "..", "/":
		return errf(apperror.Unknown, "Refusing to remove the remote root or current directory")
	}
	target := JoinRemote(cwd, remotePath)
	if target == cwd || target == "/" {
		return errf(apperror.Unknown, "Refusing to remove the remote root or current directory")
	}
	if !withinRoot(target, cwd) {
		return errf(apperror.Unknown, "Refusing to remove a path outside the current directory")
	}
	fi, err := client.Lstat(target)
	if err != nil {
		return ss.mapErr(client, err)
	}
	if isLink(fi) {
		// The symlink itself is unlinked; its target is never touched.
		return ss.mapErr(client, client.Remove(target))
	}
	// The recursion root is the symlink-resolved cwd, so a target whose
	// realpath lands on cwd (via any alias) is refused, never recursed.
	root, err := client.RealPath(cwd)
	if err != nil {
		return ss.mapErr(client, err)
	}
	resolved, err := client.RealPath(target)
	if err != nil {
		return ss.mapErr(client, err)
	}
	if resolved == root || resolved == "/" {
		return errf(apperror.Unknown, "Refusing to remove the remote root or current directory")
	}
	if !withinRoot(resolved, root) {
		return errf(apperror.Unknown, "Refusing to remove a path outside the current directory")
	}
	return s.removePath(ss, client, resolved, root, 0)
}

const maxRemoveDepth = 64

// removePath recursively deletes resolved (a directory or file) while never
// leaving the root subtree. Every child is re-verified lexically; a symlink
// is unlinked without following.
func (s *Service) removePath(ss *Session, client sshclient.SFTPClient, resolved, root string, depth int) error {
	if depth > maxRemoveDepth {
		return errf(apperror.Unknown, "Remote directory tree is too deep")
	}
	fi, err := client.Lstat(resolved)
	if err != nil {
		return ss.mapErr(client, err)
	}
	if isLink(fi) || !isDir(fi) {
		return ss.mapErr(client, client.Remove(resolved))
	}
	listed, err := client.ReadDir(resolved)
	if err != nil {
		return ss.mapErr(client, err)
	}
	for _, e := range listed {
		name := e.Name()
		if name == "." || name == ".." {
			continue
		}
		child := JoinRemote(resolved, name)
		if !withinRoot(child, root) {
			return errf(apperror.Unknown, "Refusing to remove a path outside the target subtree")
		}
		if err := s.removePath(ss, client, child, root, depth+1); err != nil {
			return err
		}
	}
	return ss.mapErr(client, client.RemoveDirectory(resolved))
}

// Upload streams one local file into the session's current remote directory
// under its basename (UploadAs with an empty name).
func (s *Service) Upload(sessionID, localPath string) error {
	return s.UploadAs(sessionID, localPath, "")
}

// UploadAs streams one local file into the session's current remote
// directory under name — the explicit remote name when given (path segments
// resolve against the session cwd), otherwise the local basename. The remote
// write goes to a temp file that is renamed over the target on success, so a
// partial or failed transfer never leaves a truncated target in place. The
// local source must resolve inside the user home (symlinks followed and
// re-checked) and be a regular file — the home boundary is enforced here, at
// the service entry, never bypassed. An existing target is replaced (POSIX
// rename semantics, matching the Electron createWriteStream overwrite
// behaviour).
func (s *Service) UploadAs(sessionID, localPath, name string) error {
	plan, err := s.prepareUpload(context.Background(), sessionID, "", name, localPath, false)
	if err != nil {
		return err
	}
	t := newTransfer(s.sink, sessionID, "up", plan.name, plan.total)
	t.start()
	if err := s.executeUpload(context.Background(), plan, t.add, nil); err != nil {
		t.fail()
		return err
	}
	t.finish()
	return nil
}

type uploadPlan struct {
	ss      *Session
	client  sshclient.SFTPClient
	local   *os.File
	name    string
	target  string
	tmpName string
	total   int64
}

func (s *Service) prepareUpload(ctx context.Context, sessionID, remoteDir, remoteName, localPath string, useResolvedBase bool) (*uploadPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	safe, resolvedName, total, err := s.resolveUploadSource(localPath, remoteName, useResolvedBase)
	if err != nil {
		return nil, err
	}
	ss, client, target, local, err := s.openUploadTarget(sessionID, remoteDir, resolvedName, safe)
	if err != nil {
		return nil, err
	}
	return &uploadPlan{
		ss:      ss,
		client:  client,
		local:   local,
		name:    resolvedName,
		target:  target,
		tmpName: path.Join(path.Dir(target), ".nodeshell-upload-"+s.uuid()),
		total:   total,
	}, nil
}

func (s *Service) resolveUploadSource(localPath, remoteName string, useResolvedBase bool) (string, string, int64, error) {
	if !useResolvedBase {
		if remoteName == "" {
			remoteName = path.Base(strings.ReplaceAll(localPath, "\\", "/"))
		}
		if remoteName == "" || remoteName == "/" {
			return "", "", 0, errf(apperror.Unknown, "Upload name is invalid")
		}
	}
	safe, err := localpathguard.ResolveExisting(localPath, s.home)
	if err != nil {
		return "", "", 0, err
	}
	info, err := os.Stat(safe)
	if err != nil {
		return "", "", 0, errf(apperror.Unknown, "Failed to inspect the local file")
	}
	if !info.Mode().IsRegular() {
		return "", "", 0, errf(apperror.Unknown, "Upload source is not a regular file")
	}
	if useResolvedBase {
		remoteName = filepath.Base(safe)
		if remoteName == "" || remoteName == "/" {
			return "", "", 0, errf(apperror.Unknown, "Upload name is invalid")
		}
	}
	return safe, remoteName, info.Size(), nil
}

func (s *Service) openUploadTarget(sessionID, remoteDir, remoteName, safe string) (*Session, sshclient.SFTPClient, string, *os.File, error) {
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return nil, nil, "", nil, err
	}
	if remoteDir == "" {
		remoteDir = cwd
	}
	target, err := resolveMutable(ss, client, JoinRemote(remoteDir, remoteName))
	if err != nil {
		return nil, nil, "", nil, err
	}
	local, err := os.Open(safe)
	if err != nil {
		return nil, nil, "", nil, errf(apperror.Unknown, "Failed to open the local file")
	}
	return ss, client, target, local, nil
}

func (s *Service) executeUpload(ctx context.Context, plan *uploadPlan, onRead func(int), onFinalizing func()) error {
	defer plan.local.Close()
	if err := s.streamUpload(ctx, plan, onRead); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = plan.client.Remove(plan.tmpName)
		return err
	}
	if onFinalizing != nil {
		onFinalizing()
	}
	if err := s.commitUpload(plan.ss, plan.client, plan.tmpName, plan.target); err != nil {
		_ = plan.client.Remove(plan.tmpName)
		return err
	}
	return nil
}

// streamUpload streams plan.local into a remote temp file; any failure closes
// and removes the temp so a partial file never reaches commitUpload.
func (s *Service) streamUpload(ctx context.Context, plan *uploadPlan, onRead func(int)) error {
	remote, err := plan.client.Create(plan.tmpName)
	if err != nil {
		return plan.ss.mapErr(plan.client, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = remote.Close()
			_ = plan.client.Remove(plan.tmpName)
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = remote.Close() })
	defer stop()

	cr := &contextProgressReader{ctx: ctx, r: plan.local, onRead: onRead}
	if _, err := io.Copy(remote, cr); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return plan.ss.mapErr(plan.client, err)
	}
	stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := remote.Close(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return plan.ss.mapErr(plan.client, err)
	}
	cleanup = false
	return nil
}

// commitUpload moves the uploaded temp over target, preserving an existing
// target's permissions. The target is inspected first: absent takes a plain
// atomic Rename; present-regular is replaced keeping its mode — the temp is
// chmod'd to the old permissions BEFORE any rename, so a replaced file never
// exposes a default-created mode — preferring the posix-rename extension (an
// atomic overwrite) when the server advertises it. Without the extension,
// the target is first moved aside to a same-directory backup (fresh UUID —
// never a collision), the temp takes its place, and the backup is removed on
// success; a failed commit restores the backup so the previous target is
// never lost. A target that turns out to be a directory is refused — the
// fallback never moves (or later deletes) a directory. Any other Lstat
// failure (permission, transport) is mapped and never mistaken for "target
// absent", so a bare Rename is never attempted over a target that could not
// be inspected. A failed permission chmod aborts before any rename: the old
// target is untouched and the temp is removed by the caller's cleanup. Every
// error passes through mapRemoteErr so no path text crosses the boundary.
func (s *Service) commitUpload(ss *Session, client sshclient.SFTPClient, tmpName, target string) error {
	return s.commitUploadWithMode(ss, client, tmpName, target, nil)
}

func (s *Service) commitUploadWithMode(ss *Session, client sshclient.SFTPClient, tmpName, target string, newFileMode *os.FileMode) error {
	fi, err := client.Lstat(target)
	switch {
	case err == nil:
		if isDir(fi) {
			return errf(apperror.Unknown, "Path is a directory")
		}
	case errors.Is(err, os.ErrNotExist):
		if newFileMode != nil {
			if err := client.Chmod(tmpName, unixModeToFileMode(*newFileMode)); err != nil {
				return ss.mapErr(client, err)
			}
		}
		if err := client.Rename(tmpName, target); err != nil {
			return ss.mapErr(client, err)
		}
		return nil
	default:
		return ss.mapErr(client, err)
	}
	if err := client.Chmod(tmpName, fi.Mode().Perm()); err != nil {
		return ss.mapErr(client, err)
	}
	if _, ok := client.HasExtension("posix-rename@openssh.com"); ok {
		if err := client.PosixRename(tmpName, target); err != nil {
			return ss.mapErr(client, err)
		}
		return nil
	}
	backup := path.Join(path.Dir(target), ".nodeshell-backup-"+s.uuid())
	if err := client.Rename(target, backup); err != nil {
		return ss.mapErr(client, err)
	}
	if err := client.Rename(tmpName, target); err != nil {
		_ = client.Rename(backup, target) // best-effort restore
		return ss.mapErr(client, err)
	}
	_ = client.Remove(backup)
	return nil
}

// ReadText reads a remote text file with a hard byte cap. The path resolves
// against the session's current remote directory (POSIX: relative names are
// joined under cwd, absolute names used verbatim) and is realpath'd first —
// the same resolution as the Electron resolveExistingPath, symlinks
// followed. A directory or a file whose reported size exceeds maxBytes is
// rejected before any data is read; the stream itself still accumulates a
// hard cap, so a file that grows after Stat (TOCTOU) can never deliver more
// than maxBytes. Content is the raw bytes as a Go string: invalid UTF-8 is
// preserved verbatim and becomes U+FFFD on JSON marshal, matching
// Buffer.toString("utf8") in the Electron tool. The returned path is the
// resolved remote path. maxBytes <= 0 is refused outright, and so is
// maxBytes == math.MaxInt64: the maxBytes+1 stream sentinel would overflow to
// a negative count and io.CopyN would stop at once, silently returning empty
// content. The 512KiB runtime cap comes from the caller; no business limit is
// set here.
func (s *Service) ReadText(sessionID, remotePath string, maxBytes int64) (string, string, error) {
	if maxBytes <= 0 || maxBytes == math.MaxInt64 {
		return "", "", errf(apperror.Unknown, "Text size limit is invalid")
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return "", "", err
	}
	resolved, err := client.RealPath(JoinRemote(cwd, remotePath))
	if err != nil {
		return "", "", ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolved)
	if err != nil {
		return "", "", ss.mapErr(client, err)
	}
	if isDir(fi) {
		return "", "", errf(apperror.Unknown, "Path is a directory")
	}
	if fi.Size() > maxBytes {
		return "", "", errf(apperror.Unknown, "File is too large")
	}
	file, err := client.Open(resolved)
	if err != nil {
		return "", "", ss.mapErr(client, err)
	}
	defer file.Close()
	var buf bytes.Buffer
	written, err := io.CopyN(&buf, file, maxBytes+1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", "", ss.mapErr(client, err)
	}
	if written > maxBytes {
		return "", "", errf(apperror.Unknown, "File is too large")
	}
	return resolved, buf.String(), nil
}

// ReadTextRange reads up to length bytes from a remote text file starting at
// offset, checking a binary heuristic over the returned slice.
func (s *Service) ReadTextRange(sessionID, remotePath string, offset, length int64) (ReadRangeResult, error) {
	if offset < 0 {
		return ReadRangeResult{}, errf(apperror.Unknown, "Offset must be non-negative")
	}
	if length <= 0 || length == math.MaxInt64 {
		return ReadRangeResult{}, errf(apperror.Unknown, "Length is invalid")
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return ReadRangeResult{}, err
	}
	resolved, err := client.RealPath(JoinRemote(cwd, remotePath))
	if err != nil {
		return ReadRangeResult{}, ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolved)
	if err != nil {
		return ReadRangeResult{}, ss.mapErr(client, err)
	}
	if isDir(fi) {
		return ReadRangeResult{}, errf(apperror.Unknown, "Path is a directory")
	}
	totalSize := fi.Size()
	if totalSize < 0 {
		totalSize = 0
	}
	start := offset
	if start > totalSize {
		start = totalSize
	}
	file, err := client.Open(resolved)
	if err != nil {
		return ReadRangeResult{}, ss.mapErr(client, err)
	}
	defer file.Close()

	var reader io.Reader = file
	if start > 0 {
		switch r := file.(type) {
		case io.ReadSeeker:
			if _, err := r.Seek(start, io.SeekStart); err != nil {
				return ReadRangeResult{}, ss.mapErr(client, err)
			}
		case io.ReaderAt:
			reader = io.NewSectionReader(r, start, length)
		default:
			if _, err := io.CopyN(io.Discard, file, start); err != nil && !errors.Is(err, io.EOF) {
				return ReadRangeResult{}, ss.mapErr(client, err)
			}
		}
	}

	var buf bytes.Buffer
	n, err := io.CopyN(&buf, reader, length)
	hitEOF := errors.Is(err, io.EOF)
	if err != nil && !hitEOF {
		return ReadRangeResult{}, ss.mapErr(client, err)
	}
	data := buf.Bytes()
	end := start + n
	eof := hitEOF || end >= totalSize
	if looksBinary(data, start > 0, !eof) {
		return ReadRangeResult{}, errf(apperror.Unknown, "File appears to be binary; use sftp_download instead")
	}
	res := ReadRangeResult{
		Path:      resolved,
		Content:   string(data),
		Offset:    start,
		End:       end,
		TotalSize: totalSize,
		EOF:       eof,
	}
	if !eof {
		next := end
		res.NextOffset = &next
	}
	return res, nil
}

// looksBinary reports whether buf appears to hold binary data rather than text.
func looksBinary(buf []byte, trimLeading, trimTrailing bool) bool {
	if len(buf) == 0 {
		return false
	}
	if bytes.IndexByte(buf, 0) >= 0 {
		return true
	}
	var invalidFlags []bool
	for i := 0; i < len(buf); {
		r, size := utf8.DecodeRune(buf[i:])
		invalidFlags = append(invalidFlags, r == utf8.RuneError && size == 1)
		i += size
	}
	start := 0
	if trimLeading {
		for start < len(invalidFlags) && start < 3 && invalidFlags[start] {
			start++
		}
	}
	end := len(invalidFlags)
	if trimTrailing {
		trimmed := 0
		for end > start && trimmed < 3 && invalidFlags[end-1] {
			end--
			trimmed++
		}
	}
	remaining := invalidFlags[start:end]
	if len(remaining) == 0 {
		return false
	}
	invalidCount := 0
	for _, inv := range remaining {
		if inv {
			invalidCount++
		}
	}
	return float64(invalidCount)/float64(len(remaining)) > 0.05
}

// WriteText writes UTF-8 text to a remote file, replacing any existing
// target, and returns the resolved remote path of the written target (the
// MCP sftp_write tool echoes it). The content is rejected up front when its
// UTF-8 byte length exceeds maxBytes, before any network transfer. The write
// goes to a same-directory temp file that is committed over the target only
// on success (commitUpload), so a failed write never truncates an existing
// target: an existing target keeps its permissions, a fresh target keeps the
// server's umask-constrained default mode, and on any failure the previous
// target survives and the temp is removed. maxBytes <= 0 is refused outright.
func (s *Service) WriteText(sessionID, remotePath, content string, maxBytes int64) (string, error) {
	return s.WriteTextWithOptions(sessionID, remotePath, content, maxBytes, WriteTextOptions{})
}

// WriteTextWithOptions writes UTF-8 text to a remote file with optional append
// and newly-created file mode semantics.
func (s *Service) WriteTextWithOptions(sessionID, remotePath, content string, maxBytes int64, opts WriteTextOptions) (string, error) {
	if maxBytes <= 0 {
		return "", errf(apperror.Unknown, "Text size limit is invalid")
	}
	if int64(len(content)) > maxBytes {
		return "", errf(apperror.Unknown, "Content is too large")
	}
	if opts.Mode != nil && *opts.Mode > 0o7777 {
		return "", errf(apperror.Unknown, "File mode is out of range")
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return "", err
	}
	target, err := resolveMutable(ss, client, JoinRemote(cwd, remotePath))
	if err != nil {
		return "", err
	}
	data := []byte(content)
	if opts.Append {
		if err := s.appendRemoteFile(ss, client, target, data, opts.Mode); err != nil {
			return "", err
		}
		return target, nil
	}
	tmpName := path.Join(path.Dir(target), ".nodeshell-write-"+s.uuid())
	if err := s.writeTempAndCommit(ss, client, tmpName, target, data, opts.Mode); err != nil {
		return "", err
	}
	return target, nil
}

func (s *Service) appendRemoteFile(ss *Session, client sshclient.SFTPClient, target string, data []byte, newFileMode *os.FileMode) error {
	fi, err := client.Stat(target)
	existed := false
	switch {
	case err == nil:
		if isDir(fi) {
			return errf(apperror.Unknown, "Path is a directory")
		}
		existed = true
	case errors.Is(err, os.ErrNotExist):
		existed = false
	default:
		return ss.mapErr(client, err)
	}
	of, ok := client.(OpenFiler)
	if !ok {
		return errf(apperror.Unknown, "Append is unsupported by this SFTP client")
	}
	remote, err := of.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_APPEND)
	if err != nil {
		return ss.mapErr(client, err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = remote.Close()
		}
	}()
	if seeker, ok := remote.(io.Seeker); ok {
		if _, err := seeker.Seek(0, io.SeekEnd); err != nil {
			return ss.mapErr(client, err)
		}
	}
	if err := writeAll(remote, data); err != nil {
		return ss.mapErr(client, err)
	}
	closed = true
	if err := remote.Close(); err != nil {
		return ss.mapErr(client, err)
	}
	if !existed && newFileMode != nil {
		if err := client.Chmod(target, unixModeToFileMode(*newFileMode)); err != nil {
			return ss.mapErr(client, err)
		}
	}
	return nil
}

func writeAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func unixModeToFileMode(m os.FileMode) os.FileMode {
	mode := m & 0o777
	if m&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

// writeTempAndCommit creates a remote temp, writes data, closes it and commits
// it over target via commitUploadWithMode; any failure removes the temp so a
// partial write never replaces the complete target.
func (s *Service) writeTempAndCommit(ss *Session, client sshclient.SFTPClient, tmpName, target string, data []byte, newFileMode *os.FileMode) error {
	remote, err := client.Create(tmpName)
	if err != nil {
		return ss.mapErr(client, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = remote.Close()
			_ = client.Remove(tmpName)
		}
	}()
	if err := writeAll(remote, data); err != nil {
		return ss.mapErr(client, err)
	}
	if err := remote.Close(); err != nil {
		return ss.mapErr(client, err)
	}
	if err := s.commitUploadWithMode(ss, client, tmpName, target, newFileMode); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// UploadPaths validates every local path against the home boundary, skips
// entries that are not regular files, and uploads the rest sequentially.
// Home violations are strict: the whole call fails observably so the UI can
// surface them.
func (s *Service) UploadPaths(sessionID string, localPaths []string) error {
	if len(localPaths) == 0 {
		return nil
	}
	var pending []string
	for _, p := range localPaths {
		if p == "" {
			continue
		}
		safe, err := localpathguard.ResolveExisting(p, s.home)
		if err != nil {
			return err
		}
		info, err := os.Stat(safe)
		if err != nil {
			return errf(apperror.Unknown, "Failed to inspect the local file")
		}
		if info.IsDir() {
			continue // directories are skipped, matching the Electron drop UI
		}
		pending = append(pending, safe)
	}
	for _, p := range pending {
		if err := s.Upload(sessionID, p); err != nil {
			return err
		}
	}
	return nil
}

// Download streams a remote file to localPath. The local target must stay
// inside the home boundary (ResolveTarget: existing symlinks are resolved
// and rejected when they escape). An existing regular target keeps its
// permissions across the replace (the temp is chmod'd to the old mode before
// the atomic rename); a directory target is refused. Data is written to a
// same-directory temp file, synced and atomically replaced over the target,
// so a failed transfer keeps the previous target intact and cleans up the
// temp.
func (s *Service) Download(sessionID, remotePath, localPath string) error {
	plan, err := s.prepareDownload(context.Background(), sessionID, remotePath, localPath)
	if err != nil {
		return err
	}
	t := newTransfer(s.sink, sessionID, "down", plan.name, plan.total)
	t.start()
	if err := s.executeDownload(context.Background(), plan, t.add, nil); err != nil {
		t.fail()
		return err
	}
	t.finish()
	return nil
}

type downloadPlan struct {
	ss           *Session
	client       sshclient.SFTPClient
	remoteFile   io.ReadCloser
	name         string
	safeTarget   string
	existingPerm *os.FileMode
	total        int64
}

func (s *Service) prepareDownload(ctx context.Context, sessionID, remotePath, localPath string) (*downloadPlan, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return nil, err
	}
	remote := JoinRemote(cwd, remotePath)
	resolvedRemote, err := client.RealPath(remote)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolvedRemote)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}
	if isDir(fi) {
		return nil, errf(apperror.Unknown, "Path is a directory")
	}
	safeTarget, err := localpathguard.ResolveTarget(localPath, s.home)
	if err != nil {
		return nil, err
	}
	// Preserve the mode of an existing regular target; an absent target
	// keeps the temp's 0600 default. ResolveTarget has already resolved an
	// existing symlink to an inside-home path, so Stat of safeTarget never
	// follows an escaping link.
	var existingPerm *os.FileMode
	if stat, err := os.Stat(safeTarget); err == nil {
		if stat.IsDir() {
			return nil, errf(apperror.Unknown, "Target is a directory")
		}
		perm := stat.Mode().Perm()
		existingPerm = &perm
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errf(apperror.Unknown, "Failed to inspect the local target")
	}
	remoteFile, err := client.Open(resolvedRemote)
	if err != nil {
		return nil, ss.mapErr(client, err)
	}
	return &downloadPlan{
		ss:           ss,
		client:       client,
		remoteFile:   remoteFile,
		name:         path.Base(resolvedRemote),
		safeTarget:   safeTarget,
		existingPerm: existingPerm,
		total:        fi.Size(),
	}, nil
}

func (s *Service) executeDownload(ctx context.Context, plan *downloadPlan, onRead func(int), onFinalizing func()) error {
	tmpName, err := s.streamDownload(ctx, plan, onRead)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if onFinalizing != nil {
		onFinalizing()
	}
	return commitDownload(tmpName, plan.safeTarget, plan.existingPerm)
}

// streamDownload streams the remote file into a same-directory temp, checks
// byte count, closes the remote file, and syncs/closes the local temp.
func (s *Service) streamDownload(ctx context.Context, plan *downloadPlan, onRead func(int)) (string, error) {
	tmp, err := os.CreateTemp(filepath.Dir(plan.safeTarget), ".nodeshell-download-*")
	if err != nil {
		_ = plan.remoteFile.Close()
		return "", errf(apperror.Unknown, "Failed to create the local temp file")
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	stop := context.AfterFunc(ctx, func() { _ = plan.remoteFile.Close() })
	defer stop()

	cr := &contextProgressReader{ctx: ctx, r: plan.remoteFile, onRead: onRead}
	n, err := io.Copy(tmp, cr)
	if err != nil {
		_ = plan.remoteFile.Close()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", plan.ss.mapErr(plan.client, err)
	}
	stop()
	if err := ctx.Err(); err != nil {
		_ = plan.remoteFile.Close()
		return "", err
	}
	if n != plan.total {
		_ = plan.remoteFile.Close()
		return "", errf(apperror.Unknown, "Remote file changed during download")
	}
	if err := plan.remoteFile.Close(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", plan.ss.mapErr(plan.client, err)
	}
	if err := tmp.Sync(); err != nil {
		return "", errf(apperror.Unknown, "Failed to flush the local file")
	}
	if err := tmp.Close(); err != nil {
		return "", errf(apperror.Unknown, "Failed to close the local file")
	}
	cleanup = false
	return tmpName, nil
}

// commitDownload preserves permissions if needed and atomically replaces target.
func commitDownload(tmpName, target string, existingPerm *os.FileMode) error {
	if existingPerm != nil {
		if err := os.Chmod(tmpName, *existingPerm); err != nil {
			_ = os.Remove(tmpName)
			return errf(apperror.Unknown, "Failed to preserve the local file permissions")
		}
	}
	if err := atomicfile.Replace(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return errf(apperror.Unknown, "Failed to finalise the download")
	}
	return nil
}

// transfer throttles and emits progress events. Initial and final events
// always fire; increments are throttled to 80ms (Electron parity).
type transfer struct {
	sink        EventSink
	sessionID   string
	direction   string
	name        string
	total       int64
	transferred int64
	lastEmit    time.Time
}

func newTransfer(sink EventSink, sessionID, direction, name string, total int64) *transfer {
	return &transfer{sink: sink, sessionID: sessionID, direction: direction, name: name, total: total}
}

func (t *transfer) emit(done bool) {
	now := time.Now()
	if !done && now.Sub(t.lastEmit) < 80*time.Millisecond {
		return
	}
	t.lastEmit = now
	t.sink.Emit(EventTransferProgress, ProgressEvent{
		SessionID:   t.sessionID,
		Direction:   t.direction,
		Name:        t.name,
		Transferred: t.transferred,
		Total:       t.total,
		Done:        done,
	})
}

func (t *transfer) add(n int) {
	t.transferred += int64(n)
	t.emit(false)
}

func (t *transfer) start() { t.emit(false) }

// finish emits the final done event; the transferred count is clamped to the
// total so a size mismatch never shows more than 100%.
func (t *transfer) finish() {
	if t.total > 0 && t.transferred < t.total {
		t.transferred = t.total
	}
	t.emit(true)
}

// fail emits done=true with the partial count (Electron parity: the old
// transferStream emitted a final event on the failure path too) so the UI
// clears its progress badge; the error itself surfaces via the binding.
func (t *transfer) fail() { t.emit(true) }

// contextProgressReader reports every byte read through onRead and checks ctx on every read.
type contextProgressReader struct {
	ctx    context.Context
	r      io.Reader
	onRead func(int)
}

func (c *contextProgressReader) Read(b []byte) (int, error) {
	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			return 0, err
		}
	}
	n, err := c.r.Read(b)
	if n > 0 && c.onRead != nil {
		c.onRead(n)
	}
	return n, err
}

func newThrottledProgress(total int64, onProgress func(transferred, total int64, finalizing bool)) (onRead func(int), onFinalizing func()) {
	if onProgress == nil {
		return nil, nil
	}
	onProgress(0, total, false)
	var transferred int64
	lastEmit := time.Now()
	onRead = func(n int) {
		transferred += int64(n)
		now := time.Now()
		if now.Sub(lastEmit) >= 80*time.Millisecond {
			lastEmit = now
			onProgress(transferred, total, false)
		}
	}
	onFinalizing = func() {
		onProgress(total, total, true)
	}
	return onRead, onFinalizing
}

// UploadWithContext streams a local file to remoteDir with context cancellation and progress updates.
func (s *Service) UploadWithContext(
	ctx context.Context,
	sessionID, remoteDir, localPath string,
	onProgress func(transferred, total int64, finalizing bool),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := s.prepareUpload(ctx, sessionID, remoteDir, "", localPath, true)
	if err != nil {
		return err
	}
	onRead, onFinalizing := newThrottledProgress(plan.total, onProgress)
	return s.executeUpload(ctx, plan, onRead, onFinalizing)
}

// DownloadWithContext streams a remote file to localPath with context cancellation and progress updates.
func (s *Service) DownloadWithContext(
	ctx context.Context,
	sessionID, remotePath, localPath string,
	onProgress func(transferred, total int64, finalizing bool),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	plan, err := s.prepareDownload(ctx, sessionID, remotePath, localPath)
	if err != nil {
		return err
	}
	onRead, onFinalizing := newThrottledProgress(plan.total, onProgress)
	return s.executeDownload(ctx, plan, onRead, onFinalizing)
}

type localUploadItem struct {
	relParts  []string
	localPath string
	size      int64
}

type localUploadTree struct {
	dirs    [][]string
	files   []localUploadItem
	skipped int
}

// UploadPathTree uploads a home-bound local regular file or directory tree
// (max 2000 files, symlinks skipped) to remoteTarget (or session cwd +
// basename when remoteTarget is empty).
func (s *Service) UploadPathTree(ctx context.Context, sessionID, localPath, remoteTarget string) (TreeTransferResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TreeTransferResult{}, err
	}
	safe, err := localpathguard.ResolveExisting(localPath, s.home)
	if err != nil {
		return TreeTransferResult{}, err
	}
	info, err := os.Stat(safe)
	if err != nil {
		return TreeTransferResult{}, errf(apperror.Unknown, "Failed to inspect the local path")
	}
	if info.Mode().IsRegular() {
		plan, err := s.prepareUpload(ctx, sessionID, "", remoteTarget, localPath, remoteTarget == "")
		if err != nil {
			return TreeTransferResult{}, err
		}
		if err := s.executeUpload(ctx, plan, nil, nil); err != nil {
			return TreeTransferResult{}, err
		}
		return TreeTransferResult{
			FilesTransferred: 1,
			IsDirectory:      false,
			TargetPath:       plan.target,
		}, nil
	}
	if !info.IsDir() {
		return TreeTransferResult{}, errf(apperror.Unknown, "Upload source is not a regular file or directory")
	}

	tree, err := s.collectLocalUploadTree(ctx, safe)
	if err != nil {
		return TreeTransferResult{}, err
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return TreeTransferResult{}, err
	}
	targetName := remoteTarget
	if targetName == "" {
		targetName = filepath.Base(safe)
	}
	if targetName == "" || targetName == "/" {
		return TreeTransferResult{}, errf(apperror.Unknown, "Upload name is invalid")
	}
	joinedRoot := JoinRemote(cwd, targetName)
	if err := ensureRemoteDir(ss, client, joinedRoot); err != nil {
		return TreeTransferResult{}, err
	}
	remoteRoot, err := client.RealPath(joinedRoot)
	if err != nil {
		return TreeTransferResult{}, ss.mapErr(client, err)
	}
	for _, dirParts := range tree.dirs {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		remoteSub := joinRemoteParts(remoteRoot, dirParts)
		if err := ensureRemoteDir(ss, client, remoteSub); err != nil {
			return TreeTransferResult{}, err
		}
	}
	for _, item := range tree.files {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		target := joinRemoteParts(remoteRoot, item.relParts)
		localFile, err := os.Open(item.localPath)
		if err != nil {
			return TreeTransferResult{}, errf(apperror.Unknown, "Failed to open the local file")
		}
		plan := &uploadPlan{
			ss:      ss,
			client:  client,
			local:   localFile,
			name:    path.Base(target),
			target:  target,
			tmpName: path.Join(path.Dir(target), ".nodeshell-upload-"+s.uuid()),
			total:   item.size,
		}
		if err := s.executeUpload(ctx, plan, nil, nil); err != nil {
			return TreeTransferResult{}, err
		}
	}
	return TreeTransferResult{
		FilesTransferred: len(tree.files),
		Skipped:          tree.skipped,
		IsDirectory:      true,
		TargetPath:       remoteRoot,
	}, nil
}

func (s *Service) collectLocalUploadTree(ctx context.Context, rootSafe string) (*localUploadTree, error) {
	tree := &localUploadTree{}
	if err := s.walkLocalUploadDir(ctx, rootSafe, nil, 0, tree); err != nil {
		return nil, err
	}
	return tree, nil
}

func (s *Service) walkLocalUploadDir(ctx context.Context, dirSafe string, relParts []string, depth int, tree *localUploadTree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTreeDepth {
		return errf(apperror.Unknown, "Local directory tree is too deep")
	}
	if _, err := localpathguard.ResolveExisting(dirSafe, s.home); err != nil {
		return err
	}
	entries, err := os.ReadDir(dirSafe)
	if err != nil {
		return errf(apperror.Unknown, "Failed to read the local directory")
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		childPath := filepath.Join(dirSafe, name)
		linfo, err := os.Lstat(childPath)
		if err != nil {
			return errf(apperror.Unknown, "Failed to inspect the local path")
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			tree.skipped++
			continue
		}
		safeChild, err := localpathguard.ResolveExisting(childPath, s.home)
		if err != nil {
			return err
		}
		nextParts := append(append([]string(nil), relParts...), name)
		if linfo.IsDir() {
			tree.dirs = append(tree.dirs, nextParts)
			if err := s.walkLocalUploadDir(ctx, safeChild, nextParts, depth+1, tree); err != nil {
				return err
			}
			continue
		}
		if !linfo.Mode().IsRegular() {
			tree.skipped++
			continue
		}
		if len(tree.files)+1 > MaxDirectoryTransferFiles {
			return errf(apperror.Unknown, "Directory exceeds maximum transfer limit of %d files", MaxDirectoryTransferFiles)
		}
		tree.files = append(tree.files, localUploadItem{
			relParts:  nextParts,
			localPath: safeChild,
			size:      linfo.Size(),
		})
	}
	return nil
}

func joinRemoteParts(root string, parts []string) string {
	cur := root
	for _, p := range parts {
		cur = JoinRemote(cur, p)
	}
	return cur
}

func ensureRemoteDir(ss *Session, client sshclient.SFTPClient, remoteDir string) error {
	fi, err := client.Stat(remoteDir)
	if err == nil {
		if !isDir(fi) {
			return errf(apperror.Unknown, "Remote path is not a directory")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return ss.mapErr(client, err)
	}
	parent := path.Dir(remoteDir)
	if parent != remoteDir && parent != "/" && parent != "." {
		if err := ensureRemoteDir(ss, client, parent); err != nil {
			return err
		}
	}
	if err := client.Mkdir(remoteDir); err != nil {
		if fi2, err2 := client.Stat(remoteDir); err2 == nil && isDir(fi2) {
			return nil
		}
		return ss.mapErr(client, err)
	}
	return nil
}

type remoteDownloadItem struct {
	relParts   []string
	remotePath string
	size       int64
}

type remoteDownloadTree struct {
	dirs    [][]string
	files   []remoteDownloadItem
	skipped int
}

// DownloadPathTree downloads a remote regular file or directory tree (max 2000
// files, symlinks skipped) to a home-bound localPath.
func (s *Service) DownloadPathTree(ctx context.Context, sessionID, remotePath, localPath string) (TreeTransferResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return TreeTransferResult{}, err
	}
	ss, client, cwd, err := s.ensureSession(sessionID)
	if err != nil {
		return TreeTransferResult{}, err
	}
	remote := JoinRemote(cwd, remotePath)
	resolvedRemote, err := client.RealPath(remote)
	if err != nil {
		return TreeTransferResult{}, ss.mapErr(client, err)
	}
	fi, err := client.Stat(resolvedRemote)
	if err != nil {
		return TreeTransferResult{}, ss.mapErr(client, err)
	}
	if !isDir(fi) {
		plan, err := s.prepareDownload(ctx, sessionID, remotePath, localPath)
		if err != nil {
			return TreeTransferResult{}, err
		}
		if err := s.executeDownload(ctx, plan, nil, nil); err != nil {
			return TreeTransferResult{}, err
		}
		return TreeTransferResult{
			FilesTransferred: 1,
			IsDirectory:      false,
			TargetPath:       plan.safeTarget,
		}, nil
	}

	safeRoot, err := localpathguard.ResolveTarget(localPath, s.home)
	if err != nil {
		return TreeTransferResult{}, err
	}
	if stat, err := os.Stat(safeRoot); err == nil && !stat.IsDir() {
		return TreeTransferResult{}, errf(apperror.Unknown, "Target is not a directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return TreeTransferResult{}, errf(apperror.Unknown, "Failed to inspect the local target")
	}

	tree, err := s.collectRemoteDownloadTree(ctx, ss, client, resolvedRemote)
	if err != nil {
		return TreeTransferResult{}, err
	}
	if err := os.MkdirAll(safeRoot, 0o755); err != nil {
		return TreeTransferResult{}, errf(apperror.Unknown, "Failed to create the local directory")
	}
	for _, dirParts := range tree.dirs {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		localSub := filepath.Join(append([]string{safeRoot}, dirParts...)...)
		safeSub, err := localpathguard.ResolveTarget(localSub, s.home)
		if err != nil {
			return TreeTransferResult{}, err
		}
		if stat, err := os.Stat(safeSub); err == nil && !stat.IsDir() {
			return TreeTransferResult{}, errf(apperror.Unknown, "Target is not a directory")
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return TreeTransferResult{}, errf(apperror.Unknown, "Failed to inspect the local target")
		}
		if err := os.MkdirAll(safeSub, 0o755); err != nil {
			return TreeTransferResult{}, errf(apperror.Unknown, "Failed to create the local directory")
		}
	}
	for _, item := range tree.files {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		localFile := filepath.Join(append([]string{safeRoot}, item.relParts...)...)
		safeTarget, err := localpathguard.ResolveTarget(localFile, s.home)
		if err != nil {
			return TreeTransferResult{}, err
		}
		var existingPerm *os.FileMode
		if stat, err := os.Stat(safeTarget); err == nil {
			if stat.IsDir() {
				return TreeTransferResult{}, errf(apperror.Unknown, "Target is a directory")
			}
			perm := stat.Mode().Perm()
			existingPerm = &perm
		} else if !errors.Is(err, os.ErrNotExist) {
			return TreeTransferResult{}, errf(apperror.Unknown, "Failed to inspect the local target")
		}
		remoteFile, err := client.Open(item.remotePath)
		if err != nil {
			return TreeTransferResult{}, ss.mapErr(client, err)
		}
		plan := &downloadPlan{
			ss:           ss,
			client:       client,
			remoteFile:   remoteFile,
			name:         path.Base(item.remotePath),
			safeTarget:   safeTarget,
			existingPerm: existingPerm,
			total:        item.size,
		}
		if err := s.executeDownload(ctx, plan, nil, nil); err != nil {
			return TreeTransferResult{}, err
		}
	}
	return TreeTransferResult{
		FilesTransferred: len(tree.files),
		Skipped:          tree.skipped,
		IsDirectory:      true,
		TargetPath:       safeRoot,
	}, nil
}

func (s *Service) collectRemoteDownloadTree(ctx context.Context, ss *Session, client sshclient.SFTPClient, remoteRoot string) (*remoteDownloadTree, error) {
	tree := &remoteDownloadTree{}
	if err := s.walkRemoteDownloadDir(ctx, ss, client, remoteRoot, nil, 0, tree); err != nil {
		return nil, err
	}
	return tree, nil
}

func (s *Service) walkRemoteDownloadDir(ctx context.Context, ss *Session, client sshclient.SFTPClient, remoteDir string, relParts []string, depth int, tree *remoteDownloadTree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTreeDepth {
		return errf(apperror.Unknown, "Remote directory tree is too deep")
	}
	listed, err := client.ReadDir(remoteDir)
	if err != nil {
		return ss.mapErr(client, err)
	}
	for _, entry := range listed {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if name == "." || name == ".." {
			continue
		}
		if name == "" || strings.ContainsAny(name, "/\\\x00") {
			return errf(apperror.Unknown, "Remote entry name is invalid")
		}
		if isLink(entry) {
			tree.skipped++
			continue
		}
		nextParts := append(append([]string(nil), relParts...), name)
		childRemote := JoinRemote(remoteDir, name)
		if isDir(entry) {
			tree.dirs = append(tree.dirs, nextParts)
			if err := s.walkRemoteDownloadDir(ctx, ss, client, childRemote, nextParts, depth+1, tree); err != nil {
				return err
			}
			continue
		}
		if !entry.Mode().IsRegular() {
			tree.skipped++
			continue
		}
		if len(tree.files)+1 > MaxDirectoryTransferFiles {
			return errf(apperror.Unknown, "Directory exceeds maximum transfer limit of %d files", MaxDirectoryTransferFiles)
		}
		tree.files = append(tree.files, remoteDownloadItem{
			relParts:   nextParts,
			remotePath: childRemote,
			size:       entry.Size(),
		})
	}
	return nil
}

// resolveMutable resolves a remote path that may not exist yet (mkdir,
// rename target, upload target): realpath when it exists, otherwise
// realpath the parent and re-attach the leaf.
func resolveMutable(ss *Session, client sshclient.SFTPClient, joined string) (string, error) {
	resolved, err := client.RealPath(joined)
	if err == nil {
		return resolved, nil
	}
	parent := JoinRemote(joined, "..")
	absParent, err := client.RealPath(parent)
	if err != nil {
		ss.invalidateIfBroken(client, err)
		return "", errf(apperror.Unknown, "Failed to resolve the remote parent directory")
	}
	base := path.Base(joined)
	if base == "" || base == "/" || base == "." {
		return absParent, nil
	}
	return JoinRemote(absParent, base), nil
}

func entryFromListing(dir string, fi os.FileInfo) Entry {
	return Entry{
		Name:        fi.Name(),
		Path:        JoinRemote(dir, fi.Name()),
		IsDirectory: isDir(fi),
		Size:        fi.Size(),
		ModifyTime:  fi.ModTime().UnixMilli(),
	}
}

// isDir reports whether fi is a directory. pkg/sftp maps the raw SFTP mode
// bits (lstat-like from READDIR) onto os.FileMode, so symlinks and dirs are
// distinguishable without touching the raw FileStat.
func isDir(fi os.FileInfo) bool { return fi.IsDir() }

// isLink reports whether fi is a symlink.
func isLink(fi os.FileInfo) bool { return fi.Mode()&os.ModeSymlink != 0 }

// mapRemoteErr converts a pkg/sftp failure into a coded Error. Messages stay
// generic — a raw status, transport or local-path error can carry a path or
// remote path text, so nothing about the remote layout (or a local absolute
// path from an os.PathError on the download path) is echoed to the frontend.
func mapRemoteErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return errf(apperror.Unknown, "Remote path does not exist")
	case errors.Is(err, os.ErrPermission):
		return errf(apperror.Unknown, "Permission denied")
	case errors.Is(err, io.EOF):
		return errf(apperror.Unknown, "Remote connection ended")
	}
	return errf(apperror.Unknown, "Remote operation failed")
}
