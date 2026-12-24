package sftpservice

import (
	"os"
	"path"
	"sort"
	"strings"
	"sync"

	"nodeshell/internal/apperror"
	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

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

// IsLocalDirectory safely determines whether MCP should use tree upload.
func (s *Service) IsLocalDirectory(path string) bool {
	f, _, info, err := localpathguard.OpenExisting(path, s.home)
	if err != nil {
		return false
	}
	_ = f.Close()
	return info.IsDir()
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
