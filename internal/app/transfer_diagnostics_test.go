package app

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sftpservice"
)

type syncBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

type recordedEvent struct {
	event   string
	payload any
}

type recordingEventSink struct {
	events []recordedEvent
}

func (s *recordingEventSink) Emit(event string, payload any) {
	s.events = append(s.events, recordedEvent{event: event, payload: payload})
}

type transferDiagnosticJSON struct {
	Operation  string `json:"operation"`
	Outcome    string `json:"outcome"`
	Code       string `json:"code"`
	Direction  string `json:"direction"`
	QueueMS    *int64 `json:"queue_ms"`
	RunMS      *int64 `json:"run_ms"`
	DurationMS *int64 `json:"duration_ms"`
}

func decodeTransferDiagnostics(t *testing.T, raw string) []transferDiagnosticJSON {
	t.Helper()
	var out []transferDiagnosticJSON
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var rec transferDiagnosticJSON
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("diagnostic line is not JSON: %q: %v", line, err)
		}
		if rec.DurationMS == nil || *rec.DurationMS < 0 {
			t.Fatalf("diagnostic missing non-negative duration_ms: %q", line)
		}
		if rec.QueueMS != nil && *rec.QueueMS < 0 {
			t.Fatalf("transfer diagnostic has negative queue_ms: %q", line)
		}
		if rec.RunMS != nil && *rec.RunMS < 0 {
			t.Fatalf("transfer diagnostic has negative run_ms: %q", line)
		}
		out = append(out, rec)
	}
	return out
}

func withTransferState(base sftpservice.TransferTaskDTO, state sftpservice.TransferState, direction sftpservice.TransferDirection) sftpservice.TransferTaskDTO {
	base.State = state
	base.Direction = direction
	return base
}

func TestTransferDiagnosticSinkForwardsAndLogsTerminalOnly(t *testing.T) {
	var buf syncBuffer
	d := diagnosticsFromEnv(func(string) string { return "1" }, &buf)
	next := &recordingEventSink{}
	sink := newTransferDiagnosticSink(next, d)

	const secret = "PRIVACY_SENTINEL_TRANSFER"
	base := sftpservice.TransferTaskDTO{
		TaskID: secret + "-task", SessionID: secret + "-session", SessionTitle: secret + "-title",
		Name: secret + "-name", RemotePath: "/" + secret + "-remote", Error: secret + "-error",
		CreatedAt: 1000, StartedAt: 1200, FinishedAt: 1700,
	}
	succeeded := withTransferState(base, sftpservice.StateSucceeded, sftpservice.DirectionUpload)
	failed := withTransferState(base, sftpservice.StateFailed, sftpservice.DirectionDownload)
	failed.CreatedAt, failed.StartedAt, failed.FinishedAt = 2000, 2300, 2600
	cancelled := withTransferState(base, sftpservice.StateCancelled, sftpservice.DirectionUpload)
	cancelled.CreatedAt, cancelled.StartedAt, cancelled.FinishedAt = 300, 0, 450
	invalidDirection := withTransferState(base, sftpservice.StateSucceeded, sftpservice.TransferDirection(secret+"-direction"))
	invalidState := withTransferState(base, sftpservice.TransferState(secret+"-state"), sftpservice.DirectionDownload)
	nonDTO := map[string]any{"secret": secret}

	// Every emitted event must be forwarded unchanged; only valid terminal task
	// events produce a diagnostic record.
	emitted := []recordedEvent{
		{sftpservice.EventTransferTask, withTransferState(base, sftpservice.StateQueued, sftpservice.DirectionUpload)},
		{sftpservice.EventTransferTask, withTransferState(base, sftpservice.StateRunning, sftpservice.DirectionUpload)},
		{sftpservice.EventTransferTask, withTransferState(base, sftpservice.StateFinalizing, sftpservice.DirectionUpload)},
		{"sftp:transferProgress", succeeded},
		{sftpservice.EventTransferTask, nonDTO},
		{sftpservice.EventTransferTask, succeeded},
		{sftpservice.EventTransferTask, failed},
		{sftpservice.EventTransferTask, cancelled},
		{sftpservice.EventTransferTask, invalidDirection},
		{sftpservice.EventTransferTask, invalidState},
	}
	for _, ev := range emitted {
		sink.Emit(ev.event, ev.payload)
	}
	if !reflect.DeepEqual(next.events, emitted) {
		t.Fatalf("forwarded events = %#v, want unchanged %#v", next.events, emitted)
	}

	raw := buf.String()
	if strings.Contains(raw, secret) {
		t.Fatalf("transfer diagnostics leaked runtime input: %q", raw)
	}
	recs := decodeTransferDiagnostics(t, raw)
	want := []struct {
		outcome, code, direction string
		queue, run               int64
	}{
		{string(diagOutcomeOK), diagCodeNone, "upload", 200, 500},
		{string(diagOutcomeError), apperror.Unknown, "download", 300, 300},
		{"cancelled", apperror.Cancelled, "upload", 150, 0},
	}
	if len(recs) != len(want) {
		t.Fatalf("records = %+v, want %d terminal records", recs, len(want))
	}
	for i, w := range want {
		rec := recs[i]
		if rec.Operation != string(diagOperationTransferTask) || rec.Outcome != w.outcome || rec.Code != w.code || rec.Direction != w.direction {
			t.Fatalf("record[%d] = %+v, want op=transfer.task outcome=%s code=%s direction=%s", i, rec, w.outcome, w.code, w.direction)
		}
		if rec.QueueMS == nil || rec.RunMS == nil || *rec.QueueMS != w.queue || *rec.RunMS != w.run || *rec.DurationMS != w.queue+w.run {
			t.Fatalf("record[%d] timings = %+v, want queue=%d run=%d", i, rec, w.queue, w.run)
		}
	}
}

