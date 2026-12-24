package mcpcli

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"

	"nodeshell/internal/apperror"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/sshclient"
)

// Tool is one MCP tool definition served by tools/list (T1.7.4).
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// HostDTO is the list_hosts row (exactly the TS shape; no secrets).
type HostDTO struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	Username         string `json:"username"`
	AuthMethod       string `json:"authMethod"`
	CredentialsSaved bool   `json:"credentialsSaved"`
}

// SessionDTO is one list_sessions row.
type SessionDTO struct {
	SessionID string `json:"sessionId"`
	HostID    string `json:"hostId"`
	Title     string `json:"title"`
}

// ConnectResult is the connect_host result.
type ConnectResult struct {
	SessionID string `json:"sessionId"`
	Title     string `json:"title"`
}

// OkSession is the disconnect_session result.
type OkSession struct {
	OK        bool   `json:"ok"`
	SessionID string `json:"sessionId"`
}

// SftpListResult is the sftp_list result.
type SftpListResult struct {
	Cwd     string              `json:"cwd"`
	Entries []sftpservice.Entry `json:"entries"`
}

// SftpReadResult is the sftp_read result (resolved path + content, with
// optional range metadata when offset/length is supplied).
type SftpReadResult struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	Offset     *int64 `json:"offset,omitempty"`
	End        *int64 `json:"end,omitempty"`
	TotalSize  *int64 `json:"totalSize,omitempty"`
	NextOffset *int64 `json:"nextOffset,omitempty"`
	EOF        *bool  `json:"eof,omitempty"`
}

// SftpWriteResult is the sftp_write result (resolved path).
type SftpWriteResult struct {
	OK   bool   `json:"ok"`
	Path string `json:"path"`
}

// SftpUploadResult is the sftp_upload result; RemoteName is omitted when the
// caller did not provide one.
type SftpUploadResult struct {
	OK               bool    `json:"ok"`
	LocalPath        string  `json:"localPath"`
	RemoteName       *string `json:"remoteName,omitempty"`
	RemotePath       string  `json:"remotePath,omitempty"`
	FilesTransferred *int    `json:"filesTransferred,omitempty"`
	Skipped          *int    `json:"skipped,omitempty"`
	IsDirectory      *bool   `json:"isDirectory,omitempty"`
}

// SftpDownloadResult is the sftp_download result.
type SftpDownloadResult struct {
	OK               bool   `json:"ok"`
	RemotePath       string `json:"remotePath"`
	LocalPath        string `json:"localPath"`
	FilesTransferred *int   `json:"filesTransferred,omitempty"`
	Skipped          *int   `json:"skipped,omitempty"`
	IsDirectory      *bool  `json:"isDirectory,omitempty"`
}

// JobStartResult is the job_start result.
type JobStartResult struct {
	OK      bool   `json:"ok"`
	JobID   string `json:"jobId"`
	Message string `json:"message"`
}

