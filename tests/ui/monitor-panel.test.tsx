// @vitest-environment jsdom
import { StrictMode, useState, type ReactElement } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { act, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MonitorPanel } from '../../src/renderer/src/features/monitoring/MonitorPanel'
import type { MonitorSnapshot, MonitorUpdateEvent } from '../../src/shared/types'
import { deferred } from '../support/deferred'
import { installFakeApi, renderWithI18n, type FakeApi } from '../support/helpers'

function makeSnapshot(overrides: Partial<MonitorSnapshot> = {}): MonitorSnapshot {
  return {
    title: 'host-a',
    cpuPercent: 42,
    memUsedBytes: 256,
    memTotalBytes: 1024,
    swapUsedBytes: 0,
    swapTotalBytes: 0,
    load1: 0.1,
    load5: 0.2,
    load15: 0.3,
    netRxBps: 1024,
    netTxBps: 2048,
    processes: [],
    updatedAt: 1,
    ...overrides
  }
}

/** Deliver to the newest subscriber; the fake api's off() is a no-op. */
function emitUpdate(fake: FakeApi, event: MonitorUpdateEvent): void {
  const calls = fake.mocks.monitor.onUpdate.mock.calls
  const cb = calls[calls.length - 1]?.[0] as ((e: MonitorUpdateEvent) => void) | undefined
  if (!cb) throw new Error('emitUpdate: monitor.onUpdate never subscribed')
  act(() => cb(event))
}

async function advanceTime(milliseconds: number): Promise<void> {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(milliseconds)
  })
}

async function settle(): Promise<void> {
  await act(async () => {
    await Promise.resolve()
  })
}

afterEach(() => {
  vi.useRealTimers()
})

