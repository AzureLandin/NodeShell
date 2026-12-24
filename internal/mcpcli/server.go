package mcpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"nodeshell/internal/apperror"
)

// Protocol constants. Only the 2024-11-05 revision is spoken; a client
// requesting a newer revision is answered with this one (MCP negotiation: the
// server's latest supported version wins). Server identity matches the
// Electron-era MCP server so clients keep their cached server info.
const (
	ProtocolVersion = "2024-11-05"
	ServerName      = "nodeshell"
	ServerVersion   = "2.1.0"

	// MaxRequestBytes caps one newline-delimited request. Tool arguments can
	// legitimately be large, but the cap bounds the read buffer; a longer
	// record fails the session instead of growing without bound.
	MaxRequestBytes = 4 * 1024 * 1024
)

// ErrRequestTooLarge marks a request line exceeding MaxRequestBytes. The
// framing is unrecoverable after it (the line has been partly consumed), so
// the session fails.
var ErrRequestTooLarge = errors.New("mcpcli: request exceeds the maximum line size")

// rpcMessage is one received JSON-RPC request. ID is preserved as raw bytes
// so valid string and number ids round-trip untouched; it is nil exactly when
// the message is a notification (no id member).
type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcResponse is one JSON-RPC response: exactly one of Result or Error.
type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server serves the MCP stdio transport: newline-delimited JSON-RPC 2.0 over
// in/out. Each request is one JSON object per line; every response is exactly
// one JSON line on out. Nothing but protocol responses is ever written to
// out; diagnostics belong to errOut.
//
// The stdin reader runs concurrently with request handling so that
// notifications/cancelled and a client disconnect (EOF) can abort an in-flight
// tools/call — otherwise a busy run_command keeps burning remote CPU until its
// timeout even after the agent chat ends.
type Server struct {
	rt     *Runtime
	out    io.Writer
	errOut io.Writer
	tools  map[string]Tool
	order  []string

	inflightMu     sync.Mutex
	inflight       map[string]context.CancelFunc
	sessionCalls   map[string]int
	limits         ServerLimits
	responseBudget *byteBudget
}

// NewServer builds a Server over the runtime and streams. The tool catalogue
// is snapshotted once so tools/list is stable for the session.
const (
	DefaultMaxConcurrentCalls        = 32
	DefaultMaxSessionConcurrentCalls = 8
	eofToolGracePeriod               = 100 * time.Millisecond
)

// ServerLimits overrides the normal transport policy for embedding and tests.
// Non-positive values use the defaults and the process-wide response pool.
type ServerLimits struct {
	MaxConcurrentCalls        int
	MaxSessionConcurrentCalls int
	ResponseQueueSize         int
	ResponseBudgetBytes       int
	MaxResponseBytes          int
}

func NewServer(rt *Runtime, out io.Writer, errOut io.Writer) *Server {
	return NewServerWithLimits(rt, out, errOut, ServerLimits{})
}

func NewServerWithLimits(rt *Runtime, out io.Writer, errOut io.Writer, limits ServerLimits) *Server {
	if limits.MaxConcurrentCalls <= 0 {
		limits.MaxConcurrentCalls = DefaultMaxConcurrentCalls
	}
	if limits.MaxSessionConcurrentCalls <= 0 {
		limits.MaxSessionConcurrentCalls = DefaultMaxSessionConcurrentCalls
	}
	if limits.ResponseQueueSize <= 0 {
		limits.ResponseQueueSize = defaultResponseQueue
	}
	budget := processResponseBudget
	if limits.ResponseBudgetBytes > 0 {
		budget = newByteBudget(limits.ResponseBudgetBytes)
	}
	if limits.MaxResponseBytes <= 0 || limits.MaxResponseBytes > budget.max {
		limits.MaxResponseBytes = budget.max
	}
	tools := Tools()
	order := make([]string, 0, len(tools))
	byName := make(map[string]Tool, len(tools))
	for _, t := range tools {
		byName[t.Name] = t
		order = append(order, t.Name)
	}
	return &Server{
		rt:             rt,
		out:            out,
		errOut:         errOut,
		tools:          byName,
		order:          order,
		inflight:       map[string]context.CancelFunc{},
		sessionCalls:   make(map[string]int),
		limits:         limits,
		responseBudget: budget,
	}
}

