package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sessions"
)

type diagnosticJSON struct {
	Operation  string `json:"operation"`
	Outcome    string `json:"outcome"`
	Code       string `json:"code"`
	DurationMS *int64 `json:"duration_ms"`
}

func decodeDiagnostics(t *testing.T, buf *bytes.Buffer) []diagnosticJSON {
	t.Helper()
	var out []diagnosticJSON
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec diagnosticJSON
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("diagnostic line is not JSON: %q: %v", line, err)
		}
		if rec.DurationMS == nil || *rec.DurationMS < 0 {
			t.Fatalf("diagnostic missing non-negative duration_ms: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func TestDiagnosticsOffByDefault(t *testing.T) {
	for _, env := range []string{"", "0", "true"} {
		var buf bytes.Buffer
		d := diagnosticsFromEnv(func(string) string { return env }, &buf)
		d.record(diagOperationSessionsConnect, errors.New("raw secret failure"), time.Millisecond)
		if buf.Len() != 0 {
			t.Fatalf("NODESHELL_DIAGNOSTICS=%q emitted %q, want no output", env, buf.String())
		}
	}

	var buf bytes.Buffer
	a := NewApp()
	a.diag = diagnosticsFromEnv(func(string) string { return "" }, &buf)
	if err := a.SessionsDisconnect("secret-session"); err == nil {
		t.Fatal("SessionsDisconnect on uninitialised App must error")
	}
	if buf.Len() != 0 {
		t.Fatalf("disabled diagnostics emitted %q", buf.String())
	}
}

func TestDiagnosticsSanitizesBindings(t *testing.T) {
	var buf bytes.Buffer
	a := NewApp()
	a.diag = diagnosticsFromEnv(func(string) string { return "1" }, &buf)

	const secret = "top-secret-argument"
	if _, err := a.SessionsConnect(secret+"-host", sessions.ConnectOptions{Password: secret + "-password"}); err == nil {
		t.Fatal("SessionsConnect on uninitialised App must error")
	}
	if err := a.SessionsDisconnect(secret + "-session"); err == nil {
		t.Fatal("SessionsDisconnect on uninitialised App must error")
	}
	if _, err := a.TransferEnqueueUpload(secret+"-session", secret+"-dir", []string{"/" + secret + "-local"}); err == nil {
		t.Fatal("TransferEnqueueUpload on uninitialised App must error")
	}
	if _, err := a.TransferEnqueueDownload(secret+"-session", "/"+secret+"-remote", "/"+secret+"-local"); err == nil {
		t.Fatal("TransferEnqueueDownload on uninitialised App must error")
	}
	if _, err := a.TransferChooseUploadFiles(secret+"-session", secret+"-dir"); err == nil {
		t.Fatal("TransferChooseUploadFiles on uninitialised App must error")
	}
	if _, err := a.TransferChooseDownloadTarget(secret+"-session", "/"+secret+"-remote", secret); err == nil {
		t.Fatal("TransferChooseDownloadTarget on uninitialised App must error")
	}
	if _, err := a.TransferRetry(secret + "-task"); err == nil {
		t.Fatal("TransferRetry on uninitialised App must error")
	}

	raw := buf.String()
	if strings.Contains(raw, secret) || strings.Contains(raw, "backend not initialised") {
		t.Fatalf("diagnostics leaked raw input or error text: %q", raw)
	}
	recs := decodeDiagnostics(t, &buf)
	wantOps := []string{
		"sessions.connect",
		"sessions.disconnect",
		"transfer.enqueue_upload",
		"transfer.enqueue_download",
		"transfer.choose_upload_files",
		"transfer.choose_download_target",
		"transfer.retry",
	}
	if len(recs) != len(wantOps) {
		t.Fatalf("records = %+v, want %d operations", recs, len(wantOps))
	}
	for i, want := range wantOps {
		rec := recs[i]
		if rec.Operation != want || rec.Outcome != "error" || rec.Code != apperror.Unknown {
			t.Fatalf("record[%d] = %+v, want operation=%s outcome=error code=%s", i, rec, want, apperror.Unknown)
		}
	}
}

func TestDiagnosticsWhitelistsCodesAndSuccess(t *testing.T) {
	var buf bytes.Buffer
	a, _ := testApp(t)
	a.diag = diagnosticsFromEnv(func(string) string { return "1" }, &buf)

	const secret = "raw-secret-detail"
	if err := a.SessionsDisconnect(secret + "-session"); err != nil {
		t.Fatalf("SessionsDisconnect unknown session: %v", err)
	}
	for _, err := range []error{
		apperror.New(apperror.AuthFailed, secret),
		apperror.New("CUSTOM_SECRET_CODE", secret),
		errors.New(secret),
	} {
		a.diagnose(diagOperationTransferRetry, &err)()
	}

	raw := buf.String()
	if strings.Contains(raw, secret) || strings.Contains(raw, "CUSTOM_SECRET_CODE") {
		t.Fatalf("diagnostics leaked raw error text or arbitrary code: %q", raw)
	}
	recs := decodeDiagnostics(t, &buf)
	if len(recs) != 4 {
		t.Fatalf("records = %+v, want 4", recs)
	}
	if recs[0].Operation != "sessions.disconnect" || recs[0].Outcome != "ok" || recs[0].Code != "NONE" {
		t.Fatalf("success record = %+v", recs[0])
	}
	wantCodes := []string{apperror.AuthFailed, apperror.Unknown, apperror.Unknown}
	for i, want := range wantCodes {
		rec := recs[i+1]
		if rec.Operation != "transfer.retry" || rec.Outcome != "error" || rec.Code != want {
			t.Fatalf("error record[%d] = %+v, want code %s", i, rec, want)
		}
	}
}

func TestDiagnosticsCancelledOutcomePreservesPrivacy(t *testing.T) {
	var buf bytes.Buffer
	a, _ := testApp(t)
	a.diag = diagnosticsFromEnv(func(string) string { return "1" }, &buf)

	const secret = "secret-cancelled-detail"
	err := apperror.Wrap(apperror.Cancelled, secret, errors.New(secret))
	a.diagnose(diagOperationTransferCancel, &err)()

	raw := buf.String()
	if strings.Contains(raw, secret) {
		t.Fatalf("cancelled diagnostics leaked raw error text: %q", raw)
	}
	recs := decodeDiagnostics(t, &buf)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want 1", recs)
	}
	rec := recs[0]
	if rec.Operation != "transfer.cancel" || rec.Outcome != "cancelled" || rec.Code != apperror.Cancelled {
		t.Fatalf("cancelled record = %+v, want transfer.cancel cancelled CANCELLED", rec)
	}
}

