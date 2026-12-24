package sftpservice

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTransferManagerCompletedHistoryTieOrder(t *testing.T) {
	home := t.TempDir()
	fileA := filepath.Join(home, "fileA.txt")
	if err := os.WriteFile(fileA, []byte("contentA"), 0600); err != nil {
		t.Fatal(err)
	}

	blocker := make(chan struct{})
	var seq int
	sink := &recordingSink{}
	tm := NewTransferManager(TransferManagerDeps{
		Home: home,
		Sink: sink,
		UUID: func() string {
			id := fmt.Sprintf("task-%04d", seq)
			seq++
			return id
		},
		Runner: func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error {
			select {
			case <-blocker:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	defer func() {
		close(blocker)
		tm.Dispose()
	}()

	// Three running tasks saturate the global concurrency limit.
	for _, sessionID := range []string{"s1", "s2", "s3"} {
		if _, err := tm.EnqueueUpload(sessionID, sessionID, "/remote", []string{fileA}); err != nil {
			t.Fatalf("EnqueueUpload %s: %v", sessionID, err)
		}
	}

	const queuedCount = 205
	paths := make([]string, queuedCount)
	for i := range paths {
		paths[i] = fileA
	}
	queuedIDs, err := tm.EnqueueUpload("s4", "Session 4", "/remote", paths)
	if err != nil {
		t.Fatalf("EnqueueUpload s4: %v", err)
	}

	// All s4 tasks were created in one batch and cancelled by one batch call,
	// so finishedAt and createdAt tie and id breaks the tie deterministically.
	tm.DisposeSession("s4")

	got := tm.GetTasks()
	var s4 []TransferTaskDTO
	for _, dto := range got {
		if dto.SessionID == "s4" {
			s4 = append(s4, dto)
		}
	}
	if len(s4) != maxCompletedTaskHistory {
		t.Fatalf("s4 history size = %d, want %d", len(s4), maxCompletedTaskHistory)
	}
	wantFirst := queuedIDs[len(queuedIDs)-maxCompletedTaskHistory]
	for i, dto := range s4 {
		wantID := queuedIDs[i+len(queuedIDs)-maxCompletedTaskHistory]
		if dto.TaskID != wantID {
			t.Fatalf("s4 history[%d] = %s, want %s (first=%s)", i, dto.TaskID, wantID, wantFirst)
		}
		if dto.State != StateCancelled {
			t.Fatalf("s4 history[%d] state = %s, want %s", i, dto.State, StateCancelled)
		}
	}

	tm.mu.RLock()
	completedLen := len(tm.completed)
	var prev *Task
	for i, task := range tm.completed {
		if prev != nil && compareCompletedTasks(prev, task) > 0 {
			tm.mu.RUnlock()
			t.Fatalf("completed history not sorted at %d", i)
		}
		prev = task
	}
	tm.mu.RUnlock()
	if completedLen != maxCompletedTaskHistory {
		t.Fatalf("completed index size = %d, want %d", completedLen, maxCompletedTaskHistory)
	}
}

func TestTransferManagerDisposeBoundedHistory(t *testing.T) {
	home := t.TempDir()
	fileA := filepath.Join(home, "fileA.txt")
	if err := os.WriteFile(fileA, []byte("contentA"), 0600); err != nil {
		t.Fatal(err)
	}

	var seq int
	sink := &recordingSink{}
	tm := NewTransferManager(TransferManagerDeps{
		Home: home,
		Sink: sink,
		UUID: func() string {
			id := fmt.Sprintf("task-%04d", seq)
			seq++
			return id
		},
		Runner: func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error {
			<-ctx.Done()
			return ctx.Err()
		},
	})

	for _, sessionID := range []string{"s1", "s2", "s3"} {
		if _, err := tm.EnqueueUpload(sessionID, sessionID, "/remote", []string{fileA}); err != nil {
			t.Fatalf("EnqueueUpload %s: %v", sessionID, err)
		}
	}

	const queuedCount = 205
	paths := make([]string, queuedCount)
	for i := range paths {
		paths[i] = fileA
	}
	queuedIDs, err := tm.EnqueueUpload("s4", "Session 4", "/remote", paths)
	if err != nil {
		t.Fatalf("EnqueueUpload s4: %v", err)
	}

	tm.Dispose()

	tm.mu.RLock()
	if len(tm.tasks) != maxCompletedTaskHistory {
		tm.mu.RUnlock()
		t.Fatalf("tasks after Dispose = %d, want %d", len(tm.tasks), maxCompletedTaskHistory)
	}
	if len(tm.completed) != maxCompletedTaskHistory {
		tm.mu.RUnlock()
		t.Fatalf("completed after Dispose = %d, want %d", len(tm.completed), maxCompletedTaskHistory)
	}
	for id, task := range tm.tasks {
		if !isTerminalTransferState(task.state) {
			tm.mu.RUnlock()
			t.Fatalf("task %s state after Dispose = %s, want terminal", id, task.state)
		}
	}
	for i, task := range tm.completed {
		if current, ok := tm.tasks[task.id]; !ok || current != task {
			tm.mu.RUnlock()
			t.Fatalf("completed[%d] %s missing or replaced in tasks", i, task.id)
		}
		if i > 0 && compareCompletedTasks(tm.completed[i-1], task) > 0 {
			tm.mu.RUnlock()
			t.Fatalf("completed history not sorted at %d", i)
		}
	}
	if _, ok := tm.tasks[queuedIDs[0]]; ok {
		tm.mu.RUnlock()
		t.Fatalf("oldest queued task %s should have been evicted", queuedIDs[0])
	}
	if _, ok := tm.tasks[queuedIDs[len(queuedIDs)-1]]; !ok {
		tm.mu.RUnlock()
		t.Fatalf("newest queued task %s should have been kept", queuedIDs[len(queuedIDs)-1])
	}
	tm.mu.RUnlock()

	// All queued cancellations are emitted even if they are immediately pruned
	// out of the bounded history.
	cancelledEvents := make(map[string]bool)
	for _, dto := range sink.TaskEvents() {
		if dto.State == StateCancelled {
			cancelledEvents[dto.TaskID] = true
		}
	}
	for _, id := range queuedIDs {
		if !cancelledEvents[id] {
			t.Fatalf("missing cancelled event for queued task %s", id)
		}
	}

	if err := tm.ClearCompleted(); err != nil {
		t.Fatalf("ClearCompleted: %v", err)
	}
	tm.mu.RLock()
	tasksAfterClear := len(tm.tasks)
	historyAfterClear := len(tm.completed)
	tm.mu.RUnlock()
	if tasksAfterClear != 0 || historyAfterClear != 0 {
		t.Fatalf("after ClearCompleted tasks=%d history=%d, want 0/0", tasksAfterClear, historyAfterClear)
	}
}

func waitForTaskEvent(t *testing.T, sink *recordingSink, taskID string, want TransferState) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, dto := range sink.TaskEvents() {
			if dto.TaskID == taskID && dto.State == want {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never emitted state %s", taskID, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestTransferManagerLateProgressAfterSuccessAndClear(t *testing.T) {
	home := t.TempDir()
	fileA := filepath.Join(home, "fileA.txt")
	if err := os.WriteFile(fileA, []byte("contentA"), 0600); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	captured := make(chan func(int64, int64, bool), 1)
	sink := &recordingSink{}
	tm := NewTransferManager(TransferManagerDeps{
		Home: home,
		Sink: sink,
		Runner: func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error {
			onProgress(50, 100, false)
			captured <- onProgress
			close(started)
			<-release
			return nil
		},
	})

	ids, err := tm.EnqueueUpload("s1", "Session 1", "/remote", []string{fileA})
	if err != nil {
		t.Fatalf("EnqueueUpload: %v", err)
	}
	taskID := ids[0]
	progress := <-captured
	<-started
	close(release)
	waitForTaskEvent(t, sink, taskID, StateSucceeded)

	dto := findTaskDTO(tm.GetTasks(), taskID)
	if dto.State != StateSucceeded || dto.Transferred != 100 || dto.Total != 100 {
		t.Fatalf("completed dto = %+v, want succeeded transferred=100 total=100", dto)
	}
	eventsBefore := len(sink.TaskEvents())

	// Stale captured callbacks after success must be ignored entirely.
	progress(10, 100, false)
	progress(100, 100, true)
	progress(200, 200, true)

	dto = findTaskDTO(tm.GetTasks(), taskID)
	if dto.State != StateSucceeded || dto.Transferred != 100 || dto.Total != 100 {
		t.Fatalf("dto after late progress = %+v, want unchanged succeeded 100/100", dto)
	}
	if eventsAfter := len(sink.TaskEvents()); eventsAfter != eventsBefore {
		t.Fatalf("late progress emitted %d extra events", eventsAfter-eventsBefore)
	}

	if err := tm.Clear(taskID); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	eventsAfterClear := len(sink.TaskEvents())
	progress(60, 100, false)
	progress(100, 100, true)
	if eventsAfter := len(sink.TaskEvents()); eventsAfter != eventsAfterClear {
		t.Fatalf("progress after Clear emitted %d extra events", eventsAfter-eventsAfterClear)
	}
	if findTaskDTO(tm.GetTasks(), taskID).TaskID != "" {
		t.Fatalf("cleared task %s reappeared", taskID)
	}
	tm.mu.RLock()
	historyLen := len(tm.completed)
	tm.mu.RUnlock()
	if historyLen != 0 {
		t.Fatalf("completed history after Clear = %d, want 0", historyLen)
	}

	tm.Dispose()
}

func TestTransferManagerProgressIgnoresRegressionsAndFinalizedCallbacks(t *testing.T) {
	home := t.TempDir()
	fileA := filepath.Join(home, "fileA.txt")
	if err := os.WriteFile(fileA, []byte("contentA"), 0600); err != nil {
		t.Fatal(err)
	}

	type probe struct {
		transferred int64
		total       int64
		state       TransferState
	}
	snaps := make(chan probe, 5)
	sink := &recordingSink{}
	var tm *TransferManager
	tm = NewTransferManager(TransferManagerDeps{
		Home: home,
		Sink: sink,
		Runner: func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error {
			snapshot := func() probe {
				tm.mu.RLock()
				defer tm.mu.RUnlock()
				return probe{transferred: task.transferred, total: task.total, state: task.state}
			}
			onProgress(50, 100, false)
			snaps <- snapshot()
			onProgress(20, 100, false) // transferred regression
			snaps <- snapshot()
			onProgress(60, 80, false) // total regression: stale callback ignored
			snaps <- snapshot()
			onProgress(60, 100, true) // enter finalizing
			snaps <- snapshot()
			onProgress(80, 100, false) // stale non-finalizing callback
			snaps <- snapshot()
			return nil
		},
	})

	ids, err := tm.EnqueueUpload("s1", "Session 1", "/remote", []string{fileA})
	if err != nil {
		t.Fatalf("EnqueueUpload: %v", err)
	}
	taskID := ids[0]
	waitForTaskState(t, tm, taskID, StateSucceeded)

	want := []probe{
		{transferred: 50, total: 100, state: StateRunning},
		{transferred: 50, total: 100, state: StateRunning},
		{transferred: 50, total: 100, state: StateRunning},
		{transferred: 60, total: 100, state: StateFinalizing},
		{transferred: 60, total: 100, state: StateFinalizing},
	}
	for i, wantSnap := range want {
		got := <-snaps
		if got != wantSnap {
			t.Fatalf("snapshot %d = %+v, want %+v", i, got, wantSnap)
		}
	}

	dto := findTaskDTO(tm.GetTasks(), taskID)
	if dto.State != StateSucceeded || dto.Transferred != 100 || dto.Total != 100 {
		t.Fatalf("final dto = %+v, want succeeded 100/100", dto)
	}
	tm.Dispose()
}

func TestTransferManagerFirstProgressTotalAuthoritative(t *testing.T) {
	cases := []struct {
		name            string
		firstTotal      int64
		wantTransferred int64
		wantTotal       int64
	}{
		{name: "smaller than enqueue hint", firstTotal: 50, wantTransferred: 50, wantTotal: 50},
		{name: "larger than enqueue hint", firstTotal: 800, wantTransferred: 800, wantTotal: 800},
		{name: "zero length", firstTotal: 0, wantTransferred: 0, wantTotal: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			fileA := filepath.Join(home, "fileA.txt")
			if err := os.WriteFile(fileA, make([]byte, 500), 0600); err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{}
			tm := NewTransferManager(TransferManagerDeps{
				Home: home,
				Sink: sink,
				Runner: func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error {
					onProgress(0, tc.firstTotal, false)
					onProgress(tc.firstTotal, tc.firstTotal, true)
					return nil
				},
			})
			defer tm.Dispose()

			ids, err := tm.EnqueueUpload("s1", "Session 1", "/remote", []string{fileA})
			if err != nil || len(ids) != 1 {
				t.Fatalf("EnqueueUpload = %v, %v", ids, err)
			}
			taskID := ids[0]
			waitForTaskEvent(t, sink, taskID, StateSucceeded)

			dto := findTaskDTO(tm.GetTasks(), taskID)
			if dto.State != StateSucceeded || dto.Transferred != tc.wantTransferred || dto.Total != tc.wantTotal {
				t.Fatalf("final dto = %+v, want succeeded %d/%d", dto, tc.wantTransferred, tc.wantTotal)
			}
			var sawFinalizing bool
			for _, event := range sink.TaskEvents() {
				if event.TaskID != taskID || event.State != StateFinalizing {
					continue
				}
				sawFinalizing = true
				if event.Transferred != tc.wantTransferred || event.Total != tc.wantTotal {
					t.Fatalf("finalizing event = %+v, want %d/%d", event, tc.wantTransferred, tc.wantTotal)
				}
			}
			if !sawFinalizing {
				t.Fatalf("missing finalizing event for task %s", taskID)
			}
		})
	}
}

func findTaskDTO(tasks []TransferTaskDTO, taskID string) TransferTaskDTO {
	for _, dto := range tasks {
		if dto.TaskID == taskID {
			return dto
		}
	}
	return TransferTaskDTO{}
}

func BenchmarkTransferManagerSteadyStateCompletion(b *testing.B) {
	home := b.TempDir()
	tm := NewTransferManager(TransferManagerDeps{Home: home})

	tm.mu.Lock()
	// Seed a full sorted history through real bookkeeping.
	for i := 0; i < maxCompletedTaskHistory; i++ {
		task := &Task{
			id:         fmt.Sprintf("hist-%04d", i),
			sessionID:  "s",
			state:      StateSucceeded,
			createdAt:  int64(i),
			finishedAt: int64(i),
		}
		tm.tasks[task.id] = task
		tm.recordCompletedLocked(task)
	}
	// Add 2000 unrelated pending tasks that must not be scanned per completion.
	for i := 0; i < 2000; i++ {
		task := &Task{
			id:        fmt.Sprintf("pending-%04d", i),
			sessionID: "p",
			state:     StateQueued,
			createdAt: int64(i),
		}
		tm.tasks[task.id] = task
	}
	tm.mu.Unlock()

	const poolSize = 1024
	pool := make([]Task, poolSize)
	for i := range pool {
		pool[i].id = fmt.Sprintf("done-%06d", i)
		pool[i].sessionID = "s"
		pool[i].total = 100
	}

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		task := &pool[i%poolSize]
		task.state = StateRunning
		task.transferred = 0
		task.createdAt = int64(i)
		task.finishedAt = 0
		task.err = ""

		tm.mu.Lock()
		tm.tasks[task.id] = task
		tm.runningGlobal = 1
		tm.runningSession["s"] = 1
		tm.completeTaskLocked(task, ctx, nil)
		tm.mu.Unlock()
	}
}
