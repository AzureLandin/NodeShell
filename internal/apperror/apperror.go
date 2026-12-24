// Package apperror defines the machine-readable error codes that cross the
// Wails IPC boundary and the formatter that encodes them, so the frontend can
// map a rejected call back onto AppError.code.
package apperror

import (
	"errors"
	"fmt"
)

// Codes are the stable identifiers the frontend recognises (SSH_CODES in
// src/shared/ipc-error.ts is the authoritative list). Domain errors carry one
// of these; anything else collapses to Unknown before crossing IPC.
const (
	ConfigReadFailed  = "CONFIG_READ_FAILED"
	ConfigWriteFailed = "CONFIG_WRITE_FAILED"

	// Reserved for the SSH task (T-series); already defined frontend-side.
	ConnectionRefused = "CONNECTION_REFUSED"
	Timeout           = "TIMEOUT"
	AuthFailed        = "AUTH_FAILED"
	HostUnreachable   = "HOST_UNREACHABLE"
	HostKeyChanged    = "HOST_KEY_CHANGED"
	HostKeyUnknown    = "HOST_KEY_UNKNOWN"
	SessionNotFound   = "SESSION_NOT_FOUND"
	McpSessionLimit   = "MCP_SESSION_LIMIT"
	Cancelled         = "CANCELLED"

	// HostNotFound is the DNS-resolution failure code (HOST_NOT_FOUND).
	HostNotFound = "HOST_NOT_FOUND"

	// PermissionDenied is a rejected sensitive tool call (agent or MCP).
	PermissionDenied = "PERMISSION_DENIED"

	Unknown = "UNKNOWN"
)

// Coded is implemented by error types that carry a stable machine-readable
// code across the IPC boundary (hosts.Error, settings.Error, future SSH
// errors). ErrorCode is a method, not the Code field, so a field of the same
// name does not collide.
type Coded interface {
	ErrorCode() string
}

// Error is a general coded domain error with an optional wrapped cause.
type Error struct {
	Code    string
	Message string
	cause   error
}

func (e *Error) Error() string { return e.Message }

func (e *Error) ErrorCode() string { return e.Code }

func (e *Error) Unwrap() error { return e.cause }

// New returns a coded Error with code and message.
func New(code, msg string) error {
	return &Error{Code: code, Message: msg}
}

// Errorf returns a coded Error with a formatted message.
func Errorf(code, format string, args ...any) error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// Wrap returns a coded Error wrapping cause.
func Wrap(code, msg string, cause error) error {
	return &Error{Code: code, Message: msg, cause: cause}
}

// CodeOf extracts the machine-readable error code from err, or "" if err is
// nil or does not implement Coded.
func CodeOf(err error) string {
	var coded Coded
	if errors.As(err, &coded) {
		return coded.ErrorCode()
	}
	return ""
}

// Format encodes err for the Wails frontend as
// "NODESHELL_ERR:<CODE>:<message>", which parseIpcThrownError in
// src/shared/ipc-error.ts splits back into code and message. The message part
// is passed through verbatim (colons included); the code is taken from a
// whitelist so arbitrary text can never be injected as a code.
func Format(err error) any {
	if err == nil {
		return "NODESHELL_ERR:" + Unknown + ":Unknown error"
	}
	return "NODESHELL_ERR:" + SafeCode(err) + ":" + err.Error()
}

// SafeCodeString returns code when it is in the frontend whitelist, or
// Unknown otherwise.
func SafeCodeString(code string) string {
	if !knownCode(code) {
		return Unknown
	}
	return code
}

// SafeCode returns err's machine-readable code when it is in the frontend
// whitelist, or Unknown for nil, uncoded, or unrecognised errors. It never
// returns raw error text.
func SafeCode(err error) string {
	return SafeCodeString(CodeOf(err))
}

// knownCode reports whether code is in the frontend-recognised whitelist.
func knownCode(code string) bool {
	switch code {
	case ConfigReadFailed, ConfigWriteFailed,
		ConnectionRefused, Timeout, AuthFailed, HostUnreachable,
		HostKeyChanged, HostKeyUnknown, HostNotFound, SessionNotFound, McpSessionLimit,
		Cancelled, PermissionDenied, Unknown:
		return true
	}
	return false
}