// Serve runs the protocol loop until a clean EOF or a cancelled ctx (both
// return nil) or a framing/I/O error (returned). Reading runs on a dedicated
// goroutine so a cancelled ctx unblocks a client that holds stdin open, and
// so cancel notifications are observed while tools/call is blocked in SSH.
//
// On clean EOF, short tool calls can finish during a brief grace period.
// Then outstanding calls are cancelled while admitted responses still flush.
func (s *Server) Serve(ctx context.Context, in io.Reader) error {
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	toolCtx, cancelTools := context.WithCancel(serveCtx)
	defer cancelTools()

	q := &outbound{ctx: serveCtx, control: make(chan outboundFrame, controlResponseQueue),
		tools: make(chan outboundFrame, s.limits.ResponseQueueSize), budget: s.responseBudget, frameLimit: s.limits.MaxResponseBytes}
	writerDone := make(chan struct{})
	var writeErr error // published by closing writerDone
	go func() {
		defer close(writerDone)
		if err := q.write(s.out); err != nil && serveCtx.Err() == nil {
			writeErr = err
			cancelServe()
		}
	}()
	interrupted := make(chan bool, 1)
	stopInterrupt := context.AfterFunc(serveCtx, func() { interrupted <- interruptWrite(s.out) })
	defer stopInterrupt()
	var wg sync.WaitGroup
	var writeErrMu sync.Mutex
	var workerErr error
	reportWriteErr := func(err error) {
		if err == nil || serveCtx.Err() != nil {
			return
		}
		writeErrMu.Lock()
		if workerErr == nil {
			workerErr = err
		}
		writeErrMu.Unlock()
		cancelServe()
	}

	lines, readErrCh := s.startReader(in, serveCtx)
	err := s.serveLoop(toolCtx, q, &wg, reportWriteErr, lines, readErrCh)
	if err == nil && serveCtx.Err() == nil {
		// The serve loop has processed the final frame and registered all calls.
		eofTimer := time.AfterFunc(eofToolGracePeriod, cancelTools)
		defer eofTimer.Stop()
	}
	if err != nil {
		cancelServe()
	}
	// On clean EOF, normally flush every admitted frame. Still bound the
	// wait: the client can stop reading stdout even after sending FIN.
	stopFlush := time.AfterFunc(flushTimeout, cancelServe)
	defer stopFlush.Stop()
	wg.Wait()
	close(q.tools)
	close(q.control)
	select {
	case <-writerDone:
		if err == nil && writeErr != nil {
			err = s.fail(writeErr)
		}
	case <-serveCtx.Done():
		// Only the writer may still be in Write. Abandon all queued frames;
		// the writer itself releases the one in its hand when Write returns.
		select {
		case supported := <-interrupted:
			if supported {
				select {
				case <-writerDone:
				case <-time.After(250 * time.Millisecond):
				}
			}
		case <-writerDone:
		case <-time.After(250 * time.Millisecond):
		}
		select {
		case <-writerDone:
			if err == nil && writeErr != nil {
				err = s.fail(writeErr)
			}
		default:
		}
	}
	for frame := range q.tools {
		frame.release()
	}
	for range q.control {
	}
	if err == nil && workerErr != nil {
		err = s.fail(workerErr)
	}
	return err
}

func interruptWrite(out io.Writer) bool {
	if d, ok := out.(interface{ SetWriteDeadline(time.Time) error }); ok {
		if d.SetWriteDeadline(time.Now()) == nil {
			return true
		}
	}
	// io.PipeWriter has no deadlines, but explicitly supports unblocking
	// a concurrent write. Do not close arbitrary caller-owned writers.
	if w, ok := out.(*io.PipeWriter); ok {
		_ = w.CloseWithError(context.Canceled)
		return true
	}
	return false
}

