package mcpcli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// decodeLines parses every stdout line as a JSON object. The stdio contract
// is one response object per line, so any line that is not JSON is a stdout
// pollution failure.
func decodeLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var msgs []map[string]any
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout line is not a JSON object: %q (%v)", line, err)
		}
		msgs = append(msgs, m)
	}
	return msgs
}

// syncBuffer is a bytes.Buffer safe for concurrent Write (Serve) and String
// (test polling). CI runs go test -race.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

const initializeRequest = `{"jsonrpc":"2.0","id":"init","method":"initialize"}`

// runServer keeps stdin open until the expected responses arrive.
func runServer(t *testing.T, rt *Runtime, input string) (out, errOut string) {
	t.Helper()
	var outBuf, errBuf syncBuffer
	inR, inW := io.Pipe()
	s := NewServer(rt, &outBuf, &errBuf)
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR) }()

	if _, err := io.WriteString(inW, input); err != nil {
		_ = inW.Close()
		t.Fatalf("write input: %v", err)
	}

	want := countRPCRequests(input)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if countStdoutJSONLines(outBuf.String()) >= want {
			break
		}
		if errBuf.Len() > 0 && want == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = inW.Close()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after EOF")
	}
	return outBuf.String(), errBuf.String()
}

func runInitializedServer(t *testing.T, rt *Runtime, input string) (string, string) {
	t.Helper()
	out, errOut := runServer(t, rt, initializeRequest+"\n"+input)
	_, out, _ = strings.Cut(out, "\n")
	return out, errOut
}

// countRPCRequests counts JSON-RPC lines that expect a response (have an id). Notifications and unparseable lines are ignored.
func countRPCRequests(input string) int {
	n := 0
	for _, line := range strings.Split(input, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var msg struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		if len(msg.ID) > 0 {
			n++
		}
	}
	return n
}

func countStdoutJSONLines(out string) int {
	n := 0
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			n++
		}
	}
	return n
}

// mcpSession drives a Server interactively over io.Pipe, so requests can be
// chained on values returned by earlier responses (e.g. a session id).
type mcpSession struct {
	t    *testing.T
	inW  io.WriteCloser
	outR *bufio.Reader
	outW io.WriteCloser
	done chan error
	n    int // responses consumed
}

func newMCPSession(t *testing.T, rt *Runtime) *mcpSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := NewServer(rt, outW, io.Discard)
	t.Cleanup(func() {
		inW.Close()
		outW.Close()
	})
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR) }()
	ms := &mcpSession{t: t, inW: inW, outR: bufio.NewReader(outR), outW: outW, done: done}
	resultOf(t, ms.send(initializeRequest))
	ms.n = 0
	return ms
}

// send writes one request and reads its response.
func (s *mcpSession) send(request string) map[string]any {
	s.t.Helper()
	if _, err := io.WriteString(s.inW, request+"\n"); err != nil {
		s.t.Fatalf("write request: %v", err)
	}
	return s.readResponse()
}

// sendNotification writes one request that must produce no response.
func (s *mcpSession) sendNotification(request string) {
	s.t.Helper()
	if _, err := io.WriteString(s.inW, request+"\n"); err != nil {
		s.t.Fatalf("write notification: %v", err)
	}
}

func (s *mcpSession) readResponse() map[string]any {
	s.t.Helper()
	type line struct {
		data []byte
		err  error
	}
	ch := make(chan line, 1)
	go func() {
		data, err := s.outR.ReadBytes('\n')
		ch <- line{data, err}
	}()
	select {
	case l := <-ch:
		if l.err != nil {
			s.t.Fatalf("read response: %v", l.err)
		}
		var m map[string]any
		if err := json.Unmarshal(l.data, &m); err != nil {
			s.t.Fatalf("response is not a JSON object: %q", l.data)
		}
		s.n++
		return m
	case <-time.After(5 * time.Second):
		s.t.Fatal("timed out waiting for a response")
		return nil
	}
}

// close signals EOF and returns the Serve result.
func (s *mcpSession) close() error {
	s.t.Helper()
	s.inW.Close()
	select {
	case err := <-s.done:
		return err
	case <-time.After(5 * time.Second):
		s.t.Fatal("Serve did not return after EOF")
		return nil
	}
}

// resultOf extracts the "result" member.
func resultOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	r, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("response has no result object: %v", m)
	}
	return r
}

// errCode extracts the JSON-RPC error code, failing if there is none.
func errCode(t *testing.T, m map[string]any) (int, string) {
	t.Helper()
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("response has no error object: %v", m)
	}
	code, _ := e["code"].(float64)
	msg, _ := e["message"].(string)
	return int(code), msg
}

// toolText extracts content[0].text from a tools/call result.
func toolText(t *testing.T, result map[string]any) string {
	t.Helper()
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("result has no content: %v", result)
	}
	first, ok := content[0].(map[string]any)
	if !ok || first["type"] != "text" {
		t.Fatalf("content[0] is not a text block: %v", content[0])
	}
	text, _ := first["text"].(string)
	return text
}

