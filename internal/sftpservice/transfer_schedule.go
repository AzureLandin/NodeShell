package sftpservice

import (
	"context"
	"errors"
	"slices"
	"time"
)

type scheduledLaunch struct {
	task *Task
	ctx  context.Context
	dto  TransferTaskDTO
}

func (m *TransferManager) enqueueAndSchedule(taskIDs []string) {
	m.mu.Lock()
	if !m.closed {
		for _, id := range taskIDs {
			if t, ok := m.tasks[id]; ok && t.state == StateQueued {
				m.queue = append(m.queue, id)
			}
		}
	}
	launches := m.scheduleLocked()
	m.mu.Unlock()

	m.startLaunches(launches)
}

func (m *TransferManager) schedule() {
	m.mu.Lock()
	launches := m.scheduleLocked()
	m.mu.Unlock()

	m.startLaunches(launches)
}

func (m *TransferManager) startLaunches(launches []scheduledLaunch) {
	for _, l := range launches {
		m.sink.Emit(EventTransferTask, l.dto)
		go func(t *Task, c context.Context) {
			defer m.wg.Done()
			m.runTask(t, c)
		}(l.task, l.ctx)
	}
}

// scheduleLocked picks runnable tasks from the queue respecting concurrency caps.
// m.wg.Add(1) is called here under m.mu so it never races with Dispose()'s m.wg.Wait().
func (m *TransferManager) scheduleLocked() []scheduledLaunch {
	if m.closed {
		return nil
	}
	var launches []scheduledLaunch
	for m.runningGlobal < MaxGlobalConcurrentTransfers && len(m.queue) > 0 {
		pickedIndex := -1
		for i, taskID := range m.queue {
			task, ok := m.tasks[taskID]
			if !ok {
				continue
			}
			if m.runningSession[task.sessionID] < MaxSessionConcurrentTransfers {
				pickedIndex = i
				break
			}
		}
		if pickedIndex == -1 {
			break
		}

		taskID := m.queue[pickedIndex]
		m.queue = slices.Delete(m.queue, pickedIndex, pickedIndex+1)
		task := m.tasks[taskID]

		task.state = StateRunning
		task.startedAt = time.Now().UnixMilli()
		m.runningGlobal++
		m.runningSession[task.sessionID]++

		ctx, cancel := context.WithCancel(context.Background())
		task.cancel = cancel
		m.wg.Add(1)

		launches = append(launches, scheduledLaunch{
			task: task,
			ctx:  ctx,
			dto:  task.toDTO(),
		})
	}
	return launches
}

// applyProgressLocked updates task progress from a runner callback. It reports
// whether the callback was applied. The caller must hold m.mu.
func (t *Task) applyProgressLocked(transferred, total int64, finalizing bool) bool {
	if t.state == StateFinalizing && !finalizing {
		return false
	}
	if transferred < t.transferred {
		return false
	}
	if !t.totalAuthoritative {
		// The first progress total is the actual source size, replacing
		// any enqueue hint even when it is smaller or zero.
		t.total = total
		t.totalAuthoritative = true
	} else {
		if total > 0 && t.total > 0 && total < t.total {
			return false
		}
		if total > 0 {
			t.total = total
		}
	}
	t.transferred = transferred
	if finalizing && t.state == StateRunning {
		t.state = StateFinalizing
	}
	return true
}

func (m *TransferManager) completeTaskLocked(task *Task, ctx context.Context, runErr error) (TransferTaskDTO, context.CancelFunc, bool) {
	cancel := task.cancel
	task.cancel = nil
	task.finishedAt = time.Now().UnixMilli()

	switch {
	case runErr == nil:
		task.state = StateSucceeded
		if task.total > 0 {
			task.transferred = task.total
		}
	case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded):
		task.state = StateCancelled
	case ctx.Err() != nil && task.state != StateFinalizing:
		task.state = StateCancelled
	default:
		task.state = StateFailed
		task.err = runErr.Error()
	}

	m.runningGlobal--
	m.runningSession[task.sessionID]--
	if m.runningSession[task.sessionID] <= 0 {
		delete(m.runningSession, task.sessionID)
	}

	dto := task.toDTO()
	closed := m.closed
	m.recordCompletedLocked(task)
	return dto, cancel, closed
}