// Tool definitions: names, descriptions and inputSchemas are byte-compatible
// with src/main/mcp-server.ts (zod v4-mini toJSONSchema, draft-07). The
// schema literals are captured from the installed SDK; parsing them at each
// Tools() call keeps the JSON exact.
func Tools() []Tool {
	return []Tool{
		{
			Name:        "list_hosts",
			Description: "List saved SSH hosts (no secrets).",
			InputSchema: mustSchema(`{"type":"object"}`),
		},
		{
			Name:        "list_sessions",
			Description: "List active MCP SSH sessions opened by this server process.",
			InputSchema: mustSchema(`{"type":"object"}`),
		},
		{
			Name:        "connect_host",
			Description: "Connect to a saved host and open an SSH session for commands/SFTP.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"hostId":{"type":"string","description":"Host id from list_hosts"},"password":{"description":"Override password if not saved","type":"string"},"acceptHostKey":{"description":"Accept and store a new or changed host key. Default false — set true only after verifying the fingerprint.","type":"boolean"},"expectedFingerprint":{"description":"Verified fingerprint, required when acceptHostKey is true. Accepts SHA256:... or bare base64.","type":"string"}},"required":["hostId"]}`),
		},
		{
			Name:        "disconnect_session",
			Description: "Disconnect an active MCP SSH session.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"}},"required":["sessionId"]}`),
		},
		{
			Name:        "run_command",
			Description: "Run a non-interactive command on the remote host via SSH exec (not PTY).",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"command":{"type":"string","description":"Shell command to execute"},"directory":{"type":"string","description":"Working directory for command execution"},"timeoutMs":{"type":"integer","exclusiveMinimum":0,"maximum":300000},"maxOutputBytes":{"type":"integer","exclusiveMinimum":0,"maximum":104857600,"description":"Maximum combined stdout/stderr bytes to capture (default 10485760)"}},"required":["sessionId","command"]}`),
		},
		{
			Name:        "sftp_list",
			Description: "List a remote directory. If path is given, chdir there first for this session.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"path":{"description":"Remote directory path (absolute or relative)","type":"string"}},"required":["sessionId"]}`),
		},
		{
			Name:        "sftp_read",
			Description: "Read a remote text file (max 512KB).",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"path":{"type":"string"},"offset":{"type":"integer","minimum":0,"description":"Byte offset to start reading from"},"length":{"type":"integer","exclusiveMinimum":0,"maximum":524288,"description":"Maximum bytes to read (default 65536, max 524288)"}},"required":["sessionId","path"]}`),
		},
		{
			Name:        "sftp_write",
			Description: "Write UTF-8 text to a remote file (creates/overwrites).",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"path":{"type":"string"},"content":{"type":"string"},"append":{"type":"boolean","description":"Append to the file instead of overwriting"},"mode":{"type":"integer","minimum":0,"maximum":4095,"description":"POSIX file permission bits for newly created files (0-4095)"}},"required":["sessionId","path","content"]}`),
		},
		{
			Name:        "sftp_upload",
			Description: "Upload a local file or directory (max 2000 files, symlinks skipped) under the user home directory to the remote host.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"localPath":{"type":"string","description":"Absolute local path under the user home directory"},"remoteName":{"type":"string"},"remotePath":{"type":"string","description":"Target remote path (absolute or relative to cwd); takes precedence over remoteName"}},"required":["sessionId","localPath"]}`),
		},
		{
			Name:        "sftp_download",
			Description: "Download a remote file or directory (max 2000 files, symlinks skipped) to a local path under the user home directory.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"remotePath":{"type":"string"},"localPath":{"type":"string","description":"Absolute local path under the user home directory"}},"required":["sessionId","remotePath","localPath"]}`),
		},
		{
			Name:        "job_start",
			Description: "Start a long-running command in the background on the remote host and return a job id immediately. Use job_status to read its output and exit code, job_kill to stop it.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"command":{"type":"string","description":"Command to run in the background"},"directory":{"type":"string","description":"Working directory for the command"}},"required":["sessionId","command"]}`),
		},
		{
			Name:        "job_status",
			Description: "Show state (running/exited/killed/lost), exit code, elapsed time and output of a background job.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"jobId":{"type":"string","description":"Job id returned by job_start"},"offset":{"type":"integer","minimum":0,"description":"Byte offset to read output from (omit for tail mode)"},"tailBytes":{"type":"integer","exclusiveMinimum":0,"description":"Without offset: trailing bytes of output to show (default 8192)"},"maxBytes":{"type":"integer","exclusiveMinimum":0,"maximum":524288,"description":"Maximum output bytes to return in one call (default 65536, max 524288)"}},"required":["sessionId","jobId"]}`),
		},
		{
			Name:        "job_kill",
			Description: "Stop a running background job (SIGTERM, then SIGKILL after 5s), including its child processes.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"jobId":{"type":"string","description":"Job id returned by job_start"}},"required":["sessionId","jobId"]}`),
		},
		{
			Name:        "job_list",
			Description: "List recent background jobs on the remote host with their state. Finished jobs are pruned after 7 days.",
			InputSchema: mustSchema(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","properties":{"sessionId":{"type":"string"},"limit":{"type":"integer","minimum":1,"maximum":100,"description":"Maximum jobs to list (default 20)"}},"required":["sessionId"]}`),
		},
	}
}

