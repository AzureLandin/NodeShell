package sftpservice

import (
	"cmp"
	"slices"
)

// isTerminalTransferState reports whether a task has reached a terminal state.
func isTerminalTransferState(state TransferState) bool {
	return state == StateSucceeded || state == StateFailed || state == StateCancelled
}

// compareCompletedTasks orders terminal tasks deterministically by finishedAt,
// createdAt, then ID. The same ordering is used for history eviction.
func compareCompletedTasks(a, b *Task) int {
	if a.finishedAt != b.finishedAt {
		return cmp.Compare(a.finishedAt, b.finishedAt)
	}
	if a.createdAt != b.createdAt {
		return cmp.Compare(a.createdAt, b.createdAt)
	}
	return cmp.Compare(a.id, b.id)
}

// recordCompletedLocked adds a terminal task to the sorted history index and
// bounds history to maxCompletedTaskHistory entries. The caller must hold m.mu.
func (m *TransferManager) recordCompletedLocked(task *Task) {
	if !isTerminalTransferState(task.state) {
		return
	}
	i, found := slices.BinarySearchFunc(m.completed, task, compareCompletedTasks)
	if found {
		// Keep the index stable if the same task is recorded twice.
		m.completed[i] = task
	} else {
		m.completed = slices.Insert(m.completed, i, task)
	}
	excess := len(m.completed) - maxCompletedTaskHistory
	if excess <= 0 {
		return
	}
	for _, t := range m.completed[:excess] {
		if current, ok := m.tasks[t.id]; ok && current == t {
			delete(m.tasks, t.id)
		}
	}
	m.completed = slices.Delete(m.completed, 0, excess)
}

// removeCompletedLocked removes a single task from the history index. The
// caller must hold m.mu.
func (m *TransferManager) removeCompletedLocked(task *Task) {
	for i, t := range m.completed {
		if t == task || t.id == task.id {
			m.completed = slices.Delete(m.completed, i, i+1)
			return
		}
	}
}

// clearCompletedLocked removes all terminal tasks from the task map using the
// authoritative history index. The caller must hold m.mu.
func (m *TransferManager) clearCompletedLocked() {
	for _, t := range m.completed {
		if current, ok := m.tasks[t.id]; ok && current == t {
			delete(m.tasks, t.id)
		}
	}
	m.completed = nil
}