func TestServeInitializeHandshake(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":"init-1","method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
	}, "\n") + "\n"
	out, errOut := runServer(t, rt, input)
	if errOut != "" {
		t.Fatalf("stderr must stay clean during a session, got %q", errOut)
	}
	msgs := decodeLines(t, out)
	if len(msgs) != 1 {
		t.Fatalf("initialize + initialized notification must yield exactly 1 response, got %d: %v", len(msgs), msgs)
	}
	m := msgs[0]
	if m["jsonrpc"] != "2.0" {
		t.Fatalf("jsonrpc = %v", m["jsonrpc"])
	}
	if m["id"] != "init-1" {
		t.Fatalf("id = %v, want init-1", m["id"])
	}
	r := resultOf(t, m)
	// Negotiation: the client asked for a version we do not support, so the
	// server answers with the latest version it supports.
	if r["protocolVersion"] != ProtocolVersion {
		t.Fatalf("protocolVersion = %v, want %s", r["protocolVersion"], ProtocolVersion)
	}
	info, ok := r["serverInfo"].(map[string]any)
	if !ok || info["name"] != ServerName || info["version"] != ServerVersion {
		t.Fatalf("serverInfo = %v", r["serverInfo"])
	}
	caps, ok := r["capabilities"].(map[string]any)
	if !ok {
		t.Fatalf("capabilities missing: %v", r)
	}
	toolsCap, ok := caps["tools"].(map[string]any)
	if !ok || toolsCap["listChanged"] != false {
		t.Fatalf("capabilities.tools = %v", caps["tools"])
	}
}

func TestServeInitializeSupportedVersionAccepted(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	input := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}` + "\n"
	out, _ := runServer(t, rt, input)
	r := resultOf(t, decodeLines(t, out)[0])
	if r["protocolVersion"] != ProtocolVersion {
		t.Fatalf("protocolVersion = %v, want %s", r["protocolVersion"], ProtocolVersion)
	}
}

func TestServeToolsList(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, errOut := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`+"\n")
	if errOut != "" {
		t.Fatalf("stderr = %q, want clean", errOut)
	}
	r := resultOf(t, decodeLines(t, out)[0])
	tools, ok := r["tools"].([]any)
	if !ok {
		t.Fatalf("result.tools missing: %v", r)
	}
	want := []string{"list_hosts", "list_sessions", "connect_host", "disconnect_session",
		"run_command", "sftp_list", "sftp_read", "sftp_write", "sftp_upload", "sftp_download",
		"job_start", "job_status", "job_kill", "job_list"}
	if len(tools) != len(want) {
		t.Fatalf("tools count = %d, want %d", len(tools), len(want))
	}
	for i, name := range want {
		tool, ok := tools[i].(map[string]any)
		if !ok || tool["name"] != name {
			t.Fatalf("tools[%d] = %v, want name %q", i, tools[i], name)
		}
		schema, ok := tool["inputSchema"].(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Fatalf("tools[%d] inputSchema = %v", i, tool["inputSchema"])
		}
	}
}

func TestServeToolsCallListHosts(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}`+"\n")
	r := resultOf(t, decodeLines(t, out)[0])
	if isErr, ok := r["isError"]; ok && isErr == true {
		t.Fatalf("list_hosts must not be an error result: %v", r)
	}
	text := toolText(t, r)
	if strings.Contains(text, "\n") {
		t.Fatalf("list_hosts content must be compact JSON without newlines, got %q", text)
	}
	var hosts []map[string]any
	if err := json.Unmarshal([]byte(text), &hosts); err != nil {
		t.Fatalf("list_hosts content must be JSON: %v (%q)", err, text)
	}
	if len(hosts) != 1 || hosts[0]["id"] != "h1" {
		t.Fatalf("hosts = %v", hosts)
	}
}

func TestServeToolsCallConnectAndRun(t *testing.T) {
	m := newFakeManager()
	m.execOut = "hello out"
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	session := newMCPSession(t, rt)

	conn := session.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1","password":"secret"}}}`)
	var connectRes struct {
		SessionID string `json:"sessionId"`
		Title     string `json:"title"`
	}
	text := toolText(t, resultOf(t, conn))
	if err := json.Unmarshal([]byte(text), &connectRes); err != nil {
		t.Fatalf("connect_host content is not JSON: %v (%q)", err, text)
	}
	if connectRes.SessionID == "" || connectRes.Title != "user@192.0.2.10" {
		t.Fatalf("connect_host result = %q", text)
	}

	run := session.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + connectRes.SessionID + `","command":"echo hi"}}}`)
	// run_command returns the exec output verbatim as the content text.
	if got := toolText(t, resultOf(t, run)); got != "hello out" {
		t.Fatalf("run_command content = %q, want %q", got, "hello out")
	}

	if err := session.close(); err != nil {
		t.Fatalf("Serve after EOF: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.execCmds) != 1 || m.execCmds[0] != "echo hi" {
		t.Fatalf("manager commands = %v", m.execCmds)
	}
	if len(m.execTimeouts) != 1 || m.execTimeouts[0] != DefaultCommandTimeoutMs*time.Millisecond {
		t.Fatalf("manager timeouts = %v", m.execTimeouts)
	}
}

