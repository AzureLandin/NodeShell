import { formatBytes } from '../../../../shared/format-bytes'
import type { TransferState, TransferTask } from '../../../../shared/types'

/** Kept as a re-export: the transfer center imports its formatter from the hook module. */
export { formatBytes }

export interface TransferMetrics {
  speed: number // bytes/sec
  eta: number | null // seconds remaining or null
}

export type TransferTaskWithMetrics = TransferTask & TransferMetrics

export type TransferActionError = 'load' | 'retry' | 'cancel' | 'clear' | 'clearCompleted'

export interface ProgressSample {
  timestamp: number
  transferred: number
}

export const SPEED_WINDOW_MS = 2500
export const SUCCEEDED_DISMISS_MS = 8000
export const CANCELLED_DISMISS_MS = 12000
export const FAILED_DISMISS_MS = 30000
// Matches the backend's maxCompletedTaskHistory: tombstones only need to cover
// late events/snapshots within the server-side history window.
export const CLEARED_TOMBSTONE_LIMIT = 200

const STATE_RANK: Record<TransferState, number> = {
  queued: 1,
  running: 2,
  finalizing: 3,
  succeeded: 4,
  failed: 4,
  cancelled: 4
}

export function isTerminalState(state: TransferState): boolean {
  return state === 'succeeded' || state === 'failed' || state === 'cancelled'
}

export function isActiveState(state: TransferState): boolean {
  return state === 'queued' || state === 'running' || state === 'finalizing'
}

/**
 * Fold an incoming task update into the known state without regressing it.
 * Shared by live events and the initial snapshot: a slow getTasks() response
 * must never overwrite a newer onTask event with stale progress or state.
 */
export function mergeTask(
  existing: TransferTask | undefined,
  incoming: TransferTask
): TransferTask {
  if (!existing) return incoming
  // A terminal task stays terminal, even if a late non-terminal event arrives.
  if (isTerminalState(existing.state) && !isTerminalState(incoming.state)) return existing
  // Prevent state rank drops (e.g. finalizing/running back to queued).
  if (STATE_RANK[incoming.state] < STATE_RANK[existing.state]) return existing
  let task = incoming
  if (task.state === existing.state && task.transferred < existing.transferred) {
    task = { ...task, transferred: existing.transferred }
  }
  if (isTerminalState(task.state) && !task.finishedAt && existing.finishedAt) {
    task = { ...task, finishedAt: existing.finishedAt }
  }
  return task
}

/** Active tasks first, then newest created first. */
export function compareTransferTasks(a: TransferTask, b: TransferTask): number {
  const aActive = isActiveState(a.state)
  const bActive = isActiveState(b.state)
  if (aActive && !bActive) return -1
  if (!aActive && bActive) return 1
  return b.createdAt - a.createdAt
}

export function orderTransferTasks<T extends TransferTask>(tasks: readonly T[]): T[] {
  return [...tasks].sort(compareTransferTasks)
}

export function formatSpeed(bps: number): string {
  if (bps <= 0 || !Number.isFinite(bps)) return '0 B/s'
  return `${formatBytes(bps)}/s`
}

export function formatEta(seconds: number | null, isFinalizing = false): string {
  if (isFinalizing) return 'finalizing'
  if (seconds === null || !Number.isFinite(seconds) || seconds < 0) return 'calculating'
  if (seconds <= 1) return 'almostDone'
  if (seconds < 60) return `${Math.ceil(seconds)}s`
  const mins = Math.floor(seconds / 60)
  const secs = Math.ceil(seconds % 60)
  return `${mins}m ${secs}s`
}

export function appendProgressSample(
  samples: readonly ProgressSample[] | undefined,
  transferred: number,
  now: number,
  windowMs = SPEED_WINDOW_MS
): ProgressSample[] {
  return [...(samples ?? []), { timestamp: now, transferred }].filter(
    (sample) => now - sample.timestamp <= windowMs
  )
}

export function computeTransferMetrics(
  task: TransferTask,
  samples: readonly ProgressSample[] = []
): TransferMetrics {
  let speed = 0
  let eta: number | null = null

  if (task.state === 'running' || task.state === 'finalizing') {
    if (samples.length >= 2) {
      const first = samples[0]
      const last = samples[samples.length - 1]
      const dt = (last.timestamp - first.timestamp) / 1000
      const db = last.transferred - first.transferred
      if (dt > 0.2 && db >= 0) {
        speed = db / dt
      }
    }
    if (task.total > 0 && speed > 0) {
      const remaining = Math.max(0, task.total - task.transferred)
      eta = remaining / speed
    }
  }

  return { speed, eta }
}

export function withTransferMetrics(
  task: TransferTask,
  samples: readonly ProgressSample[] = []
): TransferTaskWithMetrics {
  return { ...task, ...computeTransferMetrics(task, samples) }
}

export function buildTransferTasks(
  tasks: Iterable<TransferTask>,
  samplesByTask: ReadonlyMap<string, readonly ProgressSample[]>
): TransferTaskWithMetrics[] {
  return orderTransferTasks(
    Array.from(tasks, (task) => withTransferMetrics(task, samplesByTask.get(task.taskId)))
  )
}

export function countActiveTasks(tasks: Iterable<TransferTask>): number {
  let count = 0
  for (const task of tasks) {
    if (isActiveState(task.state)) count++
  }
  return count
}

export function collectDismissableTaskIds(tasks: Iterable<TransferTask>, now: number): string[] {
  const toRemove: string[] = []
  for (const task of tasks) {
    if (!task.finishedAt) continue
    const elapsed = now - task.finishedAt
    if (
      (task.state === 'succeeded' && elapsed >= SUCCEEDED_DISMISS_MS) ||
      (task.state === 'cancelled' && elapsed >= CANCELLED_DISMISS_MS) ||
      (task.state === 'failed' && elapsed >= FAILED_DISMISS_MS)
    ) {
      toRemove.push(task.taskId)
    }
  }
  return toRemove
}

export interface ClearedTaskState {
  /** FIFO-bounded tombstones for late events and late snapshots. */
  tombstones: Set<string>
  /**
   * IDs cleared while a snapshot is in flight. Retains every cleared ID
   * without eviction until the snapshot settles.
   */
  pending: Set<string> | null
}

export function createClearedTaskState(): ClearedTaskState {
  return { tombstones: new Set(), pending: null }
}

function rememberTombstone(tombstones: Set<string>, taskId: string): void {
  tombstones.delete(taskId)
  tombstones.add(taskId)
  while (tombstones.size > CLEARED_TOMBSTONE_LIMIT) {
    const oldest = tombstones.values().next().value
    if (oldest === undefined) break
    tombstones.delete(oldest)
  }
}

export function rememberClearedTask(state: ClearedTaskState, taskId: string): void {
  rememberTombstone(state.tombstones, taskId)
  state.pending?.add(taskId)
}

export function forgetClearedTask(state: ClearedTaskState, taskId: string): void {
  state.tombstones.delete(taskId)
  state.pending?.delete(taskId)
}

export function isClearedTask(state: ClearedTaskState, taskId: string): boolean {
  return state.tombstones.has(taskId) || state.pending?.has(taskId) === true
}

export function beginClearedSnapshot(state: ClearedTaskState): Set<string> {
  const pending = new Set(state.tombstones)
  state.pending = pending
  return pending
}

export function finishClearedSnapshot(state: ClearedTaskState): void {
  state.pending = null
}
