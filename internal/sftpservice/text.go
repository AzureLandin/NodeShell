package sftpservice

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"path"
	"unicode/utf8"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sshclient"
)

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
	if !eof {
		// Check at most the three bytes that could start an incomplete rune.
		for i := len(data) - 1; i >= max(0, len(data)-utf8.UTFMax+1); i-- {
			if !utf8.RuneStart(data[i]) {
				continue
			}
			if !utf8.FullRune(data[i:]) {
				if i == 0 {
					return ReadRangeResult{}, errf(apperror.Unknown, "Length is too small for the next UTF-8 character")
				}
				data = data[:i]
				end = start + int64(len(data))
			}
			break
		}
	}
	if looksBinary(data, start > 0) {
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
func looksBinary(buf []byte, trimLeading bool) bool {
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
	remaining := invalidFlags[start:]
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