func TestServeToolsCallValidationError(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"connect_host","arguments":{}}}`+"\n")
	r := resultOf(t, decodeLines(t, out)[0])
	if r["isError"] != true {
		t.Fatalf("missing required argument must be a tool error result: %v", r)
	}
	text := toolText(t, r)
	if !strings.Contains(text, "UNKNOWN") || !strings.Contains(text, "hostId") {
		t.Fatalf("validation error text = %q, want a coded message naming hostId", text)
	}
}

func TestServeToolsCallSessionNotFound(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"missing","command":"ls"}}}`+"\n")
	r := resultOf(t, decodeLines(t, out)[0])
	if r["isError"] != true {
		t.Fatalf("run_command on a missing session must be a tool error result: %v", r)
	}
	if text := toolText(t, r); text != "SESSION_NOT_FOUND: Session not found: missing" {
		t.Fatalf("error text = %q", text)
	}
}

func TestServeToolsCallUnknownTool(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nope","arguments":{}}}`+"\n")
	code, msg := errCode(t, decodeLines(t, out)[0])
	if code != -32602 || msg != "Unknown tool: nope" {
		t.Fatalf("error = %d %q, want -32602 Unknown tool: nope", code, msg)
	}
}

func TestServeToolsCallInvalidParams(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	// arguments as a string instead of an object.
	out, _ := runInitializedServer(t, rt, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"list_hosts","arguments":"nope"}}`+"\n")
	if code, _ := errCode(t, decodeLines(t, out)[0]); code != -32602 {
		t.Fatalf("code = %d, want -32602", code)
	}
}

func TestServeUnknownMethod(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, `{"jsonrpc":"2.0","id":8,"method":"bogus","params":{}}`+"\n")
	m := decodeLines(t, out)[0]
	if m["id"] != float64(8) {
		t.Fatalf("id = %v, want 8 echoed", m["id"])
	}
	if code, _ := errCode(t, m); code != -32601 {
		t.Fatalf("code = %d, want -32601", code)
	}
}

func TestServeParseError(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, "this is not json\n")
	m := decodeLines(t, out)[0]
	if m["id"] != nil {
		t.Fatalf("parse error id = %v, want null", m["id"])
	}
	if code, _ := errCode(t, m); code != -32700 {
		t.Fatalf("code = %d, want -32700", code)
	}
}

func TestServeInvalidRequest(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	inputs := []string{
		`{"jsonrpc":"2.0","id":9}` + "\n",                  // no method
		`{"jsonrpc":"1.0","id":10,"method":"ping"}` + "\n", // wrong version
		`{"jsonrpc":"2.0","method":7,"id":11}` + "\n",      // non-string method
		`[1,2,3]` + "\n", // valid JSON, not an object
		`{"jsonrpc":"2.0","id":12,"method":"tools/list","extra":` + "\n", // broken object -> parse error
	}
	for i, input := range inputs {
		out, _ := runServer(t, rt, input)
		m := decodeLines(t, out)[0]
		if m["id"] != nil {
			t.Fatalf("case %d: invalid request id = %v, want null", i, m["id"])
		}
		code, _ := errCode(t, m)
		want := -32600
		if i == len(inputs)-1 {
			want = -32700
		}
		if code != want {
			t.Fatalf("case %d: code = %d, want %d", i, code, want)
		}
	}
}

func TestServePing(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, `{"jsonrpc":"2.0","id":13,"method":"ping"}`+"\n")
	r := resultOf(t, decodeLines(t, out)[0])
	if len(r) != 0 {
		t.Fatalf("ping result = %v, want {}", r)
	}
}

func TestServeIdKinds(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, strings.Join([]string{
		`{"jsonrpc":"2.0","id":42,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":"str-id","method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`,
	}, "\n")+"\n")
	msgs := decodeLines(t, out)
	if len(msgs) != 3 {
		t.Fatalf("responses = %d, want 3", len(msgs))
	}
	if msgs[0]["id"] != float64(42) {
		t.Fatalf("number id = %v, want 42", msgs[0]["id"])
	}
	if msgs[1]["id"] != "str-id" {
		t.Fatalf("string id = %v", msgs[1]["id"])
	}
	if code, _ := errCode(t, msgs[2]); msgs[2]["id"] != nil || code != -32600 {
		t.Fatalf("null id response = %v", msgs[2])
	}
}

func TestServeNotificationNoResponse(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	session := newMCPSession(t, rt)
	// Neither a known nor an unknown notification may produce a response; the
	// only line on stdout must be the ping reply.
	session.sendNotification(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	session.sendNotification(`{"jsonrpc":"2.0","method":"notifications/bogus","params":{}}`)
	ping := session.send(`{"jsonrpc":"2.0","id":14,"method":"ping"}`)
	r := resultOf(t, ping)
	if len(r) != 0 {
		t.Fatalf("ping result = %v", r)
	}
	if session.n != 1 {
		t.Fatalf("responses consumed = %d, want exactly 1", session.n)
	}
	if err := session.close(); err != nil {
		t.Fatalf("Serve after EOF: %v", err)
	}
}

func TestServeEOFShutdown(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	// A clean EOF with no traffic ends the session without error.
	out, errOut := runServer(t, rt, "")
	if out != "" || errOut != "" {
		t.Fatalf("empty session output = %q / %q", out, errOut)
	}
	// EOF after valid traffic.
	out, _ = runServer(t, rt, `{"jsonrpc":"2.0","id":15,"method":"ping"}`+"\n")
	if len(decodeLines(t, out)) != 1 {
		t.Fatalf("responses = %v", out)
	}
}

func TestServeFinalLineWithoutNewline(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	var out bytes.Buffer
	s := NewServer(rt, &out, io.Discard)
	input := initializeRequest + "\n" + `{"jsonrpc":"2.0","id":16,"method":"ping"}`
	if err := s.Serve(context.Background(), strings.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	msgs := decodeLines(t, out.String())
	if len(msgs) != 2 || msgs[1]["id"] != float64(16) {
		t.Fatalf("missing final ping: %s", &out)
	}
}

func TestServeBlankLinesIgnored(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, "\n   \n\t\n"+`{"jsonrpc":"2.0","id":17,"method":"ping"}`+"\n")
	if len(decodeLines(t, out)) != 1 {
		t.Fatalf("responses = %v, want only the ping reply", out)
	}
}

func TestServeCRLF(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, _ := runServer(t, rt, "{\"jsonrpc\":\"2.0\",\"id\":18,\"method\":\"ping\"}\r\n")
	if len(decodeLines(t, out)) != 1 {
		t.Fatalf("responses = %v, want the CRLF-terminated request handled", out)
	}
}

func TestServeRejectsOversizedLine(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	var out, errOut bytes.Buffer
	s := NewServer(rt, &out, &errOut)
	huge := strings.Repeat("x", MaxRequestBytes+1)
	if err := s.Serve(context.Background(), strings.NewReader(huge+"\n")); err == nil {
		t.Fatal("a request line over the cap must fail the session")
	} else if !errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("error = %v, want ErrRequestTooLarge", err)
	}
}

func TestServeBoundaryLineAccepted(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	out, errOut := runServer(t, rt, strings.Repeat("x", MaxRequestBytes)+"\n")
	// At the cap the line is still read (and rejected as non-JSON); the
	// session continues and shuts down cleanly.
	if len(decodeLines(t, out)) != 1 {
		t.Fatalf("responses = %v, want the parse-error reply", out)
	}
	if errOut != "" {
		t.Fatalf("errOut = %q", errOut)
	}
}

func TestServeContextCancelled(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	s := NewServer(rt, &out, io.Discard)
	if err := s.Serve(ctx, strings.NewReader("")); err != nil {
		t.Fatalf("Serve with cancelled ctx = %v, want nil", err)
	}
	if out.Len() != 0 {
		t.Fatalf("cancelled session wrote to stdout: %q", out.String())
	}
}

// TestServeStdoutClean runs a mixed protocol session and asserts every stdout
// byte is one JSON object per line with nothing else, and stderr stays empty.
func TestServeStdoutClean(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"nope","command":"ls"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":6,"method":"bogus"}`,
	}, "\n") + "\n"
	out, errOut := runServer(t, rt, input)
	if errOut != "" {
		t.Fatalf("stderr = %q, want clean", errOut)
	}
	msgs := decodeLines(t, out)
	if len(msgs) != 6 {
		t.Fatalf("responses = %d, want 6", len(msgs))
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatal("stdout must end with a newline")
	}
}

