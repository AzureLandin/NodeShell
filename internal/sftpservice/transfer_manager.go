package sftpservice

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"nodeshell/internal/apperror"
	"nodeshell/internal/localpathguard"
)

// EventTransferTask is the Wails event name for task state updates.
const EventTransferTask = "transfer:task"

// TransferDirection indicates whether the file is being uploaded or downloaded.
type TransferDirection string

const (
	DirectionUpload   TransferDirection = "upload"
	DirectionDownload TransferDirection = "download"
)

// TransferState indicates the lifecycle state of a transfer task.
type TransferState string

const (
	StateQueued     TransferState = "queued"
	StateRunning    TransferState = "running"
	StateFinalizing TransferState = "finalizing"
	StateSucceeded  TransferState = "succeeded"
	StateFailed     TransferState = "failed"
	StateCancelled  TransferState = "cancelled"
)

// TransferTaskDTO is the public shape transmitted across IPC to the frontend.
type TransferTaskDTO struct {
	TaskID       string            `json:"taskId"`
	SessionID    string            `json:"sessionId"`
	SessionTitle string            `json:"sessionTitle"`
	Direction    TransferDirection `json:"direction"`
	Name         string            `json:"name"`
	RemotePath   string            `json:"remotePath"`
	Transferred  int64             `json:"transferred"`
	Total        int64             `json:"total"`
	State        TransferState     `json:"state"`
	Error        string            `json:"error,omitempty"`
	CreatedAt    int64             `json:"createdAt"`
	StartedAt    int64             `json:"startedAt,omitempty"`
	FinishedAt   int64             `json:"finishedAt,omitempty"`
	RetryOf      string            `json:"retryOf,omitempty"`
}

// Task represents an internal transfer task item managed by TransferManager.
type Task struct {
	id                 string
	sessionID          string
	sessionTitle       string
	direction          TransferDirection
	name               string
	remoteDir          string // for upload: target remote directory
	remotePath         string // for download: source remote file; for upload: remoteDir/name
	localPath          string // for upload: source file; for download: target local file
	transferred        int64
	total              int64
	totalAuthoritative bool // first progress total overrides the enqueue size hint
	state              TransferState
	err                string
	createdAt          int64
	startedAt          int64
	finishedAt         int64
	retryOf            string

	cancel context.CancelFunc
}

func (t *Task) toDTO() TransferTaskDTO {
	return TransferTaskDTO{
		TaskID:       t.id,
		SessionID:    t.sessionID,
		SessionTitle: t.sessionTitle,
		Direction:    t.direction,
		Name:         t.name,
		RemotePath:   t.remotePath,
		Transferred:  t.transferred,
		Total:        t.total,
		State:        t.state,
		Error:        t.err,
		CreatedAt:    t.createdAt,
		StartedAt:    t.startedAt,
		FinishedAt:   t.finishedAt,
		RetryOf:      t.retryOf,
	}
}

// TransferRunner is a custom transfer execution function (used for testing or custom engines).
type TransferRunner func(ctx context.Context, task *Task, onProgress func(transferred, total int64, finalizing bool)) error

// TransferManagerDeps wires dependencies for TransferManager.
type TransferManagerDeps struct {
	SFTP   *Service
	Sink   EventSink
	Home   string
	UUID   func() string
	Runner TransferRunner
}

// TransferManager manages multi-file transfers with global and per-session concurrency limits.
type TransferManager struct {
	mu             sync.RWMutex
	wg             sync.WaitGroup
	sftp           *Service
	sink           EventSink
	home           string
	uuid           func() string
	runner         TransferRunner
	tasks          map[string]*Task
	queue          []string // FIFO task IDs
	completed      []*Task  // bounded sorted terminal history
	runningGlobal  int
	runningSession map[string]int
	closed         bool
}

const (
	MaxGlobalConcurrentTransfers  = 3
	MaxSessionConcurrentTransfers = 1
	maxCompletedTaskHistory       = 200
)

// NewTransferManager constructs a TransferManager.
func NewTransferManager(deps TransferManagerDeps) *TransferManager {
	sink := deps.Sink
	if sink == nil {
		sink = nopSink{}
	}
	u := deps.UUID
	if u == nil {
		u = uuid.NewString
	}
	return &TransferManager{
		sftp:           deps.SFTP,
		sink:           sink,
		home:           deps.Home,
		uuid:           u,
		runner:         deps.Runner,
		tasks:          make(map[string]*Task),
		queue:          make([]string, 0),
		completed:      make([]*Task, 0, maxCompletedTaskHistory+1),
		runningSession: make(map[string]int),
	}
}

// GetTasks returns a snapshot of all tracked transfer tasks.
func (m *TransferManager) GetTasks() []TransferTaskDTO {
	m.mu.RLock()
	out := make([]TransferTaskDTO, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, t.toDTO())
	}
	m.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

