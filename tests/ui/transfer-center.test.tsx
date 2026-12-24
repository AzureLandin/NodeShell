// @vitest-environment jsdom
import { StrictMode, type ReactNode } from 'react'
import { describe, expect, it, vi } from 'vitest'
import { act, fireEvent, renderHook, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { TransferCenter } from '../../src/renderer/src/features/transfers/TransferCenter'
import {
  CLEARED_TOMBSTONE_LIMIT,
  formatBytes,
  formatEta,
  formatSpeed,
  useTransferTasks
} from '../../src/renderer/src/features/transfers/useTransferTasks'
import { deferred } from '../support/deferred'
import { emitTransferEvent, installFakeApi, renderWithI18n } from '../support/helpers'
import { NotificationProvider } from '../../src/renderer/src/ui/notifications'
import type { TransferTask } from '../../src/shared/types'

function transferTask(overrides: Partial<TransferTask> = {}): TransferTask {
  return {
    taskId: 't-1',
    sessionId: 's-1',
    sessionTitle: 'Host 1',
    direction: 'upload',
    name: 'a.txt',
    remotePath: '/remote/a.txt',
    transferred: 0,
    total: 100,
    state: 'failed',
    createdAt: 1000,
    ...overrides
  }
}

function renderTransferCenter(): ReturnType<typeof renderWithI18n> {
  return renderWithI18n(
    <NotificationProvider>
      <TransferCenter />
    </NotificationProvider>
  )
}

describe('Transfer formatters', () => {
  it('formatBytes handles zero, small, and large bytes', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(-5)).toBe('0 B')
    expect(formatBytes(512)).toBe('512 B')
    expect(formatBytes(1024)).toBe('1.0 KB')
    expect(formatBytes(1536)).toBe('1.5 KB')
    expect(formatBytes(10 * 1024 * 1024)).toBe('10 MB')
    expect(formatBytes(1.5 * 1024 * 1024 * 1024)).toBe('1.5 GB')
  })

  it('formatSpeed appends /s', () => {
    expect(formatSpeed(0)).toBe('0 B/s')
    expect(formatSpeed(1024 * 1024)).toBe('1.0 MB/s')
  })

  it('formatEta handles finalizing, calculating, almost done, seconds and minutes', () => {
    expect(formatEta(0, true)).toBe('finalizing')
    expect(formatEta(null)).toBe('calculating')
    expect(formatEta(1)).toBe('almostDone')
    expect(formatEta(15)).toBe('15s')
    expect(formatEta(75)).toBe('1m 15s')
  })
})