// TestServeEOFCancelsInFlightRunCommand: closing stdin (client disconnect /
// MCP process teardown) while run_command is blocked must cancel the call
// promptly — not wait for the command timeout — so a remote CPU hog is
// released when the agent chat/transport ends.
func TestServeEOFCancelsInFlightRunCommand(t *testing.T) {
	m := newFakeManager()
	m.execStart = make(chan struct{}, 1)
	m.execBlock = make(chan struct{}) // never closed; only ctx cancel releases
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	session := newMCPSession(t, rt)

	conn := session.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1"}}}`)
	var connectRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal([]byte(toolText(t, resultOf(t, conn))), &connectRes); err != nil || connectRes.SessionID == "" {
		t.Fatalf("connect: %v %q", err, toolText(t, resultOf(t, conn)))
	}

	req := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + connectRes.SessionID + `","command":"sleep 999","timeoutMs":300000}}}` + "\n"
	if _, err := io.WriteString(session.inW, req); err != nil {
		t.Fatalf("write run_command: %v", err)
	}
	select {
	case <-m.execStart:
	case <-time.After(5 * time.Second):
		t.Fatal("run_command never reached Exec")
	}

	if err := session.inW.Close(); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	select {
	case err := <-session.done:
		if err != nil {
			t.Fatalf("Serve after EOF during run_command: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not return promptly after EOF during run_command (timeoutMs=300000)")
	}
}

// TestServeCancelledNotificationAbortsRunCommand: a notifications/cancelled
// for an in-flight tools/call must abort the remote exec without waiting for
// the timeout, and must not write a JSON-RPC response for that id.
func TestServeCancelledNotificationAbortsRunCommand(t *testing.T) {
	m := newFakeManager()
	m.execStart = make(chan struct{}, 1)
	m.execBlock = make(chan struct{})
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	session := newMCPSession(t, rt)

	conn := session.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1"}}}`)
	var connectRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal([]byte(toolText(t, resultOf(t, conn))), &connectRes); err != nil || connectRes.SessionID == "" {
		t.Fatalf("connect: %v", err)
	}

	req := `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + connectRes.SessionID + `","command":"sleep 999","timeoutMs":300000}}}` + "\n"
	if _, err := io.WriteString(session.inW, req); err != nil {
		t.Fatalf("write run_command: %v", err)
	}
	select {
	case <-m.execStart:
	case <-time.After(5 * time.Second):
		t.Fatal("run_command never reached Exec")
	}

	session.sendNotification(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":42,"reason":"user stopped"}}`)

	// A follow-up ping must still work — proves the cancelled call freed the
	// server loop and did not leave a stuck response on id 42.
	pong := session.send(`{"jsonrpc":"2.0","id":99,"method":"ping"}`)
	if _, ok := pong["result"].(map[string]any); !ok {
		t.Fatalf("ping after cancel = %#v, want a result", pong)
	}
	if id, _ := pong["id"].(float64); id != 99 {
		t.Fatalf("ping id = %v, want 99 (cancelled call must not steal the response slot)", pong["id"])
	}

	if err := session.close(); err != nil {
		t.Fatalf("Serve after cancel: %v", err)
	}
}

// TestRunDisposesSessions pins the Run lifecycle: after EOF every session the
// runtime opened is torn down.
func TestRunDisposesSessions(t *testing.T) {
	m := newFakeManager()
	deps := Deps{
		Hosts:       newFakeHostStore(testHost("h1", "lab")),
		Manager:     m,
		SFTP:        &fakeSFTP{},
		MaxSessions: 2,
		IdleTimeout: time.Minute,
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- Run(context.Background(), deps, inR, outW, io.Discard)
		_ = outW.Close()
	}()
	input := initializeRequest + "\n" + `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1"}}}` + "\n"
	if _, err := io.WriteString(inW, input); err != nil {
		t.Fatalf("write input: %v", err)
	}
	reader := bufio.NewReader(outR)
	if _, err := reader.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	line, err := reader.ReadString('\n')
	_ = inW.Close()
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if runErr := <-errCh; runErr != nil {
		t.Fatalf("Run: %v", runErr)
	}
	var conn struct {
		SessionID string `json:"sessionId"`
	}
	text := toolText(t, resultOf(t, decodeLines(t, line)[0]))
	if err := json.Unmarshal([]byte(text), &conn); err != nil || conn.SessionID == "" {
		t.Fatalf("connect result = %q, err %v", text, err)
	}
	closed, _, _ := m.snapshot()
	if len(closed) != 1 || closed[0] != conn.SessionID {
		t.Fatalf("sessions after Run = %v, want [%s] disposed", closed, conn.SessionID)
	}
}

func TestServeOversizedLineDuringBusyCallPreservesError(t *testing.T) {
	m := newFakeManager()
	m.execStart = make(chan struct{}, 1)
	m.execBlock = make(chan struct{})
	defer close(m.execBlock)

	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	sid := connectOK(t, rt, "h1")

	inR, inW := io.Pipe()
	var out, errOut syncBuffer
	s := NewServer(rt, &out, &errOut)
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Serve(context.Background(), inR) }()

	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + sid + `","command":"sleep 10"}}}` + "\n"
	if _, err := io.WriteString(inW, initializeRequest+"\n"+req); err != nil {
		t.Fatalf("write call: %v", err)
	}
	<-m.execStart

	// Send an oversized second line while run_command is in flight.
	if _, err := io.WriteString(inW, strings.Repeat("x", MaxRequestBytes+1)+"\n"); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	_ = inW.Close()

	select {
	case err := <-serveDone:
		if !errors.Is(err, ErrRequestTooLarge) {
			t.Fatalf("Serve error = %v, want ErrRequestTooLarge", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after oversized line")
	}
}

type gateManager struct {
	*fakeManager
	onExec func(sessionID string, ctx context.Context, command string)
}

func (m *gateManager) Exec(sessionID string, ctx context.Context, command string, timeout time.Duration) (string, error) {
	if m.onExec != nil {
		m.onExec(sessionID, ctx, command)
	}
	return m.fakeManager.Exec(sessionID, ctx, command, timeout)
}

// TestServeConcurrentToolsCalls verifies that a blocked tools/call does not
// stall the serve loop: a second tools/call is dispatched concurrently and
// unblocks the first, and both atomic JSON responses arrive on stdout.
func TestServeConcurrentToolsCalls(t *testing.T) {
	fm := newFakeManager()
	fm.execOut = "ok"

	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	var firstOnce, secondOnce sync.Once
	gm := &gateManager{
		fakeManager: fm,
		onExec: func(_ string, ctx context.Context, command string) {
			switch command {
			case "cmd-1":
				firstOnce.Do(func() { close(firstEntered) })
				select {
				case <-secondEntered:
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
				}
			case "cmd-2":
				secondOnce.Do(func() { close(secondEntered) })
			}
		},
	}

	rt := newTestRuntime(4, time.Minute, gm, &fakeSFTP{}, nil)
	session := newMCPSession(t, rt)

	connect := func(id string) string {
		resp := session.send(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"connect_host","arguments":{"hostId":"h1"}}}`)
		var res struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal([]byte(toolText(t, resultOf(t, resp))), &res); err != nil || res.SessionID == "" {
			t.Fatalf("connect_host %s: %v", id, resp)
		}
		return res.SessionID
	}
	sid1 := connect("1")
	sid2 := connect("2")

	req1 := `{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + sid1 + `","command":"cmd-1"}}}` + "\n"
	if _, err := io.WriteString(session.inW, req1); err != nil {
		t.Fatalf("write req1: %v", err)
	}
	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("first run_command never reached Exec")
	}

	req2 := `{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"` + sid2 + `","command":"cmd-2"}}}` + "\n"
	if _, err := io.WriteString(session.inW, req2); err != nil {
		t.Fatalf("write req2: %v", err)
	}

	got := map[int]string{}
	for i := 0; i < 2; i++ {
		resp := session.readResponse()
		idFloat, ok := resp["id"].(float64)
		if !ok {
			t.Fatalf("unexpected response id: %#v", resp)
		}
		got[int(idFloat)] = toolText(t, resultOf(t, resp))
	}
	if got[10] != "ok" || got[11] != "ok" {
		t.Fatalf("concurrent responses = %#v, want id 10 and 11 both \"ok\"", got)
	}
	if err := session.close(); err != nil {
		t.Fatalf("Serve after concurrent calls: %v", err)
	}
}

func BenchmarkConcurrentToolsCalls(b *testing.B) {
	rt := newTestRuntime(4, time.Minute, newFakeManager(), &fakeSFTP{}, nil)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	s := NewServer(rt, outW, io.Discard)

	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR) }()

	const batch = 8
	var reqBuilder strings.Builder
	for j := 1; j <= batch; j++ {
		reqBuilder.WriteString(`{"jsonrpc":"2.0","id":` + string(rune('0'+j)) + `,"method":"tools/call","params":{"name":"list_hosts","arguments":{}}}` + "\n")
	}
	batchPayload := reqBuilder.String()
	br := bufio.NewReader(outR)
	if _, err := io.WriteString(inW, initializeRequest+"\n"); err != nil {
		b.Fatal(err)
	}
	if _, err := br.ReadBytes('\n'); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := io.WriteString(inW, batchPayload); err != nil {
			b.Fatalf("write batch: %v", err)
		}
		for j := 0; j < batch; j++ {
			if _, err := br.ReadBytes('\n'); err != nil {
				b.Fatalf("read response: %v", err)
			}
		}
	}
	b.StopTimer()
	_ = inW.Close()
	if err := <-done; err != nil {
		b.Fatalf("Serve: %v", err)
	}
	_ = outW.Close()
}