// EnqueueUpload validates local files and enqueues individual upload tasks.
func (m *TransferManager) EnqueueUpload(sessionID, sessionTitle, remoteDir string, localPaths []string) ([]string, error) {
	if len(localPaths) == 0 {
		return nil, nil
	}
	type validFile struct {
		safePath string
		name     string
		size     int64
	}
	var valid []validFile
	for _, p := range localPaths {
		if p == "" {
			continue
		}
		safe, err := localpathguard.ResolveExisting(p, m.home)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(safe)
		if err != nil {
			return nil, errf(apperror.Unknown, "Failed to inspect the local file")
		}
		if info.IsDir() {
			continue
		}
		valid = append(valid, validFile{
			safePath: safe,
			name:     filepath.Base(safe),
			size:     info.Size(),
		})
	}
	if len(valid) == 0 {
		return nil, nil
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errf(apperror.Unknown, "Transfer manager is closed")
	}

	var taskIDs []string
	var dtosToEmit []TransferTaskDTO
	now := time.Now().UnixMilli()

	for _, v := range valid {
		taskID := m.uuid()
		t := &Task{
			id:           taskID,
			sessionID:    sessionID,
			sessionTitle: sessionTitle,
			direction:    DirectionUpload,
			name:         v.name,
			remoteDir:    remoteDir,
			remotePath:   path.Join(remoteDir, v.name),
			localPath:    v.safePath,
			transferred:  0,
			total:        v.size,
			state:        StateQueued,
			createdAt:    now,
		}
		m.tasks[taskID] = t
		taskIDs = append(taskIDs, taskID)
		dtosToEmit = append(dtosToEmit, t.toDTO())
	}
	m.mu.Unlock()

	for _, dto := range dtosToEmit {
		m.sink.Emit(EventTransferTask, dto)
	}

	m.enqueueAndSchedule(taskIDs)
	return taskIDs, nil
}

// EnqueueDownload validates target path and enqueues a single download task.
func (m *TransferManager) EnqueueDownload(sessionID, sessionTitle, remotePath, localPath string) (string, error) {
	safeTarget, err := localpathguard.ResolveTarget(localPath, m.home)
	if err != nil {
		return "", err
	}
	name := path.Base(remotePath)
	if name == "" || name == "/" || name == "." {
		return "", errf(apperror.Unknown, "Download remote path is invalid")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", errf(apperror.Unknown, "Transfer manager is closed")
	}

	now := time.Now().UnixMilli()
	taskID := m.uuid()
	t := &Task{
		id:           taskID,
		sessionID:    sessionID,
		sessionTitle: sessionTitle,
		direction:    DirectionDownload,
		name:         name,
		remotePath:   remotePath,
		localPath:    safeTarget,
		transferred:  0,
		total:        0, // will be discovered on start
		state:        StateQueued,
		createdAt:    now,
	}
	m.tasks[taskID] = t
	dto := t.toDTO()
	m.mu.Unlock()

	m.sink.Emit(EventTransferTask, dto)
	m.enqueueAndSchedule([]string{taskID})
	return taskID, nil
}

// Cancel cancels a queued or in-flight transfer task idempotently.
func (m *TransferManager) Cancel(taskID string) error {
	m.mu.Lock()
	task, ok := m.tasks[taskID]
	if !ok {
		m.mu.Unlock()
		return errf(apperror.Unknown, "Transfer task not found")
	}

	if task.state == StateQueued {
		for i, qid := range m.queue {
			if qid == taskID {
				m.queue = slices.Delete(m.queue, i, i+1)
				break
			}
		}
		task.state = StateCancelled
		task.finishedAt = time.Now().UnixMilli()
		dto := task.toDTO()
		m.recordCompletedLocked(task)
		m.mu.Unlock()

		m.sink.Emit(EventTransferTask, dto)
		m.schedule()
		return nil
	}

	if task.state == StateRunning || task.state == StateFinalizing {
		if task.cancel != nil {
			task.cancel()
		}
	}
	m.mu.Unlock()
	return nil
}

// Retry re-enqueues a failed or cancelled task with a new TaskID and inherited parameters.
func (m *TransferManager) Retry(taskID string) (string, error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return "", errf(apperror.Unknown, "Transfer manager is closed")
	}
	oldTask, ok := m.tasks[taskID]
	if !ok {
		m.mu.Unlock()
		return "", errf(apperror.Unknown, "Transfer task not found")
	}
	if oldTask.state != StateFailed && oldTask.state != StateCancelled {
		m.mu.Unlock()
		return "", errf(apperror.Unknown, "Only failed or cancelled tasks can be retried")
	}
	// Deduplicate active retries for the same source task while holding the
	// lock so concurrent Retry calls share one queued/running/finalizing task.
	for id, task := range m.tasks {
		if task.retryOf == oldTask.id &&
			(task.state == StateQueued || task.state == StateRunning || task.state == StateFinalizing) {
			m.mu.Unlock()
			return id, nil
		}
	}

	now := time.Now().UnixMilli()
	newID := m.uuid()
	newTask := &Task{
		id:           newID,
		sessionID:    oldTask.sessionID,
		sessionTitle: oldTask.sessionTitle,
		direction:    oldTask.direction,
		name:         oldTask.name,
		remoteDir:    oldTask.remoteDir,
		remotePath:   oldTask.remotePath,
		localPath:    oldTask.localPath,
		transferred:  0,
		total:        oldTask.total,
		state:        StateQueued,
		createdAt:    now,
		retryOf:      oldTask.id,
	}
	m.tasks[newID] = newTask
	dto := newTask.toDTO()
	m.mu.Unlock()

	m.sink.Emit(EventTransferTask, dto)
	m.enqueueAndSchedule([]string{newID})
	return newID, nil
}

