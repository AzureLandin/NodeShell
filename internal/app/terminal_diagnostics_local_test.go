package app

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sshtest"
)

type termDiagBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *termDiagBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *termDiagBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

type termDiagRecord struct {
	Operation  string `json:"operation"`
	Outcome    string `json:"outcome"`
	Code       string `json:"code"`
	DurationMS *int64 `json:"duration_ms"`
	RecvBytes  *int64 `json:"recv_bytes"`
	EmitBytes  *int64 `json:"emit_bytes"`
	EmitBatch  *int64 `json:"emit_batches"`
	QueuePeak  *int64 `json:"queue_peak"`
	QueueWaits *int64 `json:"queue_waits"`
	WaitMS     *int64 `json:"wait_ms"`
	SinkMS     *int64 `json:"sink_ms"`
	Discarded  *bool  `json:"discarded"`
}

func termDiagDecode(t *testing.T, raw string) []termDiagRecord {
	t.Helper()
	var out []termDiagRecord
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var rec termDiagRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("diagnostic line is not JSON: %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

func termDiagCheckFields(t *testing.T, rec termDiagRecord) {
	t.Helper()
	nums := []*int64{rec.DurationMS, rec.RecvBytes, rec.EmitBytes, rec.EmitBatch, rec.QueuePeak, rec.QueueWaits, rec.WaitMS, rec.SinkMS}
	for _, n := range nums {
		if n == nil || *n < 0 {
			t.Fatalf("terminal.output missing or negative counter: %+v", rec)
		}
	}
	if rec.Discarded == nil {
		t.Fatalf("terminal.output missing discarded: %+v", rec)
	}
}

func TestTerminalDiagnosticRecordOutcomesAndClamping(t *testing.T) {
	var buf termDiagBuffer
	d := diagnosticsFromEnv(func(string) string { return "1" }, &buf)
	if d == nil {
		t.Fatal("diagnostics not enabled")
	}
	cases := []struct {
		name      string
		summary   sessions.OutputSummary
		outcome   string
		code      string
		discarded bool
		allZero   bool
	}{
		{
			"clamped ok",
			sessions.OutputSummary{Duration: -time.Second, RecvBytes: -1, EmitBytes: -2, EmitBatches: -3, QueuePeak: -4, QueueWaits: -5, Wait: -time.Second, Sink: -time.Second},
			"ok", "NONE", false, true,
		},
		{"auth error", sessions.OutputSummary{ErrorCode: apperror.AuthFailed}, "error", apperror.AuthFailed, false, false},
		{"arbitrary error code", sessions.OutputSummary{ErrorCode: "CUSTOM_SECRET_CODE"}, "error", apperror.Unknown, false, false},
		{"cancelled error", sessions.OutputSummary{ErrorCode: apperror.Cancelled}, "cancelled", apperror.Cancelled, false, false},
		{"discarded", sessions.OutputSummary{Discarded: true, RecvBytes: 4, EmitBytes: 4, EmitBatches: 1}, "cancelled", apperror.Cancelled, true, false},
	}
	for _, tc := range cases {
		d.recordTerminalOutput(tc.summary)
	}
	raw := buf.String()
	if strings.Contains(raw, "CUSTOM_SECRET_CODE") {
		t.Fatalf("terminal diagnostics leaked arbitrary code: %q", raw)
	}
	recs := termDiagDecode(t, raw)
	if len(recs) != len(cases) {
		t.Fatalf("records = %d, want %d", len(recs), len(cases))
	}
	for i, tc := range cases {
		rec := recs[i]
		if rec.Operation != string(diagOperationTerminalOutput) || rec.Outcome != tc.outcome || rec.Code != tc.code {
			t.Fatalf("%s record = %+v, want endpoint %s/%s/%s", tc.name, rec, diagOperationTerminalOutput, tc.outcome, tc.code)
		}
		termDiagCheckFields(t, rec)
		if *rec.Discarded != tc.discarded {
			t.Fatalf("%s discarded = %v, want %v", tc.name, *rec.Discarded, tc.discarded)
		}
		if tc.allZero && (*rec.DurationMS != 0 || *rec.RecvBytes != 0 || *rec.EmitBytes != 0 || *rec.EmitBatch != 0 || *rec.QueuePeak != 0 || *rec.QueueWaits != 0 || *rec.WaitMS != 0 || *rec.SinkMS != 0) {
			t.Fatalf("%s counters not clamped: %+v", tc.name, rec)
		}
	}
}

func newTermDiagApp(t *testing.T, env string) (*App, *termDiagBuffer) {
	t.Helper()
	a, _ := testApp(t)
	var buf termDiagBuffer
	a.diag = diagnosticsFromEnv(func(string) string { return env }, &buf)
	if a.transfer != nil {
		a.transfer.Dispose()
	}
	a.wireServices(context.Background())
	t.Cleanup(func() { a.shutdown(context.Background()) })
	return a, &buf
}

func termDiagConnect(t *testing.T, a *App, srv *sshtest.Server, secret string) string {
	t.Helper()
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	host, port := splitAddr(t, srv.Addr)
	created, err := a.HostsCreate(hosts.HostInput{
		Name: secret + "-host", Host: host, Port: port, Username: "user", AuthMethod: "password",
	})
	if err != nil {
		t.Fatalf("HostsCreate: %v", err)
	}
	if err := a.known.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("Remember: %v", err)
	}
	res, err := a.SessionsConnect(created.Id, sessions.ConnectOptions{Password: secret + "-password"})
	if err != nil {
		t.Fatalf("SessionsConnect: %v", err)
	}
	return res.SessionID
}

func TestTerminalDiagnosticsWiringEnabledOnceAndPrivate(t *testing.T) {
	a, buf := newTermDiagApp(t, "1")
	srv := sshtest.New(t)
	const secret = "PRIVACY_TERMINAL_WIRED_SECRET"
	sessionID := termDiagConnect(t, a, srv, secret)
	if err := a.SessionsWrite(sessionID, secret+"-data\n"); err != nil {
		t.Fatalf("SessionsWrite: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := a.SessionsDisconnect(sessionID); err != nil {
		t.Fatalf("SessionsDisconnect: %v", err)
	}
	if err := a.SessionsDisconnect(sessionID); err != nil {
		t.Fatalf("second SessionsDisconnect: %v", err)
	}
	waitFor(t, "terminal.output diagnostic", func() bool {
		return strings.Contains(buf.String(), string(diagOperationTerminalOutput))
	})
	a.sessions.DisposeAll()
	time.Sleep(30 * time.Millisecond)
	raw := buf.String()
	if strings.Contains(raw, secret) || strings.Contains(raw, sessionID) || strings.Contains(raw, "sessionId") {
		t.Fatalf("terminal diagnostics leaked runtime input: %q", raw)
	}
	var out []termDiagRecord
	for _, rec := range termDiagDecode(t, raw) {
		if rec.Operation == string(diagOperationTerminalOutput) {
			out = append(out, rec)
		}
	}
	if len(out) != 1 {
		t.Fatalf("terminal.output records = %d, want 1: %q", len(out), raw)
	}
	rec := out[0]
	termDiagCheckFields(t, rec)
	if rec.Outcome != "ok" || rec.Code != diagCodeNone || *rec.Discarded {
		t.Fatalf("terminal.output = %+v, want ok NONE not discarded", rec)
	}
}

func TestTerminalDiagnosticsWiringDisabledQuiet(t *testing.T) {
	a, buf := newTermDiagApp(t, "0")
	srv := sshtest.New(t)
	sessionID := termDiagConnect(t, a, srv, "PRIVACY_TERMINAL_DISABLED_SECRET")
	if err := a.SessionsDisconnect(sessionID); err != nil {
		t.Fatalf("SessionsDisconnect: %v", err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := buf.String(); got != "" {
		t.Fatalf("disabled terminal diagnostics emitted %q", got)
	}
}

func TestTerminalDiagnosticsWiringQuietDisposeCancelled(t *testing.T) {
	a, buf := newTermDiagApp(t, "1")
	srv := sshtest.New(t)
	sessionID := termDiagConnect(t, a, srv, "PRIVACY_TERMINAL_QUIET_SECRET")
	a.sessions.DisposeAll()
	waitFor(t, "terminal.output cancelled diagnostic", func() bool {
		return strings.Contains(buf.String(), string(diagOperationTerminalOutput))
	})
	if strings.Contains(buf.String(), sessionID) {
		t.Fatalf("quiet diagnostic leaked session id: %q", buf.String())
	}
	var out []termDiagRecord
	for _, rec := range termDiagDecode(t, buf.String()) {
		if rec.Operation == string(diagOperationTerminalOutput) {
			out = append(out, rec)
		}
	}
	if len(out) != 1 {
		t.Fatalf("terminal.output records = %d, want 1", len(out))
	}
	rec := out[0]
	termDiagCheckFields(t, rec)
	if rec.Outcome != "cancelled" || rec.Code != apperror.Cancelled || !*rec.Discarded {
		t.Fatalf("quiet terminal.output = %+v, want cancelled CANCELLED discarded", rec)
	}
}