describe('useTransferTasks hook', () => {
  it('loads snapshot and updates active count on transfer events', async () => {
    const fake = installFakeApi()
    const task1: TransferTask = {
      taskId: 't-1',
      sessionId: 's-1',
      sessionTitle: 'Host 1',
      direction: 'upload',
      name: 'file1.zip',
      remotePath: '/remote/file1.zip',
      transferred: 0,
      total: 1000,
      state: 'queued',
      createdAt: 1000
    }
    fake.mocks.transfer.getTasks.mockResolvedValue([task1])

    const { result } = renderHook(() => useTransferTasks(false))

    await waitFor(() => expect(result.current.tasks.length).toBe(1))
    expect(result.current.activeCount).toBe(1)
    expect(result.current.tasks[0].taskId).toBe('t-1')

    // Emit running event
    act(() => {
      emitTransferEvent(fake, {
        ...task1,
        state: 'running',
        transferred: 500
      })
    })

    expect(result.current.tasks[0].state).toBe('running')
    expect(result.current.tasks[0].transferred).toBe(500)
    expect(result.current.activeCount).toBe(1)

    // Emit succeeded event
    act(() => {
      emitTransferEvent(fake, {
        ...task1,
        state: 'succeeded',
        transferred: 1000,
        finishedAt: Date.now()
      })
    })

    expect(result.current.tasks[0].state).toBe('succeeded')
    expect(result.current.activeCount).toBe(0)
  })

  it('prevents state reversion from terminal state to queued/running', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([])

    const { result } = renderHook(() => useTransferTasks(false))

    const task: TransferTask = {
      taskId: 't-1',
      sessionId: 's-1',
      sessionTitle: 'Host 1',
      direction: 'upload',
      name: 'file1.zip',
      remotePath: '/remote/file1.zip',
      transferred: 1000,
      total: 1000,
      state: 'succeeded',
      createdAt: 1000,
      finishedAt: 2000
    }

    act(() => {
      emitTransferEvent(fake, task)
    })

    expect(result.current.tasks[0].state).toBe('succeeded')

    // Late queued event arrives
    act(() => {
      emitTransferEvent(fake, {
        ...task,
        state: 'queued',
        transferred: 0,
        finishedAt: undefined
      })
    })

    // Must still be succeeded with transferred 1000 and finishedAt 2000
    expect(result.current.tasks[0].state).toBe('succeeded')
    expect(result.current.tasks[0].transferred).toBe(1000)
    expect(result.current.tasks[0].finishedAt).toBe(2000)
  })

  it('forwards cancel, retry, clear and clearCompleted', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-1',
        sessionId: 's-1',
        sessionTitle: 'Host 1',
        direction: 'upload',
        name: 'file1.zip',
        remotePath: '/remote/file1.zip',
        transferred: 0,
        total: 1000,
        state: 'running',
        createdAt: 1000
      }
    ])

    const { result } = renderHook(() => useTransferTasks(false))
    await waitFor(() => expect(result.current.tasks.length).toBe(1))

    // Cancel
    await act(async () => {
      await result.current.cancel('t-1')
    })
    expect(fake.mocks.transfer.cancel).toHaveBeenCalledWith('t-1')

    // Retry
    await act(async () => {
      await result.current.retry('t-1')
    })
    expect(fake.mocks.transfer.retry).toHaveBeenCalledWith('t-1')

    // Clear
    await act(async () => {
      await result.current.clear('t-1')
    })
    expect(fake.mocks.transfer.clear).toHaveBeenCalledWith('t-1')
    expect(result.current.tasks.length).toBe(0)

    // Clear completed
    await act(async () => {
      await result.current.clearCompleted()
    })
    expect(fake.mocks.transfer.clearCompleted).toHaveBeenCalled()
  })

  it('pauses auto-dismissal when isPaused is true', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    const now = Date.now()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-done',
        sessionId: 's-1',
        sessionTitle: 'Host 1',
        direction: 'upload',
        name: 'done.txt',
        remotePath: '/remote/done.txt',
        transferred: 100,
        total: 100,
        state: 'succeeded',
        createdAt: now - 20000,
        finishedAt: now - 15000 // elapsed > 8000ms
      }
    ])

    // Paused hook
    const { result } = renderHook(() => useTransferTasks(true))
    await act(async () => {
      await Promise.resolve()
    })

    act(() => {
      vi.advanceTimersByTime(5000)
    })

    // Should still exist because isPaused is true
    expect(result.current.tasks.length).toBe(1)

    vi.useRealTimers()
  })

  it('keeps live onTask events that arrive before getTasks resolves', async () => {
    const fake = installFakeApi()
    const snapshot = deferred<TransferTask[]>()
    fake.mocks.transfer.getTasks.mockReturnValue(snapshot.promise)

    const base: TransferTask = {
      taskId: 't-live',
      sessionId: 's-1',
      sessionTitle: 'Host 1',
      direction: 'upload',
      name: 'a.txt',
      remotePath: '/remote/a.txt',
      transferred: 0,
      total: 1000,
      state: 'queued',
      createdAt: 1000
    }
    const done: TransferTask = { ...base, taskId: 't-done-early', name: 'b.txt' }

    const { result } = renderHook(() => useTransferTasks(false))

    // These events win over the stale snapshot that has not resolved yet.
    act(() => {
      emitTransferEvent(fake, { ...base, state: 'running', transferred: 600 })
      emitTransferEvent(fake, {
        ...done,
        state: 'succeeded',
        transferred: 1000,
        finishedAt: 5000
      })
    })

    await act(async () => {
      snapshot.resolve([
        { ...base, state: 'running', transferred: 0 },
        { ...done, state: 'running', transferred: 200 }
      ])
    })

    expect(result.current.tasks).toHaveLength(2)
    const live = result.current.tasks.find((t) => t.taskId === 't-live')!
    const earlyDone = result.current.tasks.find((t) => t.taskId === 't-done-early')!
    expect(live.state).toBe('running')
    expect(live.transferred).toBe(600)
    expect(earlyDone.state).toBe('succeeded')
    expect(earlyDone.transferred).toBe(1000)
    expect(earlyDone.finishedAt).toBe(5000)
  })

  it('auto-dismisses a finished task while another emits progress every 300ms', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const now = Date.now()
      const finished: TransferTask = {
        taskId: 't-finished',
        sessionId: 's-1',
        sessionTitle: 'Host 1',
        direction: 'upload',
        name: 'done.txt',
        remotePath: '/remote/done.txt',
        transferred: 100,
        total: 100,
        state: 'succeeded',
        createdAt: now - 20000,
        finishedAt: now - 9000
      }
      const active: TransferTask = {
        taskId: 't-active',
        sessionId: 's-1',
        sessionTitle: 'Host 1',
        direction: 'upload',
        name: 'big.iso',
        remotePath: '/remote/big.iso',
        transferred: 0,
        total: 10000,
        state: 'running',
        createdAt: now
      }
      fake.mocks.transfer.getTasks.mockResolvedValue([finished, active])

      const { result } = renderHook(() => useTransferTasks(false))
      await act(async () => {
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(2)

      let transferred = 0
      const progress = window.setInterval(() => {
        transferred += 10
        emitTransferEvent(fake, { ...active, state: 'running', transferred })
      }, 300)
      try {
        await act(async () => {
          vi.advanceTimersByTime(1000)
        })
        // The interval must not be recreated by the progress events.
        expect(fake.mocks.transfer.clear).toHaveBeenCalledTimes(1)
        expect(fake.mocks.transfer.clear).toHaveBeenCalledWith('t-finished')
        expect(result.current.tasks.map((t) => t.taskId)).toEqual(['t-active'])
      } finally {
        window.clearInterval(progress)
      }
    } finally {
      vi.useRealTimers()
    }
  })

  it('guards retry synchronously per task and shows pending ids until it resolves', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([transferTask({ taskId: 't-fail' })])
    const pending = deferred<string>()
    fake.mocks.transfer.retry.mockReturnValue(pending.promise)
    const onError = vi.fn()

    const { result } = renderHook(() => useTransferTasks(false, onError))
    await waitFor(() => expect(result.current.tasks).toHaveLength(1))

    let first!: Promise<string | undefined>
    let second!: Promise<string | undefined>
    act(() => {
      first = result.current.retry('t-fail')
      second = result.current.retry('t-fail')
    })
    expect(fake.mocks.transfer.retry).toHaveBeenCalledTimes(1)
    expect(result.current.retryingIds.has('t-fail')).toBe(true)

    await act(async () => {
      pending.resolve('t-retried')
      await expect(first).resolves.toBe('t-retried')
      await expect(second).resolves.toBeUndefined()
    })
    expect(result.current.retryingIds.size).toBe(0)
    expect(onError).not.toHaveBeenCalled()
  })

  it('reports retry failure, clears the guard and allows another attempt', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([transferTask({ taskId: 't-fail' })])
    fake.mocks.transfer.retry
      .mockRejectedValueOnce(new Error('retry failed'))
      .mockResolvedValueOnce('t-retried')
    const onError = vi.fn()

    const { result } = renderHook(() => useTransferTasks(false, onError))
    await waitFor(() => expect(result.current.tasks).toHaveLength(1))

    await act(async () => {
      await expect(result.current.retry('t-fail')).resolves.toBeUndefined()
    })
    expect(onError).toHaveBeenCalledWith('retry', expect.any(Error))
    expect(result.current.retryingIds.size).toBe(0)

    await act(async () => {
      await expect(result.current.retry('t-fail')).resolves.toBe('t-retried')
    })
    expect(fake.mocks.transfer.retry).toHaveBeenCalledTimes(2)
  })

  it('restores tasks and reports errors when manual clear fails', async () => {
    const fake = installFakeApi()
    const completed = transferTask({
      taskId: 't-clear',
      state: 'succeeded',
      finishedAt: 2000
    })
    const failed = transferTask({ taskId: 't-keep', finishedAt: 2000 })
    fake.mocks.transfer.getTasks.mockResolvedValue([completed, failed])
    fake.mocks.transfer.clear.mockRejectedValueOnce(new Error('clear failed'))
    const onError = vi.fn()

    const { result } = renderHook(() => useTransferTasks(false, onError))
    await waitFor(() => expect(result.current.tasks).toHaveLength(2))

    await act(async () => {
      await result.current.clear('t-clear')
    })
    expect(result.current.tasks.map((task) => task.taskId).sort()).toEqual(['t-clear', 't-keep'])
    expect(onError).toHaveBeenLastCalledWith('clear', expect.any(Error))
  })

  it('restores completed tasks and reports an error when clearCompleted fails', async () => {
    const fake = installFakeApi()
    const succeeded = transferTask({ taskId: 't-ok', state: 'succeeded', finishedAt: 2000 })
    const failed = transferTask({ taskId: 't-fail', finishedAt: 2000 })
    fake.mocks.transfer.getTasks.mockResolvedValue([succeeded, failed])
    fake.mocks.transfer.clearCompleted.mockRejectedValueOnce(new Error('clear all failed'))
    const onError = vi.fn()

    const { result } = renderHook(() => useTransferTasks(false, onError))
    await waitFor(() => expect(result.current.tasks).toHaveLength(2))

    await act(async () => {
      await result.current.clearCompleted()
    })
    expect(result.current.tasks.map((task) => task.taskId).sort()).toEqual(['t-fail', 't-ok'])
    expect(onError).toHaveBeenLastCalledWith('clearCompleted', expect.any(Error))
  })

  it('does not let a late snapshot resurrect a manually cleared task', async () => {
    const fake = installFakeApi()
    const snapshot = deferred<TransferTask[]>()
    fake.mocks.transfer.getTasks.mockReturnValue(snapshot.promise)
    const task = transferTask({ taskId: 't-live', finishedAt: 2000 })

    const { result } = renderHook(() => useTransferTasks(false))
    act(() => {
      emitTransferEvent(fake, task)
    })
    expect(result.current.tasks).toHaveLength(1)

    await act(async () => {
      await result.current.clear('t-live')
    })
    expect(result.current.tasks).toHaveLength(0)

    await act(async () => {
      snapshot.resolve([task])
      await snapshot.promise
    })
    expect(result.current.tasks).toHaveLength(0)
  })

  it('reports getTasks failure and retries only on the next open', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const recovered = transferTask({
        taskId: 't-loaded',
        name: 'loaded.txt'
      })
      fake.mocks.transfer.getTasks
        .mockRejectedValueOnce(new Error('snapshot failed'))
        .mockResolvedValueOnce([recovered])
      const onError = vi.fn()

      const { result, rerender } = renderHook(({ paused }) => useTransferTasks(paused, onError), {
        initialProps: { paused: false }
      })
      await act(async () => {
        await Promise.resolve()
        await Promise.resolve()
      })
      expect(onError).toHaveBeenCalledWith('load', expect.any(Error))
      expect(fake.mocks.transfer.getTasks).toHaveBeenCalledTimes(1)
      expect(result.current.tasks).toHaveLength(0)

      act(() => {
        emitTransferEvent(fake, transferTask({ taskId: 't-live', name: 'live.txt' }))
      })
      expect(result.current.tasks.map((task) => task.taskId)).toEqual(['t-live'])

      await act(async () => {
        vi.advanceTimersByTime(60000)
      })
      expect(fake.mocks.transfer.getTasks).toHaveBeenCalledTimes(1)

      rerender({ paused: true })
      await act(async () => {
        await Promise.resolve()
        await Promise.resolve()
      })
      expect(fake.mocks.transfer.getTasks).toHaveBeenCalledTimes(2)
      expect(result.current.tasks.map((task) => task.taskId).sort()).toEqual(['t-live', 't-loaded'])

      await act(async () => {
        vi.advanceTimersByTime(60000)
      })
      expect(fake.mocks.transfer.getTasks).toHaveBeenCalledTimes(2)
    } finally {
      vi.useRealTimers()
    }
  })

  it('bounds late-event tombstones to a FIFO window', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const now = Date.now()
      const total = CLEARED_TOMBSTONE_LIMIT + 2
      const tasks = Array.from({ length: total }, (_, index) =>
        transferTask({
          taskId: `t-${index}`,
          name: `${index}.txt`,
          state: 'succeeded',
          createdAt: now - 20000,
          finishedAt: now - 9000
        })
      )
      fake.mocks.transfer.getTasks.mockResolvedValue(tasks)

      const { result } = renderHook(() => useTransferTasks(false))
      await act(async () => {
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(total)

      await act(async () => {
        vi.advanceTimersByTime(1000)
      })
      expect(result.current.tasks).toHaveLength(0)
      expect(fake.mocks.transfer.clear).toHaveBeenCalledTimes(total)

      // The oldest tombstone was evicted; the newest still blocks late events.
      act(() => {
        emitTransferEvent(fake, tasks[0])
        emitTransferEvent(fake, tasks[total - 1])
      })
      expect(result.current.tasks.map((task) => task.taskId)).toEqual([tasks[0].taskId])
    } finally {
      vi.useRealTimers()
    }
  })

  it('protects IDs cleared during a pending snapshot beyond the tombstone cap', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const now = Date.now()
      const snapshot = deferred<TransferTask[]>()
      fake.mocks.transfer.getTasks.mockReturnValue(snapshot.promise)
      const total = CLEARED_TOMBSTONE_LIMIT + 5
      const tasks = Array.from({ length: total }, (_, index) =>
        transferTask({
          taskId: `t-${index}`,
          name: `${index}.txt`,
          state: 'succeeded',
          createdAt: now - 20000,
          finishedAt: now - 9000
        })
      )

      const { result } = renderHook(() => useTransferTasks(false))
      act(() => {
        for (const task of tasks) emitTransferEvent(fake, task)
      })
      expect(result.current.tasks).toHaveLength(total)

      await act(async () => {
        vi.advanceTimersByTime(1000)
      })
      expect(result.current.tasks).toHaveLength(0)

      await act(async () => {
        snapshot.resolve(tasks)
        await snapshot.promise
      })
      expect(result.current.tasks).toHaveLength(0)

      // Once the snapshot settles, pending protection is released; late-event
      // tombstones remain bounded.
      act(() => {
        emitTransferEvent(fake, tasks[0])
        emitTransferEvent(fake, tasks[total - 1])
      })
      expect(result.current.tasks.map((task) => task.taskId)).toEqual([tasks[0].taskId])
    } finally {
      vi.useRealTimers()
    }
  })

  it('handles getTasks failure without a rejection and keeps live events working', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockRejectedValue(new Error('snapshot failed'))
    const onUnhandled = vi.fn()
    process.on('unhandledRejection', onUnhandled)
    try {
      const { result } = renderHook(() => useTransferTasks(false))
      await act(async () => {
        await Promise.resolve()
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(0)

      act(() => {
        emitTransferEvent(fake, transferTask({ taskId: 't-live' }))
      })
      expect(result.current.tasks).toHaveLength(1)
      await Promise.resolve()
      expect(onUnhandled).not.toHaveBeenCalled()
    } finally {
      process.off('unhandledRejection', onUnhandled)
    }
  })

  it('treats automatic cleanup as best effort without reporting failure', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const now = Date.now()
      const task = transferTask({
        taskId: 't-auto',
        state: 'succeeded',
        createdAt: now - 20000,
        finishedAt: now - 9000
      })
      fake.mocks.transfer.getTasks.mockResolvedValue([task])
      fake.mocks.transfer.clear.mockRejectedValue(new Error('clear failed'))
      const onError = vi.fn()

      const { result } = renderHook(() => useTransferTasks(false, onError))
      await act(async () => {
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(1)

      await act(async () => {
        vi.advanceTimersByTime(1000)
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(0)
      expect(onError).not.toHaveBeenCalled()
    } finally {
      vi.useRealTimers()
    }
  })

  it('clears each auto-dismissed task exactly once under StrictMode', async () => {
    vi.useFakeTimers()
    try {
      const fake = installFakeApi()
      const now = Date.now()
      const task = (taskId: string, state: TransferTask['state']): TransferTask => ({
        taskId,
        sessionId: 's-1',
        sessionTitle: 'Host 1',
        direction: 'upload',
        name: `${taskId}.txt`,
        remotePath: `/remote/${taskId}.txt`,
        transferred: 100,
        total: 100,
        state,
        createdAt: now - 30000,
        finishedAt: now - 30000
      })
      fake.mocks.transfer.getTasks.mockResolvedValue([
        task('t-succeeded', 'succeeded'),
        task('t-cancelled', 'cancelled')
      ])

      const { result } = renderHook(() => useTransferTasks(false), {
        wrapper: ({ children }: { children: ReactNode }) => <StrictMode>{children}</StrictMode>
      })
      await act(async () => {
        await Promise.resolve()
      })
      expect(result.current.tasks).toHaveLength(2)

      await act(async () => {
        vi.advanceTimersByTime(3000)
      })
      expect(result.current.tasks).toHaveLength(0)
      expect(fake.mocks.transfer.clear.mock.calls.map(([id]) => id).sort()).toEqual([
        't-cancelled',
        't-succeeded'
      ])
    } finally {
      vi.useRealTimers()
    }
  })

  it('guards duplicate cancel calls in the same tick and releases on error', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({ taskId: 't-run', state: 'running' })
    ])
    const pending = deferred<void>()
    fake.mocks.transfer.cancel.mockReturnValueOnce(pending.promise)
    const onError = vi.fn()

    const { result } = renderHook(() => useTransferTasks(false, onError))
    await waitFor(() => expect(result.current.tasks).toHaveLength(1))

    let first!: Promise<void>
    let second!: Promise<void>
    act(() => {
      first = result.current.cancel('t-run')
      second = result.current.cancel('t-run')
    })
    expect(fake.mocks.transfer.cancel).toHaveBeenCalledTimes(1)
    expect(result.current.cancellingIds.has('t-run')).toBe(true)

    await act(async () => {
      pending.reject(new Error('cancel failed'))
      await expect(first).resolves.toBeUndefined()
      await expect(second).resolves.toBeUndefined()
    })
    expect(onError).toHaveBeenCalledTimes(1)
    expect(onError).toHaveBeenCalledWith('cancel', expect.any(Error))
    expect(result.current.cancellingIds.has('t-run')).toBe(false)

    fake.mocks.transfer.cancel.mockResolvedValueOnce(undefined)
    await act(async () => {
      await result.current.cancel('t-run')
    })
    expect(fake.mocks.transfer.cancel).toHaveBeenCalledTimes(2)
  })

  it('releases the cancel guard when a terminal event arrives', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({ taskId: 't-run', state: 'running' })
    ])
    const pending = deferred<void>()
    fake.mocks.transfer.cancel.mockReturnValueOnce(pending.promise).mockResolvedValueOnce(undefined)

    const { result } = renderHook(() => useTransferTasks(false))
    await waitFor(() => expect(result.current.tasks).toHaveLength(1))

    let first!: Promise<void>
    act(() => {
      first = result.current.cancel('t-run')
      void result.current.cancel('t-run')
    })
    expect(fake.mocks.transfer.cancel).toHaveBeenCalledTimes(1)

    await act(async () => {
      pending.resolve(undefined)
      await first
    })
    expect(result.current.cancellingIds.has('t-run')).toBe(true)

    act(() => {
      emitTransferEvent(
        fake,
        transferTask({ taskId: 't-run', state: 'cancelled', finishedAt: 2000 })
      )
    })
    expect(result.current.cancellingIds.has('t-run')).toBe(false)

    await act(async () => {
      await result.current.cancel('t-run')
    })
    expect(fake.mocks.transfer.cancel).toHaveBeenCalledTimes(2)
  })

  it('drops sample buffers on clear even when the clear fails and restores the task', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({ taskId: 't-run', state: 'running', transferred: 0, total: 1000 })
    ])
    fake.mocks.transfer.clear.mockRejectedValueOnce(new Error('clear failed'))
    const now = vi.spyOn(Date, 'now').mockReturnValue(1000)
    try {
      const { result } = renderHook(() => useTransferTasks(false))
      await waitFor(() => expect(result.current.tasks).toHaveLength(1))

      act(() => {
        emitTransferEvent(
          fake,
          transferTask({ taskId: 't-run', state: 'running', transferred: 100, total: 1000 })
        )
      })
      now.mockReturnValue(2000)
      act(() => {
        emitTransferEvent(
          fake,
          transferTask({ taskId: 't-run', state: 'running', transferred: 200, total: 1000 })
        )
      })
      expect(result.current.tasks[0].speed).toBe(100)
      expect(result.current.tasks[0].eta).toBe(8)

      await act(async () => {
        await result.current.clear('t-run')
      })
      expect(result.current.tasks).toHaveLength(1)
      expect(result.current.tasks[0].taskId).toBe('t-run')
      expect(result.current.tasks[0].speed).toBe(0)
      expect(result.current.tasks[0].eta).toBeNull()

      now.mockReturnValue(3000)
      act(() => {
        emitTransferEvent(
          fake,
          transferTask({ taskId: 't-run', state: 'running', transferred: 300, total: 1000 })
        )
      })
      expect(result.current.tasks[0].speed).toBe(0)
    } finally {
      now.mockRestore()
    }
  })

  it('ignores a stale non-terminal event after a terminal state without rebuilding active state', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([])
    const { result } = renderHook(() => useTransferTasks(false))

    act(() => {
      emitTransferEvent(
        fake,
        transferTask({
          taskId: 't-done',
          state: 'succeeded',
          transferred: 1000,
          finishedAt: 2000
        })
      )
    })
    expect(result.current.activeCount).toBe(0)
    expect(result.current.tasks[0].speed).toBe(0)

    act(() => {
      emitTransferEvent(
        fake,
        transferTask({ taskId: 't-done', state: 'running', transferred: 1200 })
      )
    })
    expect(result.current.activeCount).toBe(0)
    expect(result.current.tasks[0]).toMatchObject({
      state: 'succeeded',
      transferred: 1000,
      finishedAt: 2000,
      speed: 0,
      eta: null
    })
  })
})