// startReader pumps raw records from in on its own goroutine. Closing stdin
// ends the channel; a read error is also reported on readErrCh (buffered, so
// reporting never blocks) for the serve loop to fail the session with.
func (s *Server) startReader(in io.Reader, serveCtx context.Context) (<-chan lineResult, <-chan error) {
	lines := make(chan lineResult)
	readErrCh := make(chan error, 1)
	go func() {
		defer close(lines)
		br := bufio.NewReader(in)
		for {
			line, err := readLine(br, MaxRequestBytes)
			if err != nil && !errors.Is(err, io.EOF) {
				reportReadError(readErrCh, err)
			}
			if !sendLine(serveCtx, lines, lineResult{line: line, err: err}) || err != nil {
				return
			}
		}
	}()
	return lines, readErrCh
}

// reportReadError keeps the first pending read error without blocking the
// reader; the serve loop drains it once after the reader has stopped.
func reportReadError(ch chan<- error, err error) {
	select {
	case ch <- err:
	default:
	}
}

// sendLine hands one record to the serve loop, reporting false when the serve
// context ended first so the reader stops instead of blocking on the send.
func sendLine(ctx context.Context, lines chan<- lineResult, res lineResult) bool {
	select {
	case lines <- res:
		return true
	case <-ctx.Done():
		return false
	}
}

// serveLoop consumes reader records until the session ends normally (context
// cancelled or channel closed, both nil unless a read error is pending) or
// abnormally (an error returned through fail).
func (s *Server) serveLoop(ctx context.Context, q *outbound, wg *sync.WaitGroup, onWriteErr func(error), lines <-chan lineResult, readErrCh <-chan error) error {
	initialized := false
	for {
		select {
		case <-ctx.Done():
			return s.finish(readErrCh)
		case r, ok := <-lines:
			if !ok {
				return s.finish(readErrCh)
			}
			if err := s.handleFrame(ctx, q, wg, onWriteErr, r, &initialized); err != nil {
				return s.fail(err)
			}
			if errors.Is(r.err, io.EOF) {
				return nil
			}
		}
	}
}

// finish turns a normal end of the loop into the session result: a pending
// read error still fails the session, otherwise it is a clean nil.
func (s *Server) finish(readErrCh <-chan error) error {
	if err := drainReadErr(readErrCh); err != nil {
		return s.fail(err)
	}
	return nil
}

// handleFrame applies one reader record: a non-EOF read error fails the
// session, a blank record is skipped, and a payload is dispatched.
func (s *Server) handleFrame(ctx context.Context, q *outbound, wg *sync.WaitGroup, onWriteErr func(error), r lineResult, initialized *bool) error {
	if r.err != nil && !errors.Is(r.err, io.EOF) {
		return r.err
	}
	if len(r.line) == 0 {
		return nil
	}
	return s.handleLine(ctx, q, wg, onWriteErr, r.line, initialized)
}

// fail logs the reason a session ended abnormally to errOut (never stdout)
// and returns it.
func (s *Server) fail(err error) error {
	fmt.Fprintf(s.errOut, "nodeshell: mcp transport: %v\n", err)
	return err
}

func drainReadErr(ch <-chan error) error {
	select {
	case err := <-ch:
		return err
	default:
		return nil
	}
}

// lineResult is one record read by the reader goroutine; err is io.EOF when
// the record is the final one before a clean shutdown.
type lineResult struct {
	line []byte
	err  error
}

// readLine reads one record up to and including its newline, stripping the
// newline and an optional preceding CR. A final record without a newline is
// returned together with io.EOF so the caller processes it before shutdown.
// Records longer than max are rejected: the payload length (the record minus
// its newline) is capped in every branch, so the buffer never grows past
// max plus one reader chunk.
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		buf = append(buf, frag...)
		if err == bufio.ErrBufferFull {
			// No newline in this chunk, so the whole buffer is payload.
			if len(buf) > max {
				return nil, ErrRequestTooLarge
			}
			continue
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		payload := len(buf)
		if payload > 0 && buf[payload-1] == '\n' {
			payload--
		}
		if payload > max {
			return nil, ErrRequestTooLarge
		}
		return trimLineEnding(buf), err
	}
}

// trimLineEnding strips the trailing newline and, when present, the CR of a
// CRLF record.
func trimLineEnding(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	return b
}