// mustSchema parses an embedded tool-schema literal. The literals are
// compile-time constants, so a parse failure is a programming error.
func mustSchema(s string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		panic("mcpcli: invalid tool schema literal: " + err.Error())
	}
	return m
}

// Call dispatches a tool invocation with default CallOpts (SourceMCP).
func (r *Runtime) Call(ctx context.Context, name string, args map[string]any) (any, error) {
	return r.CallWith(ctx, name, args, CallOpts{})
}

// CallWith dispatches a tool invocation. args is the parsed JSON object (extra
// fields are ignored, like the SDK's zod strip); validation errors are coded
// errors and never panic. Business errors keep their stable codes for the
// server to format, and no message embeds a password or a path.
func (r *Runtime) CallWith(ctx context.Context, name string, args map[string]any, opts CallOpts) (any, error) {
	h, ok := toolHandlers[name]
	if !ok {
		return nil, &Error{Code: apperror.Unknown, Message: fmt.Sprintf("Unknown tool: %s", name)}
	}
	return h(r, ctx, args, opts)
}

type toolHandler func(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error)

var toolHandlers = map[string]toolHandler{
	"list_hosts":         handleListHosts,
	"list_sessions":      handleListSessions,
	"connect_host":       handleConnectHost,
	"disconnect_session": handleDisconnectSession,
	"run_command":        handleRunCommand,
	"sftp_list":          handleSftpList,
	"sftp_read":          handleSftpRead,
	"sftp_write":         handleSftpWrite,
	"sftp_upload":        handleSftpUpload,
	"sftp_download":      handleSftpDownload,
	"job_start":          handleJobStart,
	"job_status":         handleJobStatus,
	"job_kill":           handleJobKill,
	"job_list":           handleJobList,
}

func handleListHosts(r *Runtime, _ context.Context, _ map[string]any, _ CallOpts) (any, error) {
	return r.ListHosts()
}

func handleListSessions(r *Runtime, _ context.Context, _ map[string]any, _ CallOpts) (any, error) {
	return r.ListSessions(), nil
}

func handleConnectHost(r *Runtime, ctx context.Context, args map[string]any, _ CallOpts) (any, error) {
	const name = "connect_host"
	hostID, err := argString(args, "hostId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	password, err := argStringOpt(args, "password")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	acceptHostKey, err := argBoolOpt(args, "acceptHostKey")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	fp, err := argStringOpt(args, "expectedFingerprint")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if _, supplied := args["expectedFingerprint"]; (supplied || acceptHostKey) && sshclient.NormalizeFingerprint(fp) == "" {
		return nil, toolArgError(name, fmt.Errorf("expectedFingerprint must contain a verified fingerprint"))
	}
	return r.ConnectHost(ctx, hostID, sessions.ConnectOptions{Password: password, AcceptHostKey: acceptHostKey, ExpectedFingerprint: fp})
}

func handleDisconnectSession(r *Runtime, _ context.Context, args map[string]any, _ CallOpts) (any, error) {
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError("disconnect_session", err)
	}
	r.DisconnectSession(sessionID)
	return OkSession{OK: true, SessionID: sessionID}, nil
}

