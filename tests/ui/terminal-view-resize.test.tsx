// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { StrictMode } from 'react'
import { act, render, waitFor } from '@testing-library/react'
import { TerminalView } from '../../src/renderer/src/features/sessions/TerminalView'
import { MAX_WRITE_CHARS_PER_FRAME } from '../../src/renderer/src/features/sessions/terminal-output'
import { burstPayloads } from '../support/terminal-payloads'
import { installFakeApi, type FakeApi } from '../support/helpers'
import { deferred } from '../support/deferred'
import type { ResolvedTheme } from '../../src/shared/types'

interface MockTermInstance {
  cols: number
  rows: number
  options: Record<string, unknown>
  loadAddon: ReturnType<typeof vi.fn>
  open: ReturnType<typeof vi.fn>
  write: ReturnType<typeof vi.fn>
  dispose: ReturnType<typeof vi.fn>
  onData: ReturnType<typeof vi.fn>
  clear: ReturnType<typeof vi.fn>
  clearSelection: ReturnType<typeof vi.fn>
  getSelection: ReturnType<typeof vi.fn>
  paste: ReturnType<typeof vi.fn>
}

interface MockWebglAddonInstance {
  onContextLoss: ReturnType<typeof vi.fn>
  dispose: ReturnType<typeof vi.fn>
  contextLossCb: (() => void) | null
}

const mockInstances: MockTermInstance[] = []
const mockWebglInstances: MockWebglAddonInstance[] = []
let fitMockFn: () => void

vi.mock('@xterm/xterm', () => {
  class MockTerminal {
    cols = 80
    rows = 24
    options: Record<string, unknown> = {}
    loadAddon = vi.fn()
    open = vi.fn()
    write = vi.fn()
    dispose = vi.fn()
    onData = vi.fn(() => ({ dispose: vi.fn() }))
    attachCustomKeyEventHandler = vi.fn()
    clear = vi.fn()
    clearSelection = vi.fn()
    getSelection = vi.fn(() => '')
    paste = vi.fn()

    constructor() {
      mockInstances.push(this as unknown as MockTermInstance)
    }
  }
  return { Terminal: MockTerminal }
})

vi.mock('@xterm/addon-fit', () => {
  class MockFitAddon {
    fit = vi.fn(() => {
      fitMockFn()
    })
  }
  return { FitAddon: MockFitAddon }
})

vi.mock('@xterm/addon-webgl', () => {
  class MockWebglAddon {
    onContextLoss = vi.fn((cb: () => void) => {
      this.contextLossCb = cb
      return { dispose: vi.fn() }
    })
    dispose = vi.fn()
    contextLossCb: (() => void) | null = null

    constructor() {
      mockWebglInstances.push(this)
    }
  }
  return { WebglAddon: MockWebglAddon }
})

vi.mock('@xterm/addon-unicode-graphemes', () => {
  class MockUnicodeGraphemesAddon {}
  return { UnicodeGraphemesAddon: MockUnicodeGraphemesAddon }
})

const defaultTheme: ResolvedTheme = 'dark'

