package app

import (
	"bytes"
	"strings"
	"testing"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sessions"
)

func TestRecordTerminalOutputWhitelistsArbitraryCode(t *testing.T) {
	var buf bytes.Buffer
	d := diagnosticsFromEnv(func(string) string { return "1" }, &buf)
	if d == nil {
		t.Fatal("diagnostics not enabled")
	}

	const sentinel = "PRIVATE_SENTINEL"
	d.recordTerminalOutput(sessions.OutputSummary{ErrorCode: sentinel})

	raw := buf.String()
	if strings.Contains(raw, sentinel) {
		t.Fatalf("terminal diagnostics leaked arbitrary code: %q", raw)
	}
	recs := decodeDiagnostics(t, &buf)
	if len(recs) != 1 {
		t.Fatalf("records = %+v, want 1", recs)
	}
	rec := recs[0]
	if rec.Operation != string(diagOperationTerminalOutput) || rec.Outcome != string(diagOutcomeError) || rec.Code != apperror.Unknown {
		t.Fatalf("record = %+v, want terminal.output error %s", rec, apperror.Unknown)
	}
}