// rpcIDKey validates an MCP request ID and canonicalizes equivalent encodings.
// Use the exact decimal coefficient for numeric keys to preserve large IDs.
func rpcIDKey(id json.RawMessage) string {
	if len(id) == 0 || len(id) > 4096 {
		return ""
	}
	if id[0] == '"' {
		var value string
		if json.Unmarshal(id, &value) != nil {
			return ""
		}
		return "s:" + value
	}
	if id[0] != '-' && (id[0] < '0' || id[0] > '9') {
		return ""
	}
	number := strings.ToLower(string(id))
	if _, err := strconv.ParseFloat(number, 64); err != nil {
		return ""
	}
	mantissa, exponent, hasExponent := strings.Cut(number, "e")
	var power big.Int
	if hasExponent {
		power.SetString(exponent, 10) // The JSON decoder validated the syntax.
	}
	mantissa, negative := strings.CutPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(mantissa, ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "n:0"
	}
	coefficient := strings.TrimRight(digits, "0")
	power.Add(&power, big.NewInt(int64(len(digits)-len(coefficient)-len(fraction))))
	if negative {
		coefficient = "-" + coefficient
	}
	return "n:" + coefficient + "e" + power.String()
}

// handleCancelled aborts the in-flight request named by params.requestId.
// Unknown or already-finished ids are ignored (MCP cancellation race rules).
func (s *Server) handleCancelled(params json.RawMessage) {
	var p struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(params, &p); err != nil || len(p.RequestID) == 0 {
		return
	}
	key := rpcIDKey(p.RequestID)
	if key == "" {
		return
	}
	s.inflightMu.Lock()
	cancel := s.inflight[key]
	s.inflightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// handleLine parses and dispatches one request line.
func (s *Server) handleLine(ctx context.Context, q *outbound, wg *sync.WaitGroup, onWriteErr func(error), line []byte, initialized *bool) error {
	trimmed := bytes.TrimLeft(line, " \t\r")
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		var probe any
		if err := json.Unmarshal(trimmed, &probe); err != nil {
			return q.writeError(nil, -32700, "Parse error")
		}
		return q.writeError(nil, -32600, "Invalid Request")
	}
	var msg rpcMessage
	if err := json.Unmarshal(trimmed, &msg); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return q.writeError(nil, -32600, "Invalid Request")
		}
		return q.writeError(nil, -32700, "Parse error")
	}
	if msg.JSONRPC != "2.0" || msg.Method == "" {
		return q.writeError(nil, -32600, "Invalid Request")
	}
	if len(msg.ID) == 0 {
		if msg.Method == "notifications/cancelled" {
			s.handleCancelled(msg.Params)
		}
		return nil
	}
	key := rpcIDKey(msg.ID)
	if key == "" {
		return q.writeError(nil, -32600, "Invalid Request: invalid id")
	}
	return s.handleRequest(ctx, q, wg, onWriteErr, msg, key, initialized)
}

// handleRequest dispatches one request with an id. Unknown methods are
// spec-correct JSON-RPC -32601 (the MCP SDK conflates this with -32602).
func (s *Server) handleRequest(ctx context.Context, q *outbound, wg *sync.WaitGroup, onWriteErr func(error), msg rpcMessage, key string, initialized *bool) error {
	switch msg.Method {
	case "initialize":
		if err := s.handleInitialize(q, msg.ID); err != nil {
			return err
		}
		*initialized = true
		return nil
	case "ping":
		return q.writeResult(msg.ID, map[string]any{})
	case "tools/list":
		if !*initialized {
			return q.writeError(msg.ID, -32002, "Server is not initialized")
		}
		return s.handleToolsList(q, msg.ID)
	case "tools/call":
		if !*initialized {
			return q.writeError(msg.ID, -32002, "Server is not initialized")
		}
		return s.handleToolsCall(ctx, q, wg, onWriteErr, msg.ID, msg.Params, key)
	default:
		return q.writeError(msg.ID, -32601, "Method not found")
	}
}

// handleInitialize answers with the negotiated protocol version and the
// server capabilities. The client's requested version is ignored for the
// outcome: an unsupported request is answered with the latest supported
// version, and the response always carries that version.
func (s *Server) handleInitialize(q *outbound, id json.RawMessage) error {
	return q.writeResult(id, map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":    ServerName,
			"version": ServerVersion,
		},
	})
}

