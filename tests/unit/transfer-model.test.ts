import { describe, expect, it } from 'vitest'
import type { TransferTask } from '../../src/shared/types'
import {
  appendProgressSample,
  beginClearedSnapshot,
  buildTransferTasks,
  CLEARED_TOMBSTONE_LIMIT,
  collectDismissableTaskIds,
  compareTransferTasks,
  computeTransferMetrics,
  countActiveTasks,
  createClearedTaskState,
  finishClearedSnapshot,
  forgetClearedTask,
  formatEta,
  formatSpeed,
  isActiveState,
  isClearedTask,
  isTerminalState,
  mergeTask,
  orderTransferTasks,
  rememberClearedTask,
  type ProgressSample
} from '../../src/renderer/src/features/transfers/transfer-model'

function task(overrides: Partial<TransferTask> = {}): TransferTask {
  return {
    taskId: 't-1',
    sessionId: 's-1',
    sessionTitle: 'Host',
    direction: 'upload',
    name: 'file.bin',
    remotePath: '/remote/file.bin',
    transferred: 0,
    total: 1000,
    state: 'running',
    createdAt: 1000,
    ...overrides
  }
}

describe('transfer formatting', () => {
  it('formats speed and invalid values as 0 B/s', () => {
    expect(formatSpeed(0)).toBe('0 B/s')
    expect(formatSpeed(-1)).toBe('0 B/s')
    expect(formatSpeed(Number.NaN)).toBe('0 B/s')
    expect(formatSpeed(Number.POSITIVE_INFINITY)).toBe('0 B/s')
    expect(formatSpeed(1024)).toBe('1.0 KB/s')
    expect(formatSpeed(1024 * 1024)).toBe('1.0 MB/s')
  })

  it('formats ETA states and durations', () => {
    expect(formatEta(10, true)).toBe('finalizing')
    expect(formatEta(null)).toBe('calculating')
    expect(formatEta(Number.NaN)).toBe('calculating')
    expect(formatEta(-1)).toBe('calculating')
    expect(formatEta(0)).toBe('almostDone')
    expect(formatEta(1)).toBe('almostDone')
    expect(formatEta(1.2)).toBe('2s')
    expect(formatEta(59.2)).toBe('60s')
    expect(formatEta(60)).toBe('1m 0s')
    expect(formatEta(75)).toBe('1m 15s')
    expect(formatEta(125)).toBe('2m 5s')
  })
})

describe('transfer task merge and ordering', () => {
  it('classifies active and terminal states', () => {
    expect(isActiveState('queued')).toBe(true)
    expect(isActiveState('running')).toBe(true)
    expect(isActiveState('finalizing')).toBe(true)
    expect(isActiveState('succeeded')).toBe(false)
    expect(isActiveState('failed')).toBe(false)
    expect(isActiveState('cancelled')).toBe(false)
    expect(isTerminalState('succeeded')).toBe(true)
    expect(isTerminalState('failed')).toBe(true)
    expect(isTerminalState('cancelled')).toBe(true)
    expect(isTerminalState('running')).toBe(false)
  })

  it('accepts new and newer states while rejecting stale progress updates', () => {
    const incoming = task({ state: 'running', transferred: 10 })
    expect(mergeTask(undefined, incoming)).toBe(incoming)

    const running = task({ state: 'running', transferred: 500 })
    expect(mergeTask(running, task({ state: 'running', transferred: 400 }))).toMatchObject({
      state: 'running',
      transferred: 500
    })

    const finalizing = task({ state: 'finalizing', transferred: 600 })
    expect(mergeTask(running, finalizing)).toMatchObject({
      state: 'finalizing',
      transferred: 600
    })
  })

  it('never regresses terminal state or state rank', () => {
    const succeeded = task({
      state: 'succeeded',
      transferred: 1000,
      finishedAt: 2000
    })
    expect(mergeTask(succeeded, task({ state: 'running', transferred: 0 }))).toBe(succeeded)

    const queued = task({ state: 'queued', transferred: 0 })
    expect(mergeTask(queued, task({ state: 'running', transferred: 100 })).state).toBe('running')

    const running = task({ state: 'running', transferred: 300 })
    expect(mergeTask(running, task({ state: 'queued', transferred: 0 }))).toBe(running)
    expect(mergeTask(task({ state: 'finalizing' }), task({ state: 'running' }))).toMatchObject({
      state: 'finalizing'
    })
  })

  it('preserves finishedAt when a terminal event omits it', () => {
    const existing = task({ state: 'failed', finishedAt: 5000 })
    const merged = mergeTask(existing, task({ state: 'failed', transferred: 900 }))
    expect(merged.finishedAt).toBe(5000)
    expect(merged.transferred).toBe(900)
  })

  it('orders active tasks first and then newest first without mutating input', () => {
    const tasks = [
      task({ taskId: 'old-done', state: 'succeeded', createdAt: 100 }),
      task({ taskId: 'new-done', state: 'failed', createdAt: 400 }),
      task({ taskId: 'old-active', state: 'running', createdAt: 200 }),
      task({ taskId: 'new-active', state: 'queued', createdAt: 300 })
    ]
    const snapshot = orderTransferTasks(tasks)
    expect(snapshot.map((t) => t.taskId)).toEqual([
      'new-active',
      'old-active',
      'new-done',
      'old-done'
    ])
    expect(tasks.map((t) => t.taskId)).toEqual(['old-done', 'new-done', 'old-active', 'new-active'])
    expect(compareTransferTasks(tasks[2], tasks[3])).toBeGreaterThan(0)
    expect(compareTransferTasks(tasks[3], tasks[2])).toBeLessThan(0)
    expect(compareTransferTasks(tasks[0], tasks[1])).toBeGreaterThan(0)
  })
})

