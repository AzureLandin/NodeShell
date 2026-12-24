// @vitest-environment jsdom
import { useState, type ReactElement } from 'react'
import { describe, expect, it } from 'vitest'
import { act, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MonitorPanel } from '../../src/renderer/src/features/monitoring/MonitorPanel'
import type { MonitorSnapshot, MonitorUpdateEvent } from '../../src/shared/types'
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
})