describe('TerminalView Resize State Machine and Output Governance', () => {
  let fake: FakeApi
  let resizeObserverCallback: ResizeObserverCallback | null = null

  beforeEach(() => {
    mockInstances.length = 0
    mockWebglInstances.length = 0
    fake = installFakeApi()
    fitMockFn = vi.fn()

    // Mock ResizeObserver
    globalThis.ResizeObserver = class {
      constructor(cb: ResizeObserverCallback) {
        resizeObserverCallback = cb
      }
      observe = vi.fn()
      unobserve = vi.fn()
      disconnect = vi.fn()
    } as unknown as typeof ResizeObserver
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('dispatches valid initial size to sessions.resize on first visible render', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = vi.fn((sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    })

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    })
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
  })

  it('deduplicates identical ResizeObserver sizes and sends only 1 resize', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    })
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)

    // Trigger ResizeObserver with the exact same dimensions multiple times
    act(() => {
      resizeObserverCallback?.([], {} as ResizeObserver)
      resizeObserverCallback?.([], {} as ResizeObserver)
      resizeObserverCallback?.([], {} as ResizeObserver)
    })

    // Advance timers for debounce
    await act(async () => {
      await new Promise((r) => setTimeout(r, 200))
    })

    // Should NOT send duplicate resize IPC
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
  })

  it('debounces rapid size changes and dispatches the final stable size', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    })
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)

    const term = mockInstances[0]!

    // Rapid intermediate changes
    act(() => {
      term.cols = 90
      term.rows = 28
      resizeObserverCallback?.([], {} as ResizeObserver)
    })

    act(() => {
      term.cols = 105
      term.rows = 32
      resizeObserverCallback?.([], {} as ResizeObserver)
    })

    act(() => {
      term.cols = 120
      term.rows = 40
      resizeObserverCallback?.([], {} as ResizeObserver)
    })

    // Wait for debounce window (120ms) + RAF
    await act(async () => {
      await new Promise((r) => setTimeout(r, 200))
    })

    // Only the final size should be dispatched
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 120, 40)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2) // 1 initial + 1 final
  })

  it('does NOT send resize when terminal is invisible (visible=false)', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={false}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    act(() => {
      resizeObserverCallback?.([], {} as ResizeObserver)
    })

    await act(async () => {
      await new Promise((r) => setTimeout(r, 200))
    })

    expect(fake.mocks.sessions.resize).not.toHaveBeenCalled()
  })

  it('dispatches resize when transitioning from visible=false to visible=true', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    const { rerender } = render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={false}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    expect(fake.mocks.sessions.resize).not.toHaveBeenCalled()

    // Become visible
    rerender(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    })
  })

  it('handles synchronous throw in sessions.resize without freezing and retries automatically', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    // Synchronously throws
    fake.mocks.sessions.resize.mockImplementationOnce(() => {
      throw new Error('Bridge crashed synchronously')
    })

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
    })

    // Automatic retry timer (500ms) will retry and succeed without user interaction
    await act(async () => {
      await new Promise((r) => setTimeout(r, 600))
    })

    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
    expect(fake.mocks.sessions.resize).toHaveBeenLastCalledWith('s1', 80, 24)
  })

  it('automatically retries resize on failure after delay without manual user resize', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    // Rejected promise
    fake.mocks.sessions.resize.mockRejectedValueOnce(new Error('IPC network glitch'))

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
    })

    const term = mockInstances[0]!
    expect(term.dispose).not.toHaveBeenCalled()

    // Wait for auto-retry delay
    await act(async () => {
      await new Promise((r) => setTimeout(r, 600))
    })

    // Second call should have automatically retried and succeeded
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
    expect(fake.mocks.sessions.resize).toHaveBeenLastCalledWith('s1', 80, 24)
  })

  it('handles WebGL context loss cleanly and continues working with DOM renderer', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = (_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    expect(mockWebglInstances.length).toBe(1)
    const webgl = mockWebglInstances[0]!
    expect(webgl.onContextLoss).toHaveBeenCalled()

    // Trigger WebGL context loss callback
    act(() => {
      webgl.contextLossCb?.()
    })

    // WebGL addon should have been safely disposed
    expect(webgl.dispose).toHaveBeenCalledTimes(1)

    // Terminal must still accept writes, input, and resizes
    const term = mockInstances[0]!
    act(() => {
      capturedListener?.('post-context-loss-data')
    })

    await waitFor(() => {
      expect(term.write).toHaveBeenCalledWith('post-context-loss-data')
    })
    expect(term.dispose).not.toHaveBeenCalled()
  })

  it('coalesces multiple data chunks arriving in one animation frame into a single write and tracks metrics', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = vi.fn((_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    })

    window.__TERMINAL_METRICS__ = {}

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    const term = mockInstances[0]!
    expect(capturedListener).toBeTruthy()

    // Emit multiple chunks in the same tick
    act(() => {
      capturedListener!('chunk-1\n')
      capturedListener!('chunk-2\n')
      capturedListener!('chunk-3\n')
    })

    await waitFor(() => {
      expect(term.write).toHaveBeenCalledWith('chunk-1\nchunk-2\nchunk-3\n')
    })
    expect(term.write).toHaveBeenCalledTimes(1)

    // Verify metrics telemetry
    expect(window.__TERMINAL_METRICS__['s1']).toEqual(
      expect.objectContaining({
        flushCount: 1,
        totalBytesWritten: 'chunk-1\nchunk-2\nchunk-3\n'.length
      })
    )
  })

  it('flushes pending output before dispose on unmount and prevents late callbacks from writing', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = vi.fn((_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    })

    const { unmount } = render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    const term = mockInstances[0]!

    // Add pending data right before unmount
    act(() => {
      capturedListener!('tail-output-data')
    })

    // Unmount
    unmount()

    // Must have flushed pending before term.dispose
    expect(term.write).toHaveBeenCalledWith('tail-output-data')
    expect(term.dispose).toHaveBeenCalledTimes(1)

    // Any late listener invocation must be ignored
    if (capturedListener) {
      act(() => {
        capturedListener!('late-data-ignored')
      })
    }
    expect(term.write).not.toHaveBeenCalledWith('late-data-ignored')
  })

  it('updates theme without triggering sessions.resize', async () => {
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    const { rerender } = render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    await waitFor(() => {
      expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
    })

    rerender(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme="light"
      />
    )

    const term = mockInstances[0]!
    expect(term.options.theme).toEqual(expect.objectContaining({ background: '#fafafa' }))
    // Should NOT have triggered a second resize
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
  })

  it('does not invoke sessions.resize when unmounting immediately upon mount or queued resize', async () => {
    fake.mocks.sessions.resize.mockClear()
    const dataListeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      dataListeners.set(sessionId, cb)
      return () => dataListeners.delete(sessionId)
    }

    // Mount and unmount immediately in the same tick
    const { unmount } = render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )
    unmount()

    // Drain all microtasks, timers and animation frames
    await act(async () => {
      await new Promise((r) => setTimeout(r, 200))
    })

    // sessions.resize must NEVER have been called on unmounted component
    expect(fake.mocks.sessions.resize).not.toHaveBeenCalled()
  })

  it('caps a huge pending write across animation frames and concatenates in order', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = (_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    const term = mockInstances[0]!
    const big = `🚀${'x'.repeat(MAX_WRITE_CHARS_PER_FRAME)}尾`
    act(() => {
      capturedListener!(big)
    })

    await waitFor(() => {
      expect(term.write.mock.calls.length).toBeGreaterThan(1)
    })
    expect(term.write.mock.calls.map((call) => call[0] as string).join('')).toBe(big)
  })

  it('does not reload WebGL after context loss', async () => {
    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={() => () => undefined}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    expect(mockWebglInstances.length).toBe(1)
    const webgl = mockWebglInstances[0]!
    act(() => {
      webgl.contextLossCb?.()
      webgl.contextLossCb?.()
    })
    expect(webgl.dispose).toHaveBeenCalledTimes(1)
    expect(mockWebglInstances.length).toBe(1)
  })

  it('keeps writing background session output without sending resize', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = (_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    }

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={false}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    const term = mockInstances[0]!
    act(() => {
      capturedListener!('background-chunk')
    })
    await waitFor(() => {
      expect(term.write).toHaveBeenCalledWith('background-chunk')
    })
    expect(fake.mocks.sessions.resize).not.toHaveBeenCalled()
  })

  it('routes mixed output across eight sessions without crosstalk or extra instances', async () => {
    const ids = Array.from({ length: 8 }, (_, i) => `s${i + 1}`)
    const listeners = new Map<string, (data: string) => void>()
    const registerDataListener = (sessionId: string, cb: (data: string) => void) => {
      listeners.set(sessionId, cb)
      return () => listeners.delete(sessionId)
    }

    const { rerender, unmount } = render(
      <>
        {ids.map((id, index) => (
          <TerminalView
            key={id}
            sessionId={id}
            registerDataListener={registerDataListener}
            visible={index === 0}
            fontFamily="Consolas"
            fontSize={14}
            resolvedTheme={defaultTheme}
          />
        ))}
      </>
    )

    expect(mockInstances.length).toBe(8)

    for (const id of ids) {
      const payloads = burstPayloads(id, 6)
      act(() => {
        for (const payload of payloads) {
          listeners.get(id)?.(payload)
        }
      })
    }

    for (let i = 0; i < ids.length; i++) {
      rerender(
        <>
          {ids.map((id, index) => (
            <TerminalView
              key={id}
              sessionId={id}
              registerDataListener={registerDataListener}
              visible={index === i}
              fontFamily="Consolas"
              fontSize={14}
              resolvedTheme={defaultTheme}
            />
          ))}
        </>
      )
    }

    await waitFor(() => {
      for (let i = 0; i < ids.length; i++) {
        const written = mockInstances[i]!.write.mock.calls.map((call) => call[0] as string).join('')
        expect(written).toContain(`${ids[i]}-5:`)
        for (let j = 0; j < ids.length; j++) {
          if (i === j) continue
          expect(written).not.toContain(`${ids[j]}-`)
        }
      }
    })

    expect(mockInstances.length).toBe(8)
    for (const term of mockInstances) {
      expect(term.dispose).not.toHaveBeenCalled()
    }

    unmount()
    for (const term of mockInstances) {
      expect(term.dispose).toHaveBeenCalledTimes(1)
    }
    expect(listeners.size).toBe(0)
  })

  it('records diagnostic counters when window.__TERMINAL_METRICS__ is present', async () => {
    let capturedListener: ((data: string) => void) | null = null
    const registerDataListener = (_sessionId: string, cb: (data: string) => void) => {
      capturedListener = cb
      return () => {
        capturedListener = null
      }
    }
    window.__TERMINAL_METRICS__ = {}

    render(
      <TerminalView
        sessionId="s1"
        registerDataListener={registerDataListener}
        visible={true}
        fontFamily="Consolas"
        fontSize={14}
        resolvedTheme={defaultTheme}
      />
    )

    act(() => {
      capturedListener!('a')
      capturedListener!('b')
    })
    await waitFor(() => {
      expect(window.__TERMINAL_METRICS__?.['s1']?.writeCount).toBe(1)
    })
    expect(window.__TERMINAL_METRICS__?.['s1']).toEqual(
      expect.objectContaining({
        dataReceiveCount: 2,
        flushCount: 1,
        writeCount: 1,
        resizeIpcCount: 1
      })
    )
  })

  type TerminalViewProps = Parameters<typeof TerminalView>[0]
  type TerminalViewHarness = Omit<ReturnType<typeof render>, 'rerender'> & {
    rafCallbacks: Map<number, FrameRequestCallback>
    cancelRaf: ReturnType<typeof vi.fn>
    rerender: (next?: Partial<TerminalViewProps>) => void
    flushRaf: () => Promise<void>
    settle: (ms?: number) => Promise<void>
  }

  const flushMicrotasks = async (): Promise<void> => {
    await act(async () => {
      for (let i = 0; i < 10; i++) await Promise.resolve()
    })
  }

  const mountTerminalView = (
    overrides: Partial<TerminalViewProps> = {},
    options: { strict?: boolean } = {}
  ): TerminalViewHarness => {
    vi.useFakeTimers()
    let nextRafId = 1
    const rafCallbacks = new Map<number, FrameRequestCallback>()
    const cancelRaf: ReturnType<typeof vi.fn> = vi.fn((id: number) => {
      rafCallbacks.delete(id)
    })
    vi.stubGlobal(
      'requestAnimationFrame',
      vi.fn((cb: FrameRequestCallback) => {
        const id = nextRafId++
        rafCallbacks.set(id, cb)
        return id
      })
    )
    vi.stubGlobal('cancelAnimationFrame', cancelRaf)

    const props: TerminalViewProps = {
      sessionId: 's1',
      registerDataListener: vi.fn(() => () => undefined),
      visible: true,
      fontFamily: 'Consolas',
      fontSize: 14,
      resolvedTheme: defaultTheme,
      ...overrides
    }
    const elementFor = (next: Partial<TerminalViewProps> = {}): React.JSX.Element => {
      const terminal = <TerminalView {...props} {...next} />
      return options.strict ? <StrictMode>{terminal}</StrictMode> : terminal
    }

    const view = render(elementFor())
    const rerender = (next: Partial<TerminalViewProps> = {}): void => {
      view.rerender(elementFor(next))
    }
    const flushRaf = async (): Promise<void> => {
      const callbacks = Array.from(rafCallbacks.values())
      rafCallbacks.clear()
      await act(async () => {
        for (const cb of callbacks) cb(0)
        await Promise.resolve()
        await Promise.resolve()
        await Promise.resolve()
      })
    }
    const settle = async (ms = 0): Promise<void> => {
      await act(async () => {
        await vi.advanceTimersByTimeAsync(ms)
      })
      await flushRaf()
    }
    return { ...view, rafCallbacks, cancelRaf, rerender, flushRaf, settle }
  }

  it('sends the initial resize for a new session after the previous session acknowledged the same size', async () => {
    const view = mountTerminalView()
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)

    view.rerender({ sessionId: 's2' })
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s2', 80, 24)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
  })

  it('ignores a deferred resize success from the previous session after rerender', async () => {
    const first = deferred<void>()
    const second = deferred<void>()
    fake.mocks.sessions.resize
      .mockReturnValueOnce(first.promise)
      .mockReturnValueOnce(second.promise)
    const view = mountTerminalView()

    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    view.rerender({ sessionId: 's2' })
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s2', 80, 24)

    const term = mockInstances[1]!
    term.cols = 100
    term.rows = 30
    act(() => {
      resizeObserverCallback?.([], {} as ResizeObserver)
    })
    await view.settle(120)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)

    await act(async () => {
      first.resolve()
    })
    await flushMicrotasks()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)

    await act(async () => {
      second.resolve()
    })
    await flushMicrotasks()
    expect(fake.mocks.sessions.resize).toHaveBeenLastCalledWith('s2', 100, 30)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(3)
  })

  it('ignores a deferred resize failure from the previous session without scheduling a retry', async () => {
    const first = deferred<void>()
    fake.mocks.sessions.resize.mockReturnValueOnce(first.promise)
    const view = mountTerminalView()

    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)
    view.rerender({ sessionId: 's2' })
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s2', 80, 24)
    await flushMicrotasks()

    const term = mockInstances[1]!
    term.cols = 100
    term.rows = 30
    await act(async () => {
      first.reject(new Error('stale session failure'))
    })
    await flushMicrotasks()
    await view.settle(600)

    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
    expect(fake.mocks.sessions.resize).toHaveBeenLastCalledWith('s2', 80, 24)
  })

  it('cancels a stale animation frame from the previous session and coalesces queued fits', async () => {
    const view = mountTerminalView()
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)

    const firstTerm = mockInstances[0]!
    firstTerm.cols = 90
    firstTerm.rows = 30
    view.rerender({ sessionId: 's1', fontSize: 15 })
    expect(view.rafCallbacks.size).toBe(1)

    view.rerender({ sessionId: 's2', fontSize: 15 })
    expect(view.rafCallbacks.size).toBe(1)

    const secondTerm = mockInstances[1]!
    secondTerm.cols = 100
    secondTerm.rows = 30
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s2', 100, 30)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
  })

  it('stale canceled animation-frame callbacks cannot clear the newer session handle', async () => {
    const view = mountTerminalView()
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)

    view.rerender({ sessionId: 's1', fontSize: 15 })
    expect(view.rafCallbacks.size).toBe(1)
    const [staleId, staleCallback] = Array.from(view.rafCallbacks.entries())[0]!

    view.rerender({ sessionId: 's2', fontSize: 15 })
    expect(view.rafCallbacks.size).toBe(1)
    const [newerId] = Array.from(view.rafCallbacks.keys())
    expect(newerId).not.toBe(staleId)

    act(() => {
      staleCallback(0)
    })

    // The newer handle is still tracked, so a new immediate fit cancels it.
    view.rerender({ sessionId: 's2', fontSize: 16 })
    expect(view.cancelRaf).toHaveBeenCalledWith(newerId)
    expect(view.rafCallbacks.has(newerId)).toBe(false)
    expect(view.rafCallbacks.size).toBe(1)

    const secondTerm = mockInstances[1]!
    secondTerm.cols = 100
    secondTerm.rows = 30
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s2', 100, 30)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(2)
  })

  it('starts a single resize lifecycle under StrictMode effect re-mounts', async () => {
    const view = mountTerminalView({}, { strict: true })
    await view.flushRaf()
    expect(fake.mocks.sessions.resize).toHaveBeenCalledWith('s1', 80, 24)

    await view.settle(200)
    expect(fake.mocks.sessions.resize).toHaveBeenCalledTimes(1)
    const activeTerm = mockInstances[mockInstances.length - 1]!
    expect(activeTerm.dispose).not.toHaveBeenCalled()
  })
})