describe('MonitorPanel', () => {
  it('renders live snapshots and keeps the network history graph', async () => {
    const fake = installFakeApi()
    renderWithI18n(<MonitorPanel activeSessionId="s1" activeSessionTitle="prod-web" connected />)

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot() })
    emitUpdate(fake, {
      sessionId: 's1',
      snapshot: makeSnapshot({ netRxBps: 4096, netTxBps: 8192 })
    })

    expect(screen.getByText('host-a')).toBeInTheDocument()
    expect(screen.getByText('42%')).toBeInTheDocument()
    expect(screen.getByText('4.0K/s')).toBeInTheDocument()
    expect(document.querySelectorAll('.net-probe-line-down')).toHaveLength(1)
    expect(document.querySelector('.net-probe-line-down')?.getAttribute('points')).toBeTruthy()
  })

  it('clears the previous session immediately when switching between connected sessions', async () => {
    const fake = installFakeApi()
    function Harness(): ReactElement {
      const [id, setId] = useState('s1')
      return (
        <div>
          <button type="button" onClick={() => setId('s2')}>
            swap
          </button>
          <MonitorPanel
            activeSessionId={id}
            activeSessionTitle={id === 's1' ? 'host-a' : 'host-b'}
            connected
          />
        </div>
      )
    }
    renderWithI18n(<Harness />)
    const user = userEvent.setup()

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot({ title: 'live-a' }) })
    expect(screen.getByText('live-a')).toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).not.toBeNull()

    await user.click(screen.getByRole('button', { name: 'swap' }))

    // A's title, CPU value and history are gone before B emits anything.
    expect(screen.queryByText('live-a')).not.toBeInTheDocument()
    expect(screen.queryByText('42%')).not.toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).toBeNull()
    expect(screen.getByText('host-b')).toBeInTheDocument()

    // A late frame from the old subscription/activation cannot bleed through.
    const stale = fake.mocks.monitor.onUpdate.mock.calls[0]?.[0] as
      ((e: MonitorUpdateEvent) => void) | undefined
    act(() => stale?.({ sessionId: 's1', snapshot: makeSnapshot({ title: 'late-a' }) }))
    expect(screen.queryByText('late-a')).not.toBeInTheDocument()

    emitUpdate(fake, { sessionId: 's2', snapshot: makeSnapshot({ title: 'live-b' }) })
    expect(screen.getByText('live-b')).toBeInTheDocument()
  })

  it('clears network history when a null snapshot arrives', async () => {
    const fake = installFakeApi()
    renderWithI18n(<MonitorPanel activeSessionId="s1" activeSessionTitle="prod-web" connected />)

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot() })
    expect(document.querySelector('.net-probe-line-down')).not.toBeNull()

    emitUpdate(fake, { sessionId: 's1', snapshot: null })

    expect(document.querySelector('.net-probe-line-down')).toBeNull()
    expect(screen.getByText('prod-web')).toBeInTheDocument()
    expect(screen.getAllByText('—').length).toBeGreaterThan(0)
  })

  it('labels network rates by direction and announces errors', () => {
    const fake = installFakeApi()
    renderWithI18n(<MonitorPanel activeSessionId="s1" activeSessionTitle="prod-web" connected />)

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot() })
    expect(screen.getByLabelText(/Upload/)).toHaveTextContent('2.0K/s')
    expect(screen.getByLabelText(/Download/)).toHaveTextContent('1.0K/s')

    emitUpdate(fake, { sessionId: 's1', snapshot: null, error: 'monitor unavailable' })
    expect(screen.getByRole('alert')).toHaveTextContent('monitor unavailable')
  })

  it('debounces activation and lets the latest deferred target win without overlapping clears', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    const first = deferred<void>()
    fake.mocks.monitor.setActive.mockReturnValueOnce(first.promise).mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )

    expect(fake.mocks.monitor.setActive).not.toHaveBeenCalled()
    await advanceTime(399)
    expect(fake.mocks.monitor.setActive).not.toHaveBeenCalled()
    await advanceTime(1)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledWith('s1', 'host-a')

    view.rerender(<MonitorPanel activeSessionId="s2" activeSessionTitle="host-b" connected />)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)

    await act(async () => {
      first.resolve(undefined)
      await first.promise
    })
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, 's2', 'host-b')
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)

    emitUpdate(fake, { sessionId: 's2', snapshot: makeSnapshot({ title: 'live-b' }) })
    expect(screen.getByText('live-b')).toBeInTheDocument()
  })

  it('serializes a delayed clear and coalesces rapid switches to the last session', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    fake.mocks.monitor.setActive.mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledWith('s1', 'host-a')

    const clear = deferred<void>()
    fake.mocks.monitor.setActive.mockReturnValueOnce(clear.promise).mockResolvedValue(undefined)
    view.rerender(<MonitorPanel activeSessionId="s2" activeSessionTitle="host-b" connected />)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, null)
    view.rerender(<MonitorPanel activeSessionId="s3" activeSessionTitle="host-c" connected />)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)

    await act(async () => {
      clear.resolve(undefined)
      await clear.promise
    })
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(3)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(3, 's3', 'host-c')
    expect(fake.mocks.monitor.setActive.mock.calls.filter((call) => call[0] === null)).toHaveLength(
      1
    )
  })

  it('shows the localized unavailable message for a current failure and recovers on a new session', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    fake.mocks.monitor.setActive
      .mockRejectedValueOnce(new Error('sensitive backend detail'))
      .mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    await settle()

    expect(screen.getByRole('alert')).toHaveTextContent(
      'Monitoring unavailable (Linux /proc required).'
    )
    expect(screen.queryByText(/sensitive backend detail/)).not.toBeInTheDocument()

    view.rerender(<MonitorPanel activeSessionId="s2" activeSessionTitle="host-b" connected />)
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    await advanceTime(400)
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenLastCalledWith('s2', 'host-b')

    emitUpdate(fake, { sessionId: 's2', snapshot: makeSnapshot({ title: 'live-b' }) })
    expect(screen.getByText('live-b')).toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('ignores a delayed rejection from a replaced target and still activates the latest intent', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    const first = deferred<void>()
    fake.mocks.monitor.setActive.mockReturnValueOnce(first.promise).mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)

    view.rerender(<MonitorPanel activeSessionId="s2" activeSessionTitle="host-b" connected />)
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    await act(async () => {
      first.reject(new Error('old failure'))
      await first.promise.catch(() => undefined)
    })

    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, 's2', 'host-b')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    emitUpdate(fake, { sessionId: 's2', snapshot: makeSnapshot({ title: 'live-b' }) })
    expect(screen.getByText('live-b')).toBeInTheDocument()
  })

  it('clears snapshot, history and ignores events across disconnect and reconnect', () => {
    const fake = installFakeApi()
    fake.mocks.monitor.setActive.mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    const oldCallback = fake.mocks.monitor.onUpdate.mock.calls[0]?.[0] as
      ((event: MonitorUpdateEvent) => void) | undefined

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot({ title: 'live-a' }) })
    expect(screen.getByText('live-a')).toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).not.toBeNull()

    view.rerender(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected={false} />
    )
    expect(screen.queryByText('live-a')).not.toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).toBeNull()

    act(() =>
      oldCallback?.({
        sessionId: 's1',
        snapshot: makeSnapshot({ title: 'late-a' }),
        error: 'late error'
      })
    )
    expect(screen.queryByText('late-a')).not.toBeInTheDocument()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).toBeNull()

    view.rerender(<MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />)
    act(() =>
      oldCallback?.({
        sessionId: 's1',
        snapshot: makeSnapshot({ title: 'older-a' })
      })
    )
    expect(screen.queryByText('older-a')).not.toBeInTheDocument()

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot({ title: 'fresh-a' }) })
    expect(screen.getByText('fresh-a')).toBeInTheDocument()
  })

  it('serializes cleanup deactivation after a delayed activation on unmount', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    const active = deferred<void>()
    fake.mocks.monitor.setActive.mockReturnValueOnce(active.promise).mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    const callback = fake.mocks.monitor.onUpdate.mock.calls[0]?.[0] as
      ((event: MonitorUpdateEvent) => void) | undefined

    view.unmount()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    await act(async () => {
      active.resolve(undefined)
      await active.promise
    })
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, null)
    act(() => callback?.({ sessionId: 's1', snapshot: makeSnapshot({ title: 'late-a' }) }))
    expect(screen.queryByText('late-a')).not.toBeInTheDocument()
  })

  it('serializes a deferred activation across unmount and remount so the new session wins', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    const first = deferred<void>()
    const second = deferred<void>()
    let callCount = 0
    let inFlight = 0
    let maxInFlight = 0
    fake.mocks.monitor.setActive.mockImplementation(() => {
      callCount += 1
      inFlight += 1
      maxInFlight = Math.max(maxInFlight, inFlight)
      const request =
        callCount === 1 ? first.promise : callCount === 2 ? second.promise : Promise.resolve()
      void request.then(
        () => {
          inFlight -= 1
        },
        () => {
          inFlight -= 1
        }
      )
      return request
    })

    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledWith('s1', 'host-a')

    view.unmount()
    renderWithI18n(<MonitorPanel activeSessionId="s2" activeSessionTitle="host-b" connected />)
    await advanceTime(450)
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    expect(maxInFlight).toBe(1)

    await act(async () => {
      first.resolve(undefined)
      await first.promise
    })
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, 's2', 'host-b')
    expect(maxInFlight).toBe(1)

    await act(async () => {
      second.resolve(undefined)
      await second.promise
    })
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive.mock.calls.at(-1)).toEqual(['s2', 'host-b'])
    expect(maxInFlight).toBe(1)
  })

  it('reactivates the same session after a clear rejection leaves backend state unknown', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    fake.mocks.monitor.setActive
      .mockResolvedValueOnce(undefined)
      .mockRejectedValueOnce(new Error('unknown backend state'))
      .mockResolvedValue(undefined)
    const view = renderWithI18n(
      <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
    )
    await advanceTime(400)
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(1)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(1, 's1', 'host-a')

    view.unmount()
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(2)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(2, null)

    renderWithI18n(<MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />)
    await advanceTime(400)
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(3)
    expect(fake.mocks.monitor.setActive).toHaveBeenNthCalledWith(3, 's1', 'host-a')

    await advanceTime(1000)
    await settle()
    expect(fake.mocks.monitor.setActive).toHaveBeenCalledTimes(3)
  })

  it('activates once and renders updates under StrictMode', async () => {
    vi.useFakeTimers()
    const fake = installFakeApi()
    fake.mocks.monitor.setActive.mockResolvedValue(undefined)
    const view = renderWithI18n(
      <StrictMode>
        <MonitorPanel activeSessionId="s1" activeSessionTitle="host-a" connected />
      </StrictMode>
    )
    await advanceTime(400)
    await settle()

    const activeCalls = fake.mocks.monitor.setActive.mock.calls.filter((call) => call[0] === 's1')
    expect(activeCalls).toHaveLength(1)
    expect(activeCalls[0]).toEqual(['s1', 'host-a'])
    expect(fake.mocks.monitor.setActive.mock.calls.at(-1)).toEqual(['s1', 'host-a'])

    emitUpdate(fake, { sessionId: 's1', snapshot: makeSnapshot({ title: 'live-a' }) })
    expect(screen.getByText('live-a')).toBeInTheDocument()
    expect(document.querySelector('.net-probe-line-down')).not.toBeNull()
    view.unmount()
  })
})