func handleRunCommand(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "run_command"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	command, err := argString(args, "command")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	directory, err := argStringOpt(args, "directory")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	timeoutMs, _, err := argIntOptRange(args, "timeoutMs", DefaultCommandTimeoutMs, MinCommandTimeoutMs, MaxCommandTimeoutMs)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	maxOutputBytes, _, err := argIntOptRange(args, "maxOutputBytes", DefaultCommandMaxOutputBytes, MinCommandMaxOutputBytes, MaxCommandMaxOutputBytes)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	// User-consent only. MCP external mode has nil Auth and skips this
	// prompt; RunCommand still validates the session, timeout and cancel.
	if err := r.authorize(ctx, opts, name, sessionID, permission.Truncate(command), ""); err != nil {
		return nil, err
	}
	return r.RunCommandWithOptions(ctx, sessionID, command, RunCommandOptions{
		Directory:      directory,
		TimeoutMs:      timeoutMs,
		MaxOutputBytes: int(maxOutputBytes),
	})
}

func handleSftpList(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "sftp_list"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remotePath, err := argStringOpt(args, "path")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	return r.sftpList(ctx, sessionID, remotePath, !opts.NoChdir)
}

func handleSftpRead(r *Runtime, ctx context.Context, args map[string]any, _ CallOpts) (any, error) {
	const name = "sftp_read"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remotePath, err := argString(args, "path")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	offset, hasOffset, err := argIntOptRange(args, "offset", 0, 0, math.MaxInt64)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	length, hasLength, err := argIntOptRange(args, "length", DefaultReadRangeBytes, 1, MaxFileBytes)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if !hasOffset && !hasLength {
		return r.SftpRead(ctx, sessionID, remotePath)
	}
	return r.SftpReadRange(ctx, sessionID, remotePath, offset, length)
}

func handleSftpWrite(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "sftp_write"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remotePath, err := argString(args, "path")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	content, err := argString(args, "content")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	appendMode, err := argBoolOpt(args, "append")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	modeVal, hasMode, err := argIntOptRange(args, "mode", 0, 0, 0o7777)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	detail := fmt.Sprintf("%d bytes", len(content))
	if err := r.authorize(ctx, opts, name, sessionID, remotePath, detail); err != nil {
		return nil, err
	}
	if !appendMode && !hasMode {
		// SftpWrite still enforces the remote size cap and session lookup.
		return r.SftpWrite(ctx, sessionID, remotePath, content)
	}
	var writeOpts sftpservice.WriteTextOptions
	writeOpts.Append = appendMode
	if hasMode {
		m := os.FileMode(modeVal)
		writeOpts.Mode = &m
	}
	return r.SftpWriteWithOptions(ctx, sessionID, remotePath, content, writeOpts)
}

func handleSftpUpload(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "sftp_upload"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	localPath, err := argString(args, "localPath")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remoteName, err := argStringOpt(args, "remoteName")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remotePath, err := argStringOpt(args, "remotePath")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	detail := remoteName
	if remotePath != "" {
		detail = remotePath
	}
	if err := r.authorize(ctx, opts, name, sessionID, localPath, detail); err != nil {
		return nil, err
	}
	return r.SftpUploadPath(ctx, sessionID, localPath, remoteName, remotePath)
}

func handleSftpDownload(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "sftp_download"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	remotePath, err := argString(args, "remotePath")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	localPath, err := argString(args, "localPath")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if err := r.authorize(ctx, opts, name, sessionID, remotePath, localPath); err != nil {
		return nil, err
	}
	// SftpDownload still rejects paths outside the user home directory.
	return r.SftpDownload(ctx, sessionID, remotePath, localPath)
}

func handleJobStart(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "job_start"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	command, err := argString(args, "command")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	directory, err := argStringOpt(args, "directory")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if err := r.authorize(ctx, opts, name, sessionID, permission.Truncate(command), directory); err != nil {
		return nil, err
	}
	return r.JobStart(ctx, sessionID, command, directory)
}

