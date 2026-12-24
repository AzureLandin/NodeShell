package sftpservice

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"nodeshell/internal/apperror"
	"nodeshell/internal/localpathguard"
	"nodeshell/internal/sshclient"
)

type localUploadItem struct {
	relParts []string
	info     os.FileInfo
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
	if localPath == "" {
		return TreeTransferResult{}, errf(apperror.Unknown, "local path is required")
	}
	boundary, err := localpathguard.OpenHome(s.home)
	if err != nil {
		return TreeTransferResult{}, err
	}
	defer boundary.Close()
	local, safe, info, err := boundary.OpenExisting(localPath)
	if err != nil {
		return TreeTransferResult{}, err
	}
	if info.Mode().IsRegular() {
		name := remoteTarget
		if name == "" {
			name = filepath.Base(safe)
		}
		plan, err := s.openUploadTarget(sessionID, "", name, local, info.Size())
		if err != nil {
			return TreeTransferResult{}, err
		}
		if err := s.executeUpload(ctx, plan, nil, nil); err != nil {
			return TreeTransferResult{}, err
		}
		return TreeTransferResult{FilesTransferred: 1, TargetPath: plan.target}, nil
	}
	_ = local.Close()
	if !info.IsDir() {
		return TreeTransferResult{}, errf(apperror.Unknown, "Upload source is not a regular file or directory")
	}
	root, err := boundary.OpenTree(safe, info)
	if err != nil {
		return TreeTransferResult{}, err
	}
	defer root.Close()
	tree := &localUploadTree{}
	if err := s.walkLocalUploadDir(ctx, root, nil, 0, tree); err != nil {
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
		localFile, info, err := localpathguard.OpenTreeFile(root, filepath.Join(item.relParts...), item.info)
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
			total:   info.Size(),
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

func (s *Service) walkLocalUploadDir(ctx context.Context, root *os.Root, relParts []string, depth int, tree *localUploadTree) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if depth > maxTreeDepth {
		return errf(apperror.Unknown, "Local directory tree is too deep")
	}
	dir := filepath.Join(relParts...)
	if dir == "" {
		dir = "."
	}
	f, err := root.Open(dir)
	if err != nil {
		return errf(apperror.Unknown, "Failed to read the local directory")
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return errf(apperror.Unknown, "Failed to read the local directory")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		next := append(append([]string(nil), relParts...), entry.Name())
		info, err := root.Lstat(filepath.Join(next...))
		if err != nil {
			return errf(apperror.Unknown, "Failed to inspect the local path")
		}
		switch {
		case info.IsDir():
			tree.dirs = append(tree.dirs, next)
			if err := s.walkLocalUploadDir(ctx, root, next, depth+1, tree); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if len(tree.files) >= MaxDirectoryTransferFiles {
				return errf(apperror.Unknown, "Directory exceeds maximum transfer limit of %d files", MaxDirectoryTransferFiles)
			}
			tree.files = append(tree.files, localUploadItem{relParts: next, info: info})
		default:
			tree.skipped++
		}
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

	if localPath == "" {
		return TreeTransferResult{}, errf(apperror.Unknown, "local path is required")
	}
	root, err := localpathguard.OpenHome(s.home)
	if err != nil {
		return TreeTransferResult{}, err
	}
	defer root.Close()
	rel, safeRoot, err := root.TargetPath(localPath)
	if err != nil {
		return TreeTransferResult{}, err
	}
	tree, err := s.collectRemoteDownloadTree(ctx, ss, client, resolvedRemote)
	if err != nil {
		return TreeTransferResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return TreeTransferResult{}, err
	}
	if err := root.MkdirAll(rel); err != nil {
		return TreeTransferResult{}, err
	}
	for _, parts := range tree.dirs {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		if err := root.MkdirAll(filepath.Join(rel, filepath.Join(parts...))); err != nil {
			return TreeTransferResult{}, err
		}
	}
	for _, item := range tree.files {
		if err := ctx.Err(); err != nil {
			return TreeTransferResult{}, err
		}
		suffix := filepath.Join(item.relParts...)
		plan, err := prepareLocalDownload(root, filepath.Join(rel, suffix), filepath.Join(safeRoot, suffix), ss, client, item.remotePath, item.size)
		if err != nil {
			return TreeTransferResult{}, err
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
