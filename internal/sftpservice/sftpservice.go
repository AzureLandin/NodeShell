// Package sftpservice owns the per-session SFTP file operations: list, cwd,
// chdir, mkdir, rename, recursive remove, upload and download with transfer
// progress events, plus capped text read/write for MCP and the GUI editor.
// Remote paths are POSIX-normalised with the path package; local paths
// (upload sources, download targets) are checked against the user home
// directory through localpathguard. It depends only on the sshclient SFTP
// surface and a session resolver — never on Wails or the sessions package.
package sftpservice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"nodeshell/internal/apperror"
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
	Opener      SFTPOpener
	Sink        EventSink
	Home        string
	UUID        func() string
	OpenTimeout time.Duration // first subsystem open and remote cwd lookup
}

// Service owns one lazily-created, reused SFTP client per session plus the
// session's current remote working directory.
type Service struct {
	opener      SFTPOpener
	sink        EventSink
	home        string
	uuid        func() string
	mu          sync.Mutex
	sessions    map[string]*Session
	openTimeout time.Duration
	requestCtx  context.Context
}

// New builds a Service.
func New(d Deps) *Service {
	if d.Sink == nil {
		d.Sink = nopSink{}
	}
	if d.UUID == nil {
		d.UUID = uuid.NewString
	}
	if d.OpenTimeout <= 0 {
		d.OpenTimeout = 15 * time.Second
	}
	return &Service{
		opener:      d.Opener,
		sink:        d.Sink,
		home:        d.Home,
		uuid:        d.UUID,
		sessions:    map[string]*Session{},
		openTimeout: d.OpenTimeout,
	}
}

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