func toolRunRequest(id int, session, command string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":%q,"command":%q}}}`, id, session, command)
}

func TestServeConcurrencyLimitsKeepPingAndCancelResponsive(t *testing.T) {
	started, cancelled := make(chan string, 4), make(chan string, 4)
	m := &gateManager{fakeManager: newFakeManager(), onExec: func(_ string, ctx context.Context, cmd string) {
		started <- cmd
		<-ctx.Done()
		cancelled <- cmd
	}}
	rt := New(Deps{GuestSessions: true, Manager: m})
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outR.Close(); _ = outW.Close() })
	s := NewServerWithLimits(rt, outW, io.Discard, ServerLimits{MaxConcurrentCalls: 2, MaxSessionConcurrentCalls: 1})
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR) }()
	ms := &mcpSession{t: t, inW: inW, outR: bufio.NewReader(outR), outW: outW, done: done}
	resultOf(t, ms.send(initializeRequest))
	waitStarted := func(want string) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("worker started: %q, want %q", got, want)
			}
		case <-time.After(time.Second):
			t.Fatal("worker did not start")
		}
	}
	assertLimit := func(msg map[string]any, word string) {
		t.Helper()
		r := msg["result"].(map[string]any)
		if r["isError"] != true || !strings.Contains(toolText(t, r), "UNKNOWN: "+word) {
			t.Fatalf("limit result: %v", msg)
		}
	}
	ms.sendNotification(toolRunRequest(1, "s1", "first"))
	waitStarted("first")
	assertLimit(ms.send(toolRunRequest(2, "s1", "rejected-session")), "Session")
	ms.sendNotification(toolRunRequest(3, "s2", "second"))
	waitStarted("second")
	assertLimit(ms.send(toolRunRequest(4, "s3", "rejected-global")), "Global")
	ms.sendNotification(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	if pong := ms.send(`{"jsonrpc":"2.0","id":5,"method":"ping"}`); pong["id"] != float64(5) {
		t.Fatalf("not a ping reply: %v", pong)
	}
	select {
	case name := <-cancelled:
		if name != "first" {
			t.Fatal(name)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation was blocked by concurrency limits")
	}
	if err := ms.close(); err != nil {
		t.Fatal(err)
	}
	if len(started) != 0 {
		t.Fatal("over-limit calls started workers")
	}
}

type pausedWriter struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
}