describe('TransferCenter UI component', () => {
  it('renders trigger button with active badge and toggles popover', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-1',
        sessionId: 's-1',
        sessionTitle: 'Production Server',
        direction: 'upload',
        name: 'archive.tar.gz',
        remotePath: '/var/archive.tar.gz',
        transferred: 2500000,
        total: 10000000,
        state: 'running',
        createdAt: 1000
      }
    ])

    renderTransferCenter()
    const user = userEvent.setup()

    // Trigger button should display active badge "1" after snapshot resolves
    expect(await screen.findByText('1')).toBeInTheDocument()
    const toggleBtn = screen.getByRole('button', { name: /Transfers/i })
    expect(toggleBtn).toBeInTheDocument()

    // Popover is initially not in document
    expect(screen.queryByRole('region', { name: /Transfers/i })).not.toBeInTheDocument()

    // Click toggle to open popover
    await user.click(toggleBtn)

    const region = await screen.findByRole('region', { name: /Transfers/i })
    expect(region).toBeInTheDocument()
    // Verify the panel is portaled to the document body and that Base UI
    // positions the wrapper element around it.
    expect(document.body.contains(region)).toBe(true)
    expect(region.closest('.transfer-center-anchor')).toBeNull()
    const positioner = region.parentElement as HTMLElement
    expect(positioner).not.toBeNull()
    expect(positioner.style.position).toBe('fixed')
    expect(screen.getByText('archive.tar.gz')).toBeInTheDocument()
    expect(screen.getByText('Production Server')).toBeInTheDocument()
    expect(screen.getByText('Transferring')).toBeInTheDocument()
    expect(screen.getByText(/2.4 MB \/ 9.5 MB \(25%\)/)).toBeInTheDocument()

    // The progressbar is named by its file name so assistive tech can identify it.
    const progressbar = screen.getByRole('progressbar', { name: 'archive.tar.gz' })
    expect(progressbar).toBeInTheDocument()
    expect(progressbar).toHaveAttribute('aria-valuenow', '25')

    // Press Escape to close
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('region', { name: /Transfers/i })).not.toBeInTheDocument()
  })

  it('closes popover when clicking outside the portal popover and toggle button', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([])

    renderWithI18n(
      <NotificationProvider>
        <div>
          <div data-testid="outside-area">Outside</div>
          <TransferCenter />
        </div>
      </NotificationProvider>
    )
    const user = userEvent.setup()
    const toggleBtn = screen.getByRole('button', { name: /Transfers/i })

    await user.click(toggleBtn)
    expect(await screen.findByRole('region', { name: /Transfers/i })).toBeInTheDocument()

    // Click outside area (Base UI dismisses on the outside press)
    await user.click(screen.getByTestId('outside-area'))
    expect(screen.queryByRole('region', { name: /Transfers/i })).not.toBeInTheDocument()
  })

  it('does not render cancel button in finalizing state', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-fin',
        sessionId: 's-1',
        sessionTitle: 'Host A',
        direction: 'upload',
        name: 'large.iso',
        remotePath: '/remote/large.iso',
        transferred: 1000,
        total: 1000,
        state: 'finalizing',
        createdAt: 1000
      }
    ])

    renderTransferCenter()
    const user = userEvent.setup()
    const toggleBtn = await screen.findByRole('button', { name: /Transfers/i })
    await user.click(toggleBtn)

    expect(screen.getAllByText('Finalizing').length).toBeGreaterThanOrEqual(1)
    expect(screen.queryByRole('button', { name: /Cancel/i })).not.toBeInTheDocument()
  })

  it('shows empty state when there are no tasks', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([])

    renderTransferCenter()
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: /Transfers/i }))
    expect(screen.getByText('No file transfers')).toBeInTheDocument()
  })

  it('renders failed task with error box and retry button', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-err',
        sessionId: 's-1',
        sessionTitle: 'Host A',
        direction: 'download',
        name: 'database.dump',
        remotePath: '/var/db/database.dump',
        transferred: 500,
        total: 1000,
        state: 'failed',
        error: 'Permission denied (remote server)',
        createdAt: 1000,
        finishedAt: 2000
      }
    ])

    renderTransferCenter()
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    expect(screen.getByText('database.dump')).toBeInTheDocument()
    expect(screen.getByText('Failed')).toBeInTheDocument()
    expect(screen.getByText('Permission denied (remote server)')).toBeInTheDocument()

    const retryBtn = screen.getByRole('button', { name: /Retry/i })
    await user.click(retryBtn)
    expect(fake.mocks.transfer.retry).toHaveBeenCalledWith('t-err')
  })

  it('triggers clearCompleted when header button is clicked', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      {
        taskId: 't-done',
        sessionId: 's-1',
        sessionTitle: 'Host A',
        direction: 'upload',
        name: 'done.txt',
        remotePath: '/remote/done.txt',
        transferred: 100,
        total: 100,
        state: 'succeeded',
        createdAt: 1000,
        finishedAt: 2000
      }
    ])

    renderTransferCenter()
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: /Transfers/i }))
    const clearBtn = screen.getByRole('button', { name: /Clear completed/i })
    await user.click(clearBtn)

    expect(fake.mocks.transfer.clearCompleted).toHaveBeenCalledTimes(1)
  })

  it('mounts the popover popup inside the Base UI positioner wrapper', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([])

    renderTransferCenter()
    const user = userEvent.setup()

    await user.click(screen.getByRole('button', { name: /Transfers/i }))
    const popup = document.querySelector(
      '[data-bui-popover-positioner] > [data-bui-popover-popup].transfer-center-popover'
    )
    expect(popup).toBeInTheDocument()
  })

  it('shows a pending retry button and ignores a double click until it resolves', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({ taskId: 't-fail', error: 'segment missing' })
    ])
    const pending = deferred<string>()
    fake.mocks.transfer.retry.mockReturnValue(pending.promise)

    renderTransferCenter()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    const retryBtn = await screen.findByRole('button', { name: 'Retry' })
    act(() => {
      fireEvent.click(retryBtn)
      fireEvent.click(retryBtn)
    })
    expect(fake.mocks.transfer.retry).toHaveBeenCalledTimes(1)
    expect(fake.mocks.transfer.retry).toHaveBeenCalledWith('t-fail')

    const pendingBtn = screen.getByRole('button', { name: /Retrying/ })
    expect(pendingBtn).toBeDisabled()
    expect(pendingBtn).toHaveAttribute('aria-busy', 'true')

    await act(async () => {
      pending.resolve('t-retried')
      await pending.promise
    })
    await waitFor(() => {
      const button = screen.getByRole('button', { name: 'Retry' })
      expect(button).not.toBeDisabled()
      expect(button).not.toHaveAttribute('aria-busy')
    })
  })

  it('notifies when loading tasks fails and recovers on the next open', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks
      .mockRejectedValueOnce(new Error('snapshot failed'))
      .mockResolvedValueOnce([
        transferTask({
          taskId: 't-loaded',
          name: 'loaded.txt',
          state: 'running',
          transferred: 20
        })
      ])

    renderTransferCenter()
    expect(await screen.findByRole('status')).toHaveTextContent('Failed to load transfers')

    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))
    expect(await screen.findByText('loaded.txt')).toBeInTheDocument()
    expect(fake.mocks.transfer.getTasks).toHaveBeenCalledTimes(2)
  })

  it('notifies when retry fails and re-enables retry', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([transferTask({ taskId: 't-fail' })])
    fake.mocks.transfer.retry.mockRejectedValueOnce(new Error('retry failed'))

    renderTransferCenter()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    await user.click(await screen.findByRole('button', { name: 'Retry' }))
    expect(await screen.findByRole('status')).toHaveTextContent('Failed to retry transfer')
    await waitFor(() => expect(screen.getByRole('button', { name: 'Retry' })).not.toBeDisabled())
  })

  it('notifies when cancel fails and restores the cancel action', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({ taskId: 't-run', state: 'running' })
    ])
    fake.mocks.transfer.cancel.mockRejectedValueOnce(new Error('cancel failed'))

    renderTransferCenter()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    await user.click(await screen.findByRole('button', { name: 'Cancel' }))
    expect(await screen.findByRole('status')).toHaveTextContent('Failed to cancel transfer')
    await waitFor(() => expect(screen.getByRole('button', { name: 'Cancel' })).not.toBeDisabled())
  })

  it('keeps the task and notifies when manual clear fails', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({
        taskId: 't-clear',
        name: 'keep-me.txt',
        state: 'succeeded',
        finishedAt: 2000
      })
    ])
    fake.mocks.transfer.clear.mockRejectedValueOnce(new Error('clear failed'))

    renderTransferCenter()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    expect(await screen.findByText('keep-me.txt')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Clear' }))
    expect(await screen.findByRole('status')).toHaveTextContent('Failed to clear transfer')
    expect(screen.getByText('keep-me.txt')).toBeInTheDocument()
  })

  it('keeps completed tasks and notifies when clearCompleted fails', async () => {
    const fake = installFakeApi()
    fake.mocks.transfer.getTasks.mockResolvedValue([
      transferTask({
        taskId: 't-done',
        name: 'done.txt',
        state: 'succeeded',
        finishedAt: 2000
      })
    ])
    fake.mocks.transfer.clearCompleted.mockRejectedValueOnce(new Error('clear all failed'))

    renderTransferCenter()
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /Transfers/i }))

    expect(await screen.findByText('done.txt')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: /Clear completed/i }))
    expect(await screen.findByRole('status')).toHaveTextContent(
      'Failed to clear completed transfers'
    )
    expect(screen.getByText('done.txt')).toBeInTheDocument()
  })
})