describe('transfer metrics', () => {
  const samples: ProgressSample[] = [
    { timestamp: 1000, transferred: 100 },
    { timestamp: 2000, transferred: 600 }
  ]

  it('computes speed and ETA from the sample window', () => {
    expect(computeTransferMetrics(task({ transferred: 600 }), samples)).toEqual({
      speed: 500,
      eta: 0.8
    })
    expect(
      computeTransferMetrics(task({ state: 'finalizing', transferred: 600 }), samples)
    ).toEqual({
      speed: 500,
      eta: 0.8
    })
  })

  it('returns zero metrics for inactive tasks, missing samples, short intervals and bad totals', () => {
    expect(computeTransferMetrics(task({ state: 'succeeded', transferred: 600 }), samples)).toEqual(
      { speed: 0, eta: null }
    )
    expect(computeTransferMetrics(task({ transferred: 100 }), [samples[0]])).toEqual({
      speed: 0,
      eta: null
    })
    expect(
      computeTransferMetrics(task({ transferred: 100 }), [
        { timestamp: 1000, transferred: 100 },
        { timestamp: 1100, transferred: 200 }
      ])
    ).toEqual({ speed: 0, eta: null })
    expect(computeTransferMetrics(task({ transferred: 100, total: 0 }), samples)).toEqual({
      speed: 500,
      eta: null
    })
    expect(
      computeTransferMetrics(task({ transferred: 100 }), [
        { timestamp: 1000, transferred: 200 },
        { timestamp: 2000, transferred: 100 }
      ])
    ).toEqual({ speed: 0, eta: null })
  })

  it('clamps ETA at zero when transferred exceeds total', () => {
    expect(computeTransferMetrics(task({ transferred: 1200, total: 1000 }), samples)).toEqual({
      speed: 500,
      eta: 0
    })
  })

  it('appends samples and drops ones outside the window', () => {
    const appended = appendProgressSample(
      [
        { timestamp: 1000, transferred: 100 },
        { timestamp: 3000, transferred: 300 }
      ],
      500,
      4000
    )
    expect(appended).toEqual([
      { timestamp: 3000, transferred: 300 },
      { timestamp: 4000, transferred: 500 }
    ])
    expect(appendProgressSample(undefined, 10, 100)).toEqual([{ timestamp: 100, transferred: 10 }])
  })

  it('builds sorted tasks with metrics and counts active tasks', () => {
    const tasks = [
      task({ taskId: 'done', state: 'succeeded', createdAt: 500 }),
      task({ taskId: 'run', state: 'running', transferred: 600, createdAt: 100 })
    ]
    const sampleMap = new Map<string, ProgressSample[]>([['run', samples]])
    expect(buildTransferTasks(tasks, sampleMap).map((t) => [t.taskId, t.speed, t.eta])).toEqual([
      ['run', 500, 0.8],
      ['done', 0, null]
    ])
    expect(countActiveTasks(tasks)).toBe(1)
    expect(
      countActiveTasks([
        task({ taskId: 'q', state: 'queued' }),
        task({ taskId: 'f', state: 'finalizing' })
      ])
    ).toBe(2)
  })
})