// Clear removes a single finished task from the history.
func (m *TransferManager) Clear(taskID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	task, ok := m.tasks[taskID]
	if !ok {
		return nil
	}
	if task.state == StateQueued || task.state == StateRunning || task.state == StateFinalizing {
		return errf(apperror.Unknown, "Cannot clear an active transfer task")
	}
	delete(m.tasks, taskID)
	m.removeCompletedLocked(task)
	return nil
}

// ClearCompleted removes all succeeded, failed, or cancelled tasks from history.
func (m *TransferManager) ClearCompleted() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.clearCompletedLocked()
	return nil
}

// DisposeSession cancels queued, running, and finalizing tasks belonging to
// sessionID so a closed session does not keep launching or running transfers.
func (m *TransferManager) DisposeSession(sessionID string) {
	if sessionID == "" {
		return
	}
	m.mu.Lock()
	now := time.Now().UnixMilli()
	var dtosToEmit []TransferTaskDTO

	m.queue = slices.DeleteFunc(m.queue, func(qid string) bool {
		t, ok := m.tasks[qid]
		return ok && t.sessionID == sessionID
	})

	for _, t := range m.tasks {
		if t.sessionID != sessionID {
			continue
		}
		switch t.state {
		case StateQueued:
			t.state = StateCancelled
			t.finishedAt = now
			dtosToEmit = append(dtosToEmit, t.toDTO())
			m.recordCompletedLocked(t)
		case StateRunning, StateFinalizing:
			if t.cancel != nil {
				t.cancel()
			}
		}
	}
	closed := m.closed
	m.mu.Unlock()

	if !closed {
		for _, dto := range dtosToEmit {
			m.sink.Emit(EventTransferTask, dto)
		}
		m.schedule()
	}
}

// Dispose shuts down the transfer manager, cancels in-flight transfers, and flushes queues.
func (m *TransferManager) Dispose() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	now := time.Now().UnixMilli()
	var dtosToEmit []TransferTaskDTO

	m.queue = nil

	for _, t := range m.tasks {
		switch t.state {
		case StateQueued:
			t.state = StateCancelled
			t.finishedAt = now
			dtosToEmit = append(dtosToEmit, t.toDTO())
			m.recordCompletedLocked(t)
		case StateRunning, StateFinalizing:
			if t.cancel != nil {
				t.cancel()
			}
		}
	}
	m.mu.Unlock()

	for _, dto := range dtosToEmit {
		m.sink.Emit(EventTransferTask, dto)
	}

	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

// runTask executes a transfer and handles completion, cancellation, and errors.
func (m *TransferManager) runTask(task *Task, ctx context.Context) {
	var runErr error

	onProgress := func(transferred, total int64, finalizing bool) {
		m.mu.Lock()
		// Ignore callbacks after close, cancellation, removal, or completion so
		// a captured runner callback cannot mutate terminal tasks or emit stale events.
		if m.closed || (ctx != nil && ctx.Err() != nil) || m.tasks[task.id] != task ||
			(task.state != StateRunning && task.state != StateFinalizing) {
			m.mu.Unlock()
			return
		}
		if !task.applyProgressLocked(transferred, total, finalizing) {
			m.mu.Unlock()
			return
		}
		dto := task.toDTO()
		m.mu.Unlock()

		m.sink.Emit(EventTransferTask, dto)
	}

	if m.runner != nil {
		runErr = m.runner(ctx, task, onProgress)
	} else if m.sftp == nil {
		runErr = errf(apperror.Unknown, "SFTP service is not initialized")
	} else if task.direction == DirectionUpload {
		runErr = m.sftp.UploadWithContext(ctx, task.sessionID, task.remoteDir, task.localPath, onProgress)
	} else {
		runErr = m.sftp.DownloadWithContext(ctx, task.sessionID, task.remotePath, task.localPath, onProgress)
	}

	m.mu.Lock()
	dto, cancel, closed := m.completeTaskLocked(task, ctx, runErr)
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	if !closed {
		m.sink.Emit(EventTransferTask, dto)
		m.schedule()
	}
}
