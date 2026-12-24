import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { TransferTask } from '../../../../shared/types'
import {
  appendProgressSample,
  beginClearedSnapshot,
  buildTransferTasks,
  collectDismissableTaskIds,
  countActiveTasks,
  createClearedTaskState,
  finishClearedSnapshot,
  forgetClearedTask,
  isClearedTask,
  isTerminalState,
  mergeTask,
  rememberClearedTask,
  type ClearedTaskState,
  type ProgressSample,
  type TransferActionError,
  type TransferTaskWithMetrics
} from './transfer-model'

/** Stable re-exports: existing imports keep coming from the hook module. */
export {
  CLEARED_TOMBSTONE_LIMIT,
  formatBytes,
  formatEta,
  formatSpeed,
  type TransferActionError,
  type TransferMetrics,
  type TransferTaskWithMetrics
} from './transfer-model'

export function useTransferTasks(
  isPaused = false,
  onError?: (action: TransferActionError, error: unknown) => void
): {
  tasks: TransferTaskWithMetrics[]
  activeCount: number
  cancellingIds: Set<string>
  retryingIds: Set<string>
  cancel: (taskId: string) => Promise<void>
  retry: (taskId: string) => Promise<string | undefined>
  clear: (taskId: string) => Promise<void>
  clearCompleted: () => Promise<void>
} {
  const [tasksMap, setTasksMap] = useState<Map<string, TransferTask>>(() => new Map())
  const [cancellingIds, setCancellingIds] = useState<Set<string>>(() => new Set())
  const [retryingIds, setRetryingIds] = useState<Set<string>>(() => new Set())

  // Samples for calculating speed and ETA
  const samplesRef = useRef<Map<string, ProgressSample[]>>(new Map())
  const tasksRef = useRef(tasksMap)
  const retryingRef = useRef<Set<string>>(new Set())
  const cancellingRef = useRef<Map<string, symbol>>(new Map())
  // Task IDs removed locally (manual clear or auto-dismiss) must not be
  // resurrected by a slower initial snapshot or late task event. Late-event
  // tombstones are bounded FIFO; while a snapshot is in flight the pending set
  // retains every cleared ID without eviction until the snapshot settles.
  const clearedRef = useRef<ClearedTaskState>(createClearedTaskState())
  const snapshotRequestRef = useRef(0)
  const snapshotFailedRef = useRef(false)
  const onErrorRef = useRef(onError)
  onErrorRef.current = onError
  const lifetime = useRef(0)

  useEffect(() => {
    lifetime.current += 1
    const samples = samplesRef.current
    const retrying = retryingRef.current
    const cancelling = cancellingRef.current
    return () => {
      lifetime.current += 1
      samples.clear()
      retrying.clear()
      cancelling.clear()
    }
  }, [])

  const updateTasks = useCallback(
    (transform: (prev: Map<string, TransferTask>) => Map<string, TransferTask>) => {
      const prev = tasksRef.current
      const next = transform(prev)
      if (next === prev) return
      tasksRef.current = next
      setTasksMap(next)
    },
    []
  )

  const rememberClearedId = useCallback((taskId: string) => {
    rememberClearedTask(clearedRef.current, taskId)
  }, [])

  const forgetClearedId = useCallback((taskId: string) => {
    forgetClearedTask(clearedRef.current, taskId)
  }, [])

  const isClearedId = useCallback((taskId: string) => isClearedTask(clearedRef.current, taskId), [])

  const clearCancellingState = useCallback((taskId: string) => {
    setCancellingIds((prev) => {
      if (!prev.has(taskId)) return prev
      const next = new Set(prev)
      next.delete(taskId)
      return next
    })
  }, [])

  const releaseCancellingId = useCallback(
    (taskId: string) => {
      cancellingRef.current.delete(taskId)
      clearCancellingState(taskId)
    },
    [clearCancellingState]
  )

  const loadSnapshot = useCallback(() => {
    const generation = lifetime.current
    const requestId = ++snapshotRequestRef.current
    snapshotFailedRef.current = false
    beginClearedSnapshot(clearedRef.current)
    void window.api.transfer
      .getTasks()
      .then((list) => {
        if (generation !== lifetime.current || requestId !== snapshotRequestRef.current) return
        const terminalIds: string[] = []
        updateTasks((prev) => {
          let next: Map<string, TransferTask> | null = null
          for (const task of list) {
            if (isClearedId(task.taskId)) continue
            const existing = prev.get(task.taskId)
            const merged = mergeTask(existing, task)
            if (merged === existing) continue
            if (!next) next = new Map(prev)
            next.set(merged.taskId, merged)
            if (isTerminalState(merged.state)) terminalIds.push(merged.taskId)
          }
          return next ?? prev
        })
        for (const taskId of terminalIds) {
          samplesRef.current.delete(taskId)
          releaseCancellingId(taskId)
        }
        finishClearedSnapshot(clearedRef.current)
      })
      .catch((error: unknown) => {
        if (generation !== lifetime.current || requestId !== snapshotRequestRef.current) return
        finishClearedSnapshot(clearedRef.current)
        snapshotFailedRef.current = true
        onErrorRef.current?.('load', error)
      })
  }, [isClearedId, releaseCancellingId, updateTasks])

  // Load initial tasks snapshot.
  useEffect(() => {
    loadSnapshot()
    const cleared = clearedRef.current
    return () => {
      snapshotRequestRef.current += 1
      finishClearedSnapshot(cleared)
    }
  }, [loadSnapshot])

  // A failed snapshot retries once on the next center open, never on a timer.
  const wasPausedRef = useRef(isPaused)
  useEffect(() => {
    const wasPaused = wasPausedRef.current
    wasPausedRef.current = isPaused
    if (isPaused && !wasPaused && snapshotFailedRef.current) loadSnapshot()
  }, [isPaused, loadSnapshot])

  // Subscribe to transfer events
  useEffect(() => {
    const unsub = window.api.transfer.onTask((incomingTask) => {
      if (isClearedId(incomingTask.taskId)) return
      const existing = tasksRef.current.get(incomingTask.taskId)
      const task = mergeTask(existing, incomingTask)
      if (task === existing) return
      updateTasks((prev) => {
        const next = new Map(prev)
        next.set(task.taskId, task)
        return next
      })

      // Only accepted updates touch samples. A stale non-terminal event must
      // not regrow a terminal task's buffer or keep pending cancel state alive.
      if (task.state === 'running' || task.state === 'finalizing') {
        const now = Date.now()
        samplesRef.current.set(
          task.taskId,
          appendProgressSample(samplesRef.current.get(task.taskId), task.transferred, now)
        )
      } else {
        samplesRef.current.delete(task.taskId)
        if (isTerminalState(task.state)) releaseCancellingId(task.taskId)
      }
    })
    return unsub
  }, [isClearedId, releaseCancellingId, updateTasks])

  // Auto-dismiss finished tasks unless paused. The timer intentionally does
  // not depend on tasksMap: a busy transfer emitting frequent events must not
  // starve dismissal of unrelated, already finished tasks.
  useEffect(() => {
    if (isPaused) return

    const interval = window.setInterval(() => {
      const toRemove = collectDismissableTaskIds(tasksRef.current.values(), Date.now())
      if (toRemove.length === 0) return
      for (const id of toRemove) {
        rememberClearedId(id)
        samplesRef.current.delete(id)
        releaseCancellingId(id)
      }
      updateTasks((prev) => {
        const next = new Map(prev)
        for (const id of toRemove) {
          next.delete(id)
        }
        return next
      })
      // IPC is a side effect: keep it out of the state updater so StrictMode's
      // double invocation cannot clear the same task twice.
      for (const id of toRemove) {
        void window.api.transfer.clear(id).catch(() => undefined)
      }
    }, 1000)

    return () => window.clearInterval(interval)
  }, [isPaused, releaseCancellingId, rememberClearedId, updateTasks])

  const cancel = useCallback(
    async (taskId: string) => {
      // Guard synchronously before the first await so rapid clicks share one IPC.
      if (cancellingRef.current.has(taskId)) return
      const guard = Symbol(taskId)
      cancellingRef.current.set(taskId, guard)
      const generation = lifetime.current
      setCancellingIds((prev) => {
        if (prev.has(taskId)) return prev
        return new Set(prev).add(taskId)
      })
      try {
        await window.api.transfer.cancel(taskId)
      } catch (error) {
        const owned = cancellingRef.current.get(taskId) === guard
        if (owned) cancellingRef.current.delete(taskId)
        if (generation !== lifetime.current) return
        if (owned) clearCancellingState(taskId)
        onErrorRef.current?.('cancel', error)
      }
    },
    [clearCancellingState]
  )

  const retry = useCallback(async (taskId: string): Promise<string | undefined> => {
    // Guard synchronously before the first await so rapid clicks share one IPC.
    if (retryingRef.current.has(taskId)) return undefined
    retryingRef.current.add(taskId)
    setRetryingIds((prev) => {
      if (prev.has(taskId)) return prev
      return new Set(prev).add(taskId)
    })
    const generation = lifetime.current
    try {
      return await window.api.transfer.retry(taskId)
    } catch (error) {
      if (generation === lifetime.current) onErrorRef.current?.('retry', error)
      return undefined
    } finally {
      retryingRef.current.delete(taskId)
      if (generation === lifetime.current) {
        setRetryingIds((prev) => {
          if (!prev.has(taskId)) return prev
          const next = new Set(prev)
          next.delete(taskId)
          return next
        })
      }
    }
  }, [])

  const clear = useCallback(
    async (taskId: string) => {
      const generation = lifetime.current
      const removed = tasksRef.current.get(taskId)
      rememberClearedId(taskId)
      samplesRef.current.delete(taskId)
      releaseCancellingId(taskId)
      updateTasks((prev) => {
        if (!prev.has(taskId)) return prev
        const next = new Map(prev)
        next.delete(taskId)
        return next
      })
      try {
        await window.api.transfer.clear(taskId)
      } catch (error) {
        if (generation !== lifetime.current) return
        forgetClearedId(taskId)
        if (removed) {
          updateTasks((prev) => {
            if (prev.has(taskId)) return prev
            const next = new Map(prev)
            next.set(taskId, removed)
            return next
          })
        }
        onErrorRef.current?.('clear', error)
      }
    },
    [forgetClearedId, releaseCancellingId, rememberClearedId, updateTasks]
  )

  const clearCompleted = useCallback(async () => {
    const generation = lifetime.current
    const removed = new Map<string, TransferTask>()
    for (const [id, task] of tasksRef.current) {
      if (isTerminalState(task.state)) {
        removed.set(id, task)
        rememberClearedId(id)
        samplesRef.current.delete(id)
        releaseCancellingId(id)
      }
    }
    updateTasks((prev) => {
      let changed = false
      const next = new Map(prev)
      for (const [id, task] of prev) {
        if (removed.has(id) && isTerminalState(task.state)) {
          next.delete(id)
          changed = true
        }
      }
      return changed ? next : prev
    })
    try {
      await window.api.transfer.clearCompleted()
    } catch (error) {
      if (generation !== lifetime.current) return
      for (const id of removed.keys()) forgetClearedId(id)
      if (removed.size > 0) {
        updateTasks((prev) => {
          let changed = false
          const next = new Map(prev)
          for (const [id, task] of removed) {
            if (!next.has(id)) {
              next.set(id, task)
              changed = true
            }
          }
          return changed ? next : prev
        })
      }
      onErrorRef.current?.('clearCompleted', error)
    }
  }, [forgetClearedId, releaseCancellingId, rememberClearedId, updateTasks])

  const tasksWithMetrics = useMemo(
    () => buildTransferTasks(tasksMap.values(), samplesRef.current),
    [tasksMap]
  )

  const activeCount = useMemo(() => countActiveTasks(tasksMap.values()), [tasksMap])

  return {
    tasks: tasksWithMetrics,
    activeCount,
    cancellingIds,
    retryingIds,
    cancel,
    retry,
    clear,
    clearCompleted
  }
}