describe('transfer dismissal selection', () => {
  it('uses per-state dismissal thresholds and ignores unfinished tasks', () => {
    const now = 100_000
    const tasks = [
      task({ taskId: 's-too-new', state: 'succeeded', finishedAt: now - 7999 }),
      task({ taskId: 's-ready', state: 'succeeded', finishedAt: now - 8000 }),
      task({ taskId: 'c-too-new', state: 'cancelled', finishedAt: now - 11999 }),
      task({ taskId: 'c-ready', state: 'cancelled', finishedAt: now - 12000 }),
      task({ taskId: 'f-too-new', state: 'failed', finishedAt: now - 29999 }),
      task({ taskId: 'f-ready', state: 'failed', finishedAt: now - 30000 }),
      task({ taskId: 'running', state: 'running' }),
      task({ taskId: 'no-finished', state: 'failed' })
    ]
    expect(collectDismissableTaskIds(tasks, now)).toEqual(['s-ready', 'c-ready', 'f-ready'])
  })
})

describe('bounded cleared-task state', () => {
  it('keeps FIFO tombstones bounded and refreshes repeated IDs', () => {
    const state = createClearedTaskState()
    const total = CLEARED_TOMBSTONE_LIMIT + 2
    for (let i = 0; i < total; i++) rememberClearedTask(state, `t-${i}`)
    expect(state.tombstones.size).toBe(CLEARED_TOMBSTONE_LIMIT)
    expect(isClearedTask(state, 't-0')).toBe(false)
    expect(isClearedTask(state, 't-1')).toBe(false)
    expect(isClearedTask(state, 't-2')).toBe(true)
    expect(isClearedTask(state, `t-${total - 1}`)).toBe(true)

    rememberClearedTask(state, 't-2')
    expect(Array.from(state.tombstones).at(-1)).toBe('t-2')
    expect(state.tombstones.size).toBe(CLEARED_TOMBSTONE_LIMIT)
  })

  it('protects unbounded IDs cleared during a pending snapshot then bounds them', () => {
    const state = createClearedTaskState()
    const total = CLEARED_TOMBSTONE_LIMIT + 5
    const pending = beginClearedSnapshot(state)
    expect(state.pending).toBe(pending)
    for (let i = 0; i < total; i++) rememberClearedTask(state, `t-${i}`)
    expect(state.tombstones.size).toBe(CLEARED_TOMBSTONE_LIMIT)
    for (let i = 0; i < total; i++) expect(isClearedTask(state, `t-${i}`)).toBe(true)

    finishClearedSnapshot(state)
    expect(state.pending).toBeNull()
    expect(isClearedTask(state, 't-0')).toBe(false)
    expect(isClearedTask(state, `t-${total - 1}`)).toBe(true)
  })

  it('forgets a cleared id from both tombstones and pending snapshot state', () => {
    const state = createClearedTaskState()
    beginClearedSnapshot(state)
    rememberClearedTask(state, 't-1')
    expect(isClearedTask(state, 't-1')).toBe(true)
    forgetClearedTask(state, 't-1')
    expect(isClearedTask(state, 't-1')).toBe(false)
    expect(state.tombstones.has('t-1')).toBe(false)
    expect(state.pending?.has('t-1')).toBe(false)

    rememberClearedTask(state, 't-old')
    finishClearedSnapshot(state)
    const secondPending = beginClearedSnapshot(state)
    expect(secondPending.has('t-1')).toBe(false)
    expect(secondPending.has('t-old')).toBe(true)
  })
})