func (w *pausedWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"id":"init"`)) {
		return len(p), nil
	}
	close(w.entered)
	<-w.release
	close(w.exited)
	return len(p), nil
}

// deadlineConnWriter wraps a net.Conn instead of *os.File: Windows os.Pipe
// handles are not reliably deadline-aware, while net.Pipe provides real
// write deadlines across platforms and blocks until cancelled by the deadline.
type deadlineConnWriter struct {
	net.Conn
	entered chan struct{}
	exited  chan struct{}
}

func (w *deadlineConnWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"id":"init"`)) {
		return len(p), nil
	}
	close(w.entered)
	defer close(w.exited)
	return w.Conn.Write(p)
}

func TestServeBlockedStdoutCancelsAndDrainsBudget(t *testing.T) {
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprint("deadline=", deadline), func(t *testing.T) {
			entered, exited := make(chan struct{}), make(chan struct{})
			var writer io.Writer
			var release func()
			if deadline {
				r, w := net.Pipe()
				t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
				writer = &deadlineConnWriter{Conn: w, entered: entered, exited: exited}
			} else {
				gate := make(chan struct{})
				var once sync.Once
				release = func() { once.Do(func() { close(gate) }) }
				t.Cleanup(release)
				writer = &pausedWriter{entered: entered, exited: exited, release: gate}
			}
			inR, inW := io.Pipe()
			t.Cleanup(func() { _ = inW.Close(); _ = inR.Close() })
			m := newFakeManager()
			m.execOut = strings.Repeat("z", 256<<10)
			rt := newTestRuntime(2, time.Minute, m, nil, nil)
			id := connectOK(t, rt, "h1")
			s := NewServerWithLimits(rt, writer, io.Discard, ServerLimits{ResponseQueueSize: 1, ResponseBudgetBytes: 300 << 10})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- s.Serve(ctx, inR) }()
			if _, err := io.WriteString(inW, initializeRequest+"\n"+toolRunRequest(1, id, "large")+"\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("stdout did not block")
			}
			// The second large result cannot be encoded/queued while the
			// blocked write owns almost the entire response budget.
			for _, line := range []string{toolRunRequest(2, id, "other"), `{"jsonrpc":"2.0","id":3,"method":"ping"}`, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`} {
				if _, err := io.WriteString(inW, line+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Serve blocked behind stdout")
			}
			if !deadline {
				release()
			}
			select {
			case <-exited:
			case <-time.After(time.Second):
				t.Fatal("output writer did not exit")
			}
			timer := time.After(time.Second)
			for {
				s.responseBudget.mu.Lock()
				used := s.responseBudget.used
				s.responseBudget.mu.Unlock()
				if used == 0 {
					break
				}
				select {
				case <-timer:
					t.Fatalf("budget leaked: %d", used)
				case <-time.After(time.Millisecond):
				}
			}
		})
	}
}

func TestServeOversizedEscapedResponseReturnsCodedError(t *testing.T) {
	m := newFakeManager()
	m.execOut = strings.Repeat("<", 256)
	rt := newTestRuntime(2, time.Minute, m, nil, nil)
	id := connectOK(t, rt, "h1")
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	t.Cleanup(func() { _ = inW.Close(); _ = outR.Close(); _ = outW.Close() })
	s := NewServerWithLimits(rt, outW, io.Discard, ServerLimits{MaxResponseBytes: 1024})
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR) }()
	ms := &mcpSession{t: t, inW: inW, outR: bufio.NewReader(outR), outW: outW, done: done}
	resultOf(t, ms.send(initializeRequest))
	reply := ms.send(toolRunRequest(1, id, "will be too big"))
	result := reply["result"].(map[string]any)
	if result["isError"] != true || !strings.Contains(toolText(t, result), "UNKNOWN: response exceeds") {
		t.Fatalf("oversized reply: %v", reply)
	}
	if pong := ms.send(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); pong["id"] != float64(2) {
		t.Fatalf("bad ping: %v", pong)
	}
	if err := ms.close(); err != nil {
		t.Fatal(err)
	}
}

func TestServeRequiresInitializeBeforeTools(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), nil, nil)
	out, _ := runServer(t, rt, strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_hosts"}}`,
		initializeRequest,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`,
	}, "\n")+"\n")
	msgs := decodeLines(t, out)
	if len(msgs) != 5 {
		t.Fatalf("responses = %v", msgs)
	}
	resultOf(t, msgs[0])
	for _, msg := range msgs[1:3] {
		if code, _ := errCode(t, msg); code != -32002 {
			t.Fatalf("pre-initialize response = %v", msg)
		}
	}
	resultOf(t, msgs[3])
	if tools := resultOf(t, msgs[4])["tools"].([]any); len(tools) != 14 {
		t.Fatalf("initialized tools = %v", tools)
	}
}

func TestServeRejectsInvalidIDs(t *testing.T) {
	rt := newTestRuntime(2, time.Minute, newFakeManager(), nil, nil)
	var input strings.Builder
	ids := []string{"null", "true", "false", "[]", "{}", "1e309"}
	for _, id := range ids {
		fmt.Fprintf(&input, `{"jsonrpc":"2.0","id":%s,"method":"ping"}`+"\n", id)
	}
	out, _ := runServer(t, rt, input.String())
	msgs := decodeLines(t, out)
	if len(msgs) != len(ids) {
		t.Fatalf("responses = %v", msgs)
	}
	for i, msg := range msgs {
		if code, _ := errCode(t, msg); msg["id"] != nil || code != -32600 {
			t.Fatalf("id %s response = %v", ids[i], msg)
		}
	}
}

func TestServeCanonicalIDsForCancellationAndDuplicates(t *testing.T) {
	for _, pair := range [][2]string{{`"a"`, `"\u0061"`}, {`12300`, `123.0e+2`}, {`-0`, `0.00`}} {
		t.Run(pair[0], func(t *testing.T) {
			started, cancelled := make(chan struct{}, 1), make(chan struct{}, 1)
			m := &gateManager{fakeManager: newFakeManager(), onExec: func(_ string, ctx context.Context, _ string) {
				started <- struct{}{}
				<-ctx.Done()
				cancelled <- struct{}{}
			}}
			rt := New(Deps{GuestSessions: true, Manager: m})
			ms := newMCPSession(t, rt)
			call := func(id string) string {
				return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":"tools/call","params":{"name":"run_command","arguments":{"sessionId":"sid","command":"wait"}}}`, id)
			}
			ms.sendNotification(call(pair[0]))
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("exec never started")
			}
			ms.sendNotification(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":null}}`)
			r := resultOf(t, ms.send(call(pair[1])))
			if r["isError"] != true || !strings.Contains(toolText(t, r), "already in flight") {
				t.Fatalf("equivalent ID was accepted: %v", r)
			}
			ms.sendNotification(fmt.Sprintf(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":%s}}`, pair[1]))
			select {
			case <-cancelled:
			case <-time.After(time.Second):
				t.Fatal("equivalent ID did not cancel exec")
			}
			if err := ms.close(); err != nil {
				t.Fatal(err)
			}
		})
	}
	if rpcIDKey(json.RawMessage(`9007199254740992`)) == rpcIDKey(json.RawMessage(`9007199254740993`)) {
		t.Fatal("distinct large integer IDs collided")
	}
}