// handleToolsList returns the full catalogue in registration order (no
// pagination; a cursor param is ignored).
func (s *Server) handleToolsList(q *outbound, id json.RawMessage) error {
	tools := make([]Tool, 0, len(s.order))
	for _, name := range s.order {
		tools = append(tools, s.tools[name])
	}
	return q.writeResult(id, map[string]any{"tools": tools})
}

// handleToolsCall dispatches one tool invocation concurrently. Parameter
// decoding and inflight registration happen synchronously before spawning the
// worker goroutine so subsequent requests (or notifications/cancelled) can be
// processed immediately without blocking the serve loop. Argument validation
// lives in Runtime.Call and surfaces as a tool error result (isError), never a
// JSON-RPC error. An unknown tool name is a JSON-RPC Invalid params error.
//
// A per-request context is registered so notifications/cancelled (and serve
// shutdown / stdin EOF) can abort the remote SSH exec. When that context is
// cancelled, no JSON-RPC response is written (MCP cancellation rules).
func (s *Server) handleToolsCall(ctx context.Context, q *outbound, wg *sync.WaitGroup, onWriteErr func(error), id json.RawMessage, params json.RawMessage, key string) error {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return q.writeError(id, -32602, "Invalid params")
	}
	if _, ok := s.tools[p.Name]; !ok {
		return q.writeError(id, -32602, "Unknown tool: "+p.Name[:min(len(p.Name), 256)])
	}
	args := map[string]any{}
	if len(p.Arguments) > 0 {
		dec := json.NewDecoder(bytes.NewReader(p.Arguments))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return q.writeError(id, -32602, "Invalid params")
		}
	}

	sessionID, _ := args["sessionId"].(string)
	s.inflightMu.Lock()
	var reason string
	if _, duplicate := s.inflight[key]; duplicate {
		reason = "Request id is already in flight"
	} else if len(s.inflight) >= s.limits.MaxConcurrentCalls {
		reason = "Global tool concurrency limit reached"
	} else if sessionID != "" && s.sessionCalls[sessionID] >= s.limits.MaxSessionConcurrentCalls {
		reason = "Session tool concurrency limit reached"
	}
	if reason != "" {
		s.inflightMu.Unlock()
		return q.writeResult(id, toolErrorResult(&Error{Code: apperror.Unknown, Message: reason}))
	}
	reqCtx, cancel := context.WithCancel(ctx)
	s.inflight[key] = cancel
	if sessionID != "" {
		s.sessionCalls[sessionID]++
	}
	s.inflightMu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() {
			cancel()
			s.inflightMu.Lock()
			delete(s.inflight, key)
			if sessionID != "" {
				if s.sessionCalls[sessionID] == 1 {
					delete(s.sessionCalls, sessionID)
				} else {
					s.sessionCalls[sessionID]--
				}
			}
			s.inflightMu.Unlock()
		}()
		scope := &captureScope{}
		defer scope.close()
		result, err := s.rt.Call(context.WithValue(reqCtx, captureScopeKey{}, scope), p.Name, args)
		if reqCtx.Err() == nil {
			onWriteErr(q.queueTool(reqCtx, id, result, err))
		}
	}()
	return nil
}

// textResult wraps data in the MCP text content block: strings pass through
// verbatim, while structured values are serialized as compact JSON to reduce
// token overhead.
func textResult(data any) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": textOf(data)}},
	}
}

func textOf(data any) string {
	if s, ok := data.(string); ok {
		return s
	}
	b, err := json.Marshal(data)
	if err != nil {
		return fmt.Sprintf("%v", data)
	}
	return string(b)
}

// toolErrorResult mirrors the TS toolError(): a text block with the coded
// message and isError: true — tool failures are results, not JSON-RPC errors.
func toolErrorResult(err error) map[string]any {
	return map[string]any{
		"content": []map[string]any{{"type": "text", "text": formatToolError(err)}},
		"isError": true,
	}
}

// formatToolError renders "CODE: message" for coded errors and the bare
// message otherwise (TS formatError parity).
func formatToolError(err error) string {
	var exitErr *CommandExitError
	if errors.As(err, &exitErr) {
		return exitErr.Output
	}
	if code := apperror.CodeOf(err); code != "" {
		return code + ": " + err.Error()
	}
	return err.Error()
}