func TestTransferDiagnosticTimingsClampInvalidValues(t *testing.T) {
	var buf syncBuffer
	d := diagnosticsFromEnv(func(string) string { return "1" }, &buf)
	sink := newTransferDiagnosticSink(nil, d)

	cases := []struct {
		name                       string
		created, started, finished int64
		wantQueue, wantRun         int64
	}{
		{"normal", 1000, 1200, 1700, 200, 500},
		{"started before created", 5000, 1000, 7000, 0, 6000},
		{"finished before started", 100, 200, 150, 100, 0},
		{"zero timestamps", 0, 0, 0, 0, 0},
		{"never started queued cancel", 300, 0, 450, 150, 0},
		{"never started invalid finish", 500, 0, 100, 0, 0},
		{"negative finished", 100, 200, -50, 100, 0},
	}
	for _, tc := range cases {
		sink.Emit(sftpservice.EventTransferTask, sftpservice.TransferTaskDTO{
			TaskID: tc.name, Direction: sftpservice.DirectionDownload, State: sftpservice.StateSucceeded,
			CreatedAt: tc.created, StartedAt: tc.started, FinishedAt: tc.finished,
		})
	}
	raw := buf.String()
	if strings.Contains(raw, "started before created") {
		t.Fatalf("diagnostics leaked task id/name: %q", raw)
	}
	recs := decodeTransferDiagnostics(t, raw)
	if len(recs) != len(cases) {
		t.Fatalf("records = %+v, want %d", recs, len(cases))
	}
	for i, tc := range cases {
		rec := recs[i]
		if rec.Operation != string(diagOperationTransferTask) || rec.QueueMS == nil || rec.RunMS == nil {
			t.Fatalf("%s record = %+v, want transfer.task with timings", tc.name, rec)
		}
		if *rec.QueueMS != tc.wantQueue || *rec.RunMS != tc.wantRun {
			t.Fatalf("%s timings = (%d, %d), want (%d, %d)", tc.name, *rec.QueueMS, *rec.RunMS, tc.wantQueue, tc.wantRun)
		}
	}
}

func TestTransferDiagnosticSinkDisabledBypassesLogging(t *testing.T) {
	var buf syncBuffer
	next := &recordingEventSink{}
	sink := newTransferDiagnosticSink(next, nil)
	dto := sftpservice.TransferTaskDTO{
		TaskID: "disabled-task-id", Direction: sftpservice.DirectionUpload, State: sftpservice.StateFailed,
		Error: "disabled-secret-error", CreatedAt: 100, StartedAt: 120, FinishedAt: 150,
	}
	sink.Emit(sftpservice.EventTransferTask, dto)
	if want := []recordedEvent{{sftpservice.EventTransferTask, dto}}; !reflect.DeepEqual(next.events, want) {
		t.Fatalf("disabled sink did not forward unchanged exactly once: %#v", next.events)
	}
	if buf.String() != "" {
		t.Fatalf("disabled sink logged %q", buf.String())
	}
}