func TestServePreservesInt64ToolArguments(t *testing.T) {
	m := newFakeManager()
	rt := newTestRuntime(2, time.Minute, m, nil, nil)
	sid := connectOK(t, rt, "h1")
	ms := newMCPSession(t, rt)
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_status","arguments":{"sessionId":%q,"jobId":"job-abcdef-1234","offset":9223372036854775807}}}`, sid)
	if r := resultOf(t, ms.send(request)); r["isError"] == true {
		t.Fatalf("job_status result = %v", r)
	}
	m.mu.Lock()
	calls := append([]string(nil), m.execCmds...)
	m.mu.Unlock()
	if len(calls) != 1 || !strings.Contains(calls[0], "start=9223372036854775807;") {
		t.Fatalf("offset did not reach exec intact: %v", calls)
	}
	if err := ms.close(); err != nil {
		t.Fatal(err)
	}
}

func TestServeImmediateEOFDrainsFastCallAndCancelsSlowCall(t *testing.T) {
	for _, newline := range []string{"", "\n"} {
		rt := newTestRuntime(2, time.Minute, newFakeManager(), nil, nil)
		var out bytes.Buffer
		s := NewServer(rt, &out, io.Discard)
		input := initializeRequest + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_hosts"}}` + newline
		if err := s.Serve(context.Background(), strings.NewReader(input)); err != nil {
			t.Fatal(err)
		}
		msgs := decodeLines(t, out.String())
		if len(msgs) != 2 || msgs[1]["id"] != float64(2) {
			t.Fatalf("EOF dropped fast tool response: %s", &out)
		}
		resultOf(t, msgs[1])
	}

	cancelled := make(chan struct{}, 1)
	m := &gateManager{fakeManager: newFakeManager(), onExec: func(_ string, ctx context.Context, _ string) {
		<-ctx.Done()
		cancelled <- struct{}{}
	}}
	rt := New(Deps{GuestSessions: true, Manager: m})
	var out bytes.Buffer
	s := NewServer(rt, &out, io.Discard)
	// The tool request is the unterminated payload carried on the EOF record.
	input := initializeRequest + "\n" + toolRunRequest(2, "sid", "slow")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.Serve(ctx, strings.NewReader(input)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("EOF did not cancel the final tool call")
	}
	if ctx.Err() != nil || len(decodeLines(t, out.String())) != 1 {
		t.Fatalf("slow call exceeded the EOF grace period or returned a response: %s", &out)
	}
}
