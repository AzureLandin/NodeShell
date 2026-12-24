package sftpservice

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sshclient"
)

// TestListMkdirRenameChdirCwd drives the directory operations over the real
// SFTP protocol: initial cwd resolves to the server root, mkdir creates,
// list sorts dirs first, chdir + cwd track the new directory, rename moves.
func TestListMkdirRenameChdirCwd(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	// Initial cwd is the realpath of the server root.
	cwd, err := svc.Cwd(sid)
	if err != nil {
		t.Fatalf("Cwd: %v", err)
	}
	if !strings.Contains(cwd, filepath.ToSlash(filepath.Base(root))) {
		t.Fatalf("initial cwd %q does not contain the server root %q", cwd, root)
	}

	if err := svc.Mkdir(sid, "docs"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := svc.Mkdir(sid, "alpha"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	entries, err := svc.List(sid, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 2 || !entries[0].IsDirectory || !entries[1].IsDirectory {
		t.Fatalf("List = %+v, want two directories sorted first", entries)
	}
	if entries[0].Name != "alpha" || entries[1].Name != "docs" {
		t.Fatalf("List order = [%s %s], want [alpha docs]", entries[0].Name, entries[1].Name)
	}
	if !strings.HasPrefix(entries[0].Path, "/") {
		t.Fatalf("entry path %q must be POSIX-absolute", entries[0].Path)
	}

	next, err := svc.Chdir(sid, "docs")
	if err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	got, err := svc.Cwd(sid)
	if err != nil {
		t.Fatalf("Cwd: %v", err)
	}
	if got != next {
		t.Fatalf("Cwd after chdir = %q, want %q", got, next)
	}
	if !strings.HasSuffix(got, "/docs") {
		t.Fatalf("cwd after chdir = %q, want suffix /docs", got)
	}

	// Rename under the new cwd.
	if err := svc.Mkdir(sid, "x"); err != nil {
		t.Fatalf("Mkdir x: %v", err)
	}
	if err := svc.Rename(sid, "x", "y"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	entries, err = svc.List(sid, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "y" {
		t.Fatalf("List after rename = %+v, want [y]", entries)
	}
}

// TestRemoveRecursive deletes a nested tree and a single file; the root
// directory itself survives.
func TestRemoveRecursive(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if err := svc.Mkdir(sid, "tree"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := svc.Mkdir(sid, "tree/sub"); err != nil {
		t.Fatalf("Mkdir sub: %v", err)
	}
	if err := svc.Mkdir(sid, "tree/sub/deep"); err != nil {
		t.Fatalf("Mkdir deep: %v", err)
	}
	// The test server maps the SFTP root onto the real local root, so a file
	// written deep inside the tree is a remote leaf for the recursion.
	writeLocal(t, filepath.Join(root, "tree", "sub", "deep", "leaf.txt"), "leaf")

	if err := svc.Remove(sid, "tree"); err != nil {
		t.Fatalf("Remove tree: %v", err)
	}
	entries, err := svc.List(sid, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("List after remove = %+v, want empty", entries)
	}
	if _, err := os.Stat(filepath.Join(root, "tree")); !os.IsNotExist(err) {
		t.Fatalf("remote tree still exists locally: %v", err)
	}
}

// TestRemoveRejectsRootAndCwd guards the delete boundary: "/", ".", ".." and
// empty names are refused, and a name that would escape the cwd is refused.
func TestRemoveRejectsRootAndCwd(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	for _, bad := range []string{"", ".", "..", "/"} {
		if err := svc.Remove(sid, bad); err == nil {
			t.Fatalf("Remove(%q) must be rejected", bad)
		}
	}
	if err := svc.Remove(sid, ".."); err == nil {
		t.Fatal("Remove(..) must be rejected (escapes cwd)")
	}
}

// TestRemoveRejectsCwdAliases: names that normalise to the current directory
// ("./", "x/..") must be refused before any deletion — a destructive
// recursion over cwd would otherwise erase the whole directory.
func TestRemoveRejectsCwdAliases(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"
	if err := svc.Mkdir(sid, "keep"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	for _, bad := range []string{"./", "x/.."} {
		if err := svc.Remove(sid, bad); err == nil {
			t.Fatalf("Remove(%q) must be rejected (normalises to cwd)", bad)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "keep")); err != nil {
		t.Fatalf("cwd contents deleted by a rejected remove: %v", err)
	}
}

// TestRemoveSymlinkNotFollowed proves a symlink to a directory is unlinked,
// never recursed into — the link target survives.
func TestRemoveSymlinkNotFollowed(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	if err := svc.Mkdir(sid, "real"); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	writeLocal(t, filepath.Join(root, "real", "precious.txt"), "keep")
	makeLocalSymlink(t, filepath.Join(root, "real"), filepath.Join(root, "link"))
	// The listing shows "link" as a symlink followed to a directory.
	entries, err := svc.List(sid, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var linkFound bool
	for _, e := range entries {
		if e.Name == "link" {
			linkFound = true
			if !e.IsDirectory {
				t.Fatalf("symlink to dir must list as a directory, got %+v", e)
			}
		}
	}
	if !linkFound {
		t.Fatal("symlink entry not listed")
	}

	if err := svc.Remove(sid, "link"); err != nil {
		t.Fatalf("Remove link: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "real", "precious.txt")); err != nil {
		t.Fatalf("symlink target contents were removed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("symlink itself must be gone, got %v", err)
	}
}

// TestMapRemoteErrNoPathLeak: the unclassified fallback message must be
// fixed and generic — never err.Error(), which can carry a local absolute
// path or remote path text (e.g. an os.PathError from a local io.Copy on the
// download path).
func TestMapRemoteErrNoPathLeak(t *testing.T) {
	secretAbs := filepath.Join(string(os.PathSeparator), "Users", "alice", "Documents", "private", "id_rsa")
	remoteText := "/srv/secret/deploy.key"
	err := &os.PathError{Op: "read", Path: secretAbs, Err: errors.New(remoteText)}
	msg := mapRemoteErr(err).Error()
	for _, leak := range []string{secretAbs, "alice", "private", remoteText} {
		if strings.Contains(msg, leak) {
			t.Fatalf("mapRemoteErr message %q leaks %q", msg, leak)
		}
	}
}

// TestMapRemoteErrClassified pins the classified mappings and the generic
// fallback wording.
func TestMapRemoteErrClassified(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{os.ErrNotExist, "Remote path does not exist"},
		{os.ErrPermission, "Permission denied"},
		{io.EOF, "Remote connection ended"},
		{errors.New("opaque transport failure"), "Remote operation failed"},
	}
	for _, c := range cases {
		if msg := mapRemoteErr(c.err).Error(); msg != c.want {
			t.Errorf("mapRemoteErr(%v) = %q, want %q", c.err, msg, c.want)
		}
	}
}

type deepTreeClient struct {
	*fakeClient
}

func (c *deepTreeClient) RealPath(p string) (string, error) { return p, nil }

func (c *deepTreeClient) ReadDir(p string) ([]os.FileInfo, error) {
	return []os.FileInfo{fakeInfo{dir: true}}, nil
}

func TestRemovePathDepthLimit(t *testing.T) {
	opener := openerFunc(func(string) (sshclient.SFTPClient, error) {
		return &deepTreeClient{fakeClient: &fakeClient{id: 1}}, nil
	})
	svc := New(Deps{Opener: opener, Home: t.TempDir()})
	err := svc.Remove("s1", "loop")
	if err == nil {
		t.Fatal("expected Remove to fail when depth exceeds maxRemoveDepth")
	}
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) || coded.ErrorCode() != apperror.Unknown {
		t.Fatalf("err = %v, want coded UNKNOWN error", err)
	}
}

func TestListConcurrentSymlinksAndBrokenLink(t *testing.T) {
	root := t.TempDir()
	svc, _ := newTestService(t, root, t.TempDir(), false)
	const sid = "s1"

	realDir := filepath.Join(root, "target-dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatalf("mkdir target-dir: %v", err)
	}
	realFile := filepath.Join(root, "target-file.txt")
	writeLocal(t, realFile, "hello")

	// Create > maxListStatConcurrency (8) symlinks: dirs, files, and broken links.
	for i := 0; i < 4; i++ {
		makeLocalSymlink(t, realDir, filepath.Join(root, fmt.Sprintf("z-dir-link-%02d", i)))
		makeLocalSymlink(t, realFile, filepath.Join(root, fmt.Sprintf("a-file-link-%02d", i)))
		makeLocalSymlink(t, filepath.Join(root, fmt.Sprintf("missing-%02d", i)), filepath.Join(root, fmt.Sprintf("b-broken-link-%02d", i)))
	}

	entries, err := svc.List(sid, "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	// Expect 1 real dir + 4 dir symlinks = 5 directories first,
	// then 1 real file + 4 file symlinks + 4 broken symlinks = 9 non-directories.
	if len(entries) != 14 {
		t.Fatalf("List count = %d, want 14 (%+v)", len(entries), entries)
	}
	for i := 0; i < 5; i++ {
		if !entries[i].IsDirectory {
			t.Fatalf("entry[%d] = %+v, want directory sorted first", i, entries[i])
		}
	}
	for i := 5; i < len(entries); i++ {
		if entries[i].IsDirectory {
			t.Fatalf("entry[%d] = %+v, want non-directory after directories", i, entries[i])
		}
	}
	// Check deterministic alphabetical order within both groups.
	for i := 1; i < 5; i++ {
		if entries[i-1].Name >= entries[i].Name {
			t.Fatalf("dirs not sorted: %s >= %s", entries[i-1].Name, entries[i].Name)
		}
	}
	for i := 6; i < len(entries); i++ {
		if entries[i-1].Name >= entries[i].Name {
			t.Fatalf("files not sorted: %s >= %s", entries[i-1].Name, entries[i].Name)
		}
	}
}

type badNameDirClient struct {
	*fakeClient
	entryName string
}

type namedInfo struct {
	fakeInfo
	name string
}

func (n namedInfo) Name() string { return n.name }

func (c *badNameDirClient) RealPath(p string) (string, error) { return p, nil }

func (c *badNameDirClient) Stat(string) (os.FileInfo, error) { return fakeInfo{dir: true}, nil }

func (c *badNameDirClient) ReadDir(string) ([]os.FileInfo, error) {
	return []os.FileInfo{namedInfo{fakeInfo: fakeInfo{dir: false}, name: c.entryName}}, nil
}