func TestDiagnosticsLifecycle(t *testing.T) {
	var buf bytes.Buffer
	a, _ := testApp(t)
	a.diag = diagnosticsFromEnv(func(string) string { return "1" }, &buf)

	a.startup(context.Background())
	a.shutdown(context.Background())

	recs := decodeDiagnostics(t, &buf)
	if len(recs) != 2 {
		t.Fatalf("records = %+v, want startup and shutdown", recs)
	}
	for i, want := range []string{"gui.startup", "gui.shutdown"} {
		if recs[i].Operation != want || recs[i].Outcome != "ok" || recs[i].Code != "NONE" {
			t.Fatalf("record[%d] = %+v, want %s ok NONE", i, recs[i], want)
		}
	}
}

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() {
		os.Stderr = orig
		_ = r.Close()
	}()
	fn()
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestDiagnosticsStartupFailureSuppressesRawStderr(t *testing.T) {
	orig := resolveDataDir
	defer func() { resolveDataDir = orig }()
	const secretPath = "/private/secret-data-dir"
	resolveDataDir = func() (string, error) {
		return "", errors.New("cannot open " + secretPath)
	}

	var buf bytes.Buffer
	a := NewApp()
	a.diag = diagnosticsFromEnv(func(string) string { return "1" }, &buf)
	stderr := captureStderr(t, func() {
		a.startup(context.Background())
	})
	if stderr != "" {
		t.Fatalf("diagnostics startup wrote raw stderr: %q", stderr)
	}
	if strings.Contains(buf.String(), secretPath) || strings.Contains(buf.String(), "cannot open") {
		t.Fatalf("diagnostics startup leaked raw error text: %q", buf.String())
	}
	recs := decodeDiagnostics(t, &buf)
	if len(recs) != 1 || recs[0].Operation != "gui.startup" || recs[0].Outcome != "error" || recs[0].Code != apperror.Unknown {
		t.Fatalf("startup records = %+v, want one gui.startup error UNKNOWN", recs)
	}
}

func TestStartupFailurePreservesStderrWhenDiagnosticsDisabled(t *testing.T) {
	orig := resolveDataDir
	defer func() { resolveDataDir = orig }()
	resolveDataDir = func() (string, error) {
		return "", errors.New("no home")
	}

	a := NewApp()
	a.diag = nil
	stderr := captureStderr(t, func() {
		a.startup(context.Background())
	})
	if !strings.Contains(stderr, "nodeshell: resolve data dir: no home") {
		t.Fatalf("disabled startup stderr = %q, want raw diagnostic", stderr)
	}
}