// newTransferDiagnosticsApp re-wires the real services from testApp after
// installing the diagnostic sink, so the actual TransferManager is exercised.
func newTransferDiagnosticsApp(t *testing.T, env string) (*App, *syncBuffer) {
	t.Helper()
	a, _ := testApp(t)
	var buf syncBuffer
	a.diag = diagnosticsFromEnv(func(string) string { return env }, &buf)
	if a.transfer != nil {
		a.transfer.Dispose()
	}
	a.wireServices(context.Background())
	t.Cleanup(func() { a.transfer.Dispose() })
	return a, &buf
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTransferDiagnosticsWiringWithRealManager(t *testing.T) {
	const secret = "PRIVACY_SENTINEL_WIRED"
	for _, tc := range []struct {
		name, env string
		enabled   bool
	}{
		{"enabled", "1", true},
		{"disabled", "0", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, buf := newTransferDiagnosticsApp(t, tc.env)
			id, err := a.transfer.EnqueueDownload(secret+"-session", secret+"-title", "/"+secret+"-remote", filepath.Join(a.home, "out.bin"))
			if err != nil {
				t.Fatalf("EnqueueDownload: %v", err)
			}
			waitFor(t, "failed transfer task", func() bool {
				for _, task := range a.transfer.GetTasks() {
					if task.TaskID == id && task.State == sftpservice.StateFailed {
						return true
					}
				}
				return false
			})
			if tasks, err := a.TransferGetTasks(); err != nil || len(tasks) != 1 {
				t.Fatalf("TransferGetTasks = (%+v, %v), want one task", tasks, err)
			}
			if err := a.TransferCancel(secret + "-cancel"); err == nil {
				t.Fatal("TransferCancel unknown task must error")
			}
			if err := a.TransferClear(secret + "-clear"); err != nil {
				t.Fatalf("TransferClear unknown task: %v", err)
			}
			if err := a.TransferClearCompleted(); err != nil {
				t.Fatalf("TransferClearCompleted: %v", err)
			}
			if !tc.enabled {
				if buf.String() != "" {
					t.Fatalf("disabled wiring logged %q", buf.String())
				}
				return
			}

			wantOps := map[string]struct{ outcome, code, direction string }{
				"transfer.task":            {string(diagOutcomeError), apperror.Unknown, "download"},
				"transfer.list":            {string(diagOutcomeOK), diagCodeNone, ""},
				"transfer.cancel":          {string(diagOutcomeError), apperror.Unknown, ""},
				"transfer.clear":           {string(diagOutcomeOK), diagCodeNone, ""},
				"transfer.clear_completed": {string(diagOutcomeOK), diagCodeNone, ""},
			}
			var raw string
			waitFor(t, "all diagnostic operations", func() bool {
				raw = buf.String()
				for op := range wantOps {
					if !strings.Contains(raw, op) {
						return false
					}
				}
				return true
			})
			if strings.Contains(raw, secret) {
				t.Fatalf("wired diagnostics leaked runtime input: %q", raw)
			}
			recs := decodeTransferDiagnostics(t, raw)
			byOp := map[string]transferDiagnosticJSON{}
			for _, rec := range recs {
				byOp[rec.Operation] = rec
			}
			if len(recs) != len(wantOps) || len(byOp) != len(wantOps) {
				t.Fatalf("records = %+v, want one each for %d operations", recs, len(wantOps))
			}
			for op, want := range wantOps {
				rec, ok := byOp[op]
				if !ok {
					t.Fatalf("missing diagnostic operation %q in %q", op, raw)
				}
				if rec.Outcome != want.outcome || rec.Code != want.code {
					t.Fatalf("%s record = %+v, want outcome=%s code=%s", op, rec, want.outcome, want.code)
				}
				if want.direction != "" && (rec.Direction != want.direction || rec.QueueMS == nil || rec.RunMS == nil || rec.DurationMS == nil) {
					t.Fatalf("%s record = %+v, want direction=%s with timings", op, rec, want.direction)
				}
			}
		})
	}
}