func handleJobStatus(r *Runtime, ctx context.Context, args map[string]any, _ CallOpts) (any, error) {
	const name = "job_status"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	jobID, err := argString(args, "jobId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	offset, err := argInt64PtrOpt(args, "offset", 0, math.MaxInt64)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	tailBytes, _, err := argIntOptRange(args, "tailBytes", DefaultJobTailBytes, 1, math.MaxInt64)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	maxBytes, _, err := argIntOptRange(args, "maxBytes", DefaultJobMaxBytes, 1, MaxJobMaxBytes)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	return r.JobStatus(ctx, sessionID, jobID, offset, tailBytes, maxBytes)
}

func handleJobKill(r *Runtime, ctx context.Context, args map[string]any, opts CallOpts) (any, error) {
	const name = "job_kill"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	jobID, err := argString(args, "jobId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	if err := r.authorize(ctx, opts, name, sessionID, jobID, ""); err != nil {
		return nil, err
	}
	return r.JobKill(ctx, sessionID, jobID)
}

func handleJobList(r *Runtime, ctx context.Context, args map[string]any, _ CallOpts) (any, error) {
	const name = "job_list"
	sessionID, err := argString(args, "sessionId")
	if err != nil {
		return nil, toolArgError(name, err)
	}
	limit, _, err := argIntOptRange(args, "limit", DefaultJobListLimit, MinJobListLimit, MaxJobListLimit)
	if err != nil {
		return nil, toolArgError(name, err)
	}
	return r.JobList(ctx, sessionID, limit)
}

// toolArgError wraps an argument-validation failure with the tool name. The
// message never echoes the argument value.
func toolArgError(tool string, err error) error {
	return &Error{Code: apperror.Unknown, Message: tool + ": " + err.Error()}
}

func argString(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", fmt.Errorf("argument %q is required", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	return s, nil
}

func argStringOpt(args map[string]any, key string) (string, error) {
	v, ok := args[key]
	if !ok {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("argument %q must be a string", key)
	}
	return s, nil
}

func argBoolOpt(args map[string]any, key string) (bool, error) {
	v, ok := args[key]
	if !ok {
		return false, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("argument %q must be a boolean", key)
	}
	return b, nil
}

// argIntOpt reads an optional integer argument from a JSON-decoded object,
// where numbers arrive as float64 (and possibly json.Number / int variants).
// A present value that is not a JSON integer — including null and numeric
// strings — is rejected (draft-07 "type":"integer" parity).
func argIntOpt(args map[string]any, key string) (int64, error) {
	v, ok := args[key]
	if !ok {
		return 0, nil
	}
	switch n := v.(type) {
	case float64:
		if n < -0x1p63 || n >= 0x1p63 || n != float64(int64(n)) {
			return 0, fmt.Errorf("argument %q must be an integer", key)
		}
		return int64(n), nil
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, fmt.Errorf("argument %q must be an integer", key)
		}
		return i, nil
	case int:
		return int64(n), nil
	case int64:
		return n, nil
	case int32:
		return int64(n), nil
	default:
		return 0, fmt.Errorf("argument %q must be an integer", key)
	}
}

// argIntOptRange reads an optional integer argument and enforces [minVal, maxVal].
func argIntOptRange(args map[string]any, key string, defaultVal, minVal, maxVal int64) (int64, bool, error) {
	if _, ok := args[key]; !ok {
		return defaultVal, false, nil
	}
	v, err := argIntOpt(args, key)
	if err != nil {
		return 0, true, err
	}
	if v < minVal || v > maxVal {
		return 0, true, fmt.Errorf("argument %q is out of range", key)
	}
	return v, true, nil
}

// argInt64PtrOpt reads an optional integer argument and returns nil when absent,
// or a pointer to the validated value within [minVal, maxVal].
func argInt64PtrOpt(args map[string]any, key string, minVal, maxVal int64) (*int64, error) {
	v, ok, err := argIntOptRange(args, key, 0, minVal, maxVal)
	if err != nil || !ok {
		return nil, err
	}
	return &v, nil
}
