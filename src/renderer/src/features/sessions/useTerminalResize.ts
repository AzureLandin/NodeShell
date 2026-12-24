import { useLayoutEffect, useRef } from 'react'
import type { FitAddon } from '@xterm/addon-fit'
import type { Terminal } from '@xterm/xterm'
import type { TerminalMetrics } from './TerminalView'

/** Debounce window for layout changes (window resize, sidebar / SFTP animations). */
const RESIZE_DEBOUNCE_MS = 120

/** Automatic retry delay after an IPC resize failure. */
const RESIZE_RETRY_DELAY_MS = 500

interface TerminalSize {
  cols: number
  rows: number
}

/** Structural ref so the hook can share the owner's live values across effects. */
type LiveRef<T> = { current: T }

interface ResizeOwner {
  sessionId: string
  lifetime: number
}

export interface TerminalResizeHost {
  sessionId: string
  visibleRef: LiveRef<boolean>
  termRef: LiveRef<Terminal | null>
  fitRef: LiveRef<FitAddon | null>
  disposedRef: LiveRef<boolean>
  metricsRef: LiveRef<TerminalMetrics>
  publishMetrics: (sessionId: string, metrics: TerminalMetrics) => void
}

export interface TerminalResizeController {
  scheduleFit: (immediate?: boolean) => void
  observeContainer: (element: HTMLElement) => () => void
  cancelTimers: () => void
  dispose: () => void
}

/**
 * Owns the remote PTY resize state machine: deduplication of identical sizes,
 * queueing while a resize is in flight, debounce/RAF scheduling and automatic
 * retry after an IPC failure. All state lives in refs so the callbacks stay
 * usable from effects without re-running the terminal lifecycle.
 */
export function useTerminalResize({
  sessionId,
  visibleRef,
  termRef,
  fitRef,
  disposedRef,
  metricsRef,
  publishMetrics
}: TerminalResizeHost): TerminalResizeController {
  const desiredSizeRef = useRef<TerminalSize | null>(null)
  const acknowledgedSizeRef = useRef<TerminalSize | null>(null)
  const inFlightSizeRef = useRef<TerminalSize | null>(null)
  const fitTimerRef = useRef<number | null>(null)
  const retryTimerRef = useRef<number | null>(null)
  const rafRef = useRef<number | null>(null)
  // Committed owner of the current terminal lifetime. Every async callback
  // captures its lifetime so work from a disposed or previous-session instance
  // is inert.
  const ownerRef = useRef<ResizeOwner>({ sessionId, lifetime: 1 })

  const clearScheduled = (): void => {
    if (fitTimerRef.current != null) {
      window.clearTimeout(fitTimerRef.current)
      fitTimerRef.current = null
    }
    if (retryTimerRef.current != null) {
      window.clearTimeout(retryTimerRef.current)
      retryTimerRef.current = null
    }
    if (rafRef.current != null) {
      cancelAnimationFrame(rafRef.current)
      rafRef.current = null
    }
  }

  const resetResizeState = (): void => {
    clearScheduled()
    desiredSizeRef.current = null
    acknowledgedSizeRef.current = null
    inFlightSizeRef.current = null
  }

  // Identity changes are committed only after a successful render. Aborted
  // renders must leave the mounted session's timers and deduplication intact.
  useLayoutEffect(() => {
    const owner = ownerRef.current
    if (owner.sessionId === sessionId) return
    ownerRef.current = { sessionId, lifetime: owner.lifetime + 1 }
    resetResizeState()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sessionId])

  const isCurrent = (lifetime: number, sid: string): boolean => {
    const owner = ownerRef.current
    return owner.lifetime === lifetime && owner.sessionId === sid && !disposedRef.current
  }

  const scheduleRaf = (lifetime: number, sid: string): void => {
    if (rafRef.current != null) {
      cancelAnimationFrame(rafRef.current)
      rafRef.current = null
    }
    const handle = requestAnimationFrame(() => {
      if (!isCurrent(lifetime, sid) || rafRef.current !== handle) return
      rafRef.current = null
      if (!visibleRef.current) return
      syncTerminalSize(lifetime, sid)
    })
    rafRef.current = handle
  }

  // Centralized terminal size synchronization with stateful deduplication & automatic retry
  const syncTerminalSize = (lifetime: number, sid: string): void => {
    if (!isCurrent(lifetime, sid) || !visibleRef.current) return
    const currentTerm = termRef.current
    const currentFit = fitRef.current
    if (!currentTerm || !currentFit) return

    try {
      currentFit.fit()
    } catch {
      return /* container layout not yet measurable */
    }

    const cols = currentTerm.cols
    const rows = currentTerm.rows
    if (!Number.isInteger(cols) || !Number.isInteger(rows) || cols <= 0 || rows <= 0) {
      return
    }

    const target: TerminalSize = { cols, rows }
    desiredSizeRef.current = target

    // If a request for this exact target is already in flight, wait for its completion.
    if (
      inFlightSizeRef.current &&
      inFlightSizeRef.current.cols === cols &&
      inFlightSizeRef.current.rows === rows
    ) {
      return
    }

    // If another resize is currently in flight, let it finish; its finally block will check desiredSizeRef.
    if (inFlightSizeRef.current) {
      return
    }

    // If target size is already acknowledged by remote PTY, skip duplicate IPC call.
    if (
      acknowledgedSizeRef.current &&
      acknowledgedSizeRef.current.cols === cols &&
      acknowledgedSizeRef.current.rows === rows
    ) {
      return
    }

    inFlightSizeRef.current = target
    metricsRef.current.resizeIpcCount++
    publishMetrics(sid, metricsRef.current)
    let dispatched = false
    void Promise.resolve()
      .then(() => {
        if (!isCurrent(lifetime, sid) || !visibleRef.current) return
        dispatched = true
        return window.api.sessions.resize(sid, cols, rows)
      })
      .then(() => {
        // Never acknowledge an operation that was skipped before reaching IPC.
        if (!dispatched || !isCurrent(lifetime, sid) || !visibleRef.current) return
        acknowledgedSizeRef.current = target
        if (retryTimerRef.current != null) {
          window.clearTimeout(retryTimerRef.current)
          retryTimerRef.current = null
        }
      })
      .catch(() => {
        // Keep desiredSizeRef intact on failure; schedule an automatic retry if still visible
        if (!dispatched || !isCurrent(lifetime, sid) || !visibleRef.current) return
        if (retryTimerRef.current == null) {
          const handle = window.setTimeout(() => {
            if (!isCurrent(lifetime, sid) || retryTimerRef.current !== handle) return
            retryTimerRef.current = null
            if (!visibleRef.current) return
            syncTerminalSize(lifetime, sid)
          }, RESIZE_RETRY_DELAY_MS)
          retryTimerRef.current = handle
        }
      })
      .finally(() => {
        if (!isCurrent(lifetime, sid)) return
        if (inFlightSizeRef.current !== target) return
        inFlightSizeRef.current = null
        const latest = desiredSizeRef.current
        if (
          latest &&
          visibleRef.current &&
          (latest.cols !== target.cols || latest.rows !== target.rows)
        ) {
          syncTerminalSize(lifetime, sid)
        }
      })
  }

  const scheduleFit = (immediate = false): void => {
    if (disposedRef.current || !visibleRef.current) return
    const owner = ownerRef.current
    if (sessionId !== owner.sessionId) return
    const { lifetime } = owner
    const sid = owner.sessionId

    if (fitTimerRef.current != null) {
      window.clearTimeout(fitTimerRef.current)
      fitTimerRef.current = null
    }
    if (immediate) {
      scheduleRaf(lifetime, sid)
      return
    }
    if (rafRef.current != null) {
      cancelAnimationFrame(rafRef.current)
      rafRef.current = null
    }
    const handle = window.setTimeout(() => {
      if (!isCurrent(lifetime, sid) || fitTimerRef.current !== handle) return
      fitTimerRef.current = null
      if (!visibleRef.current) return
      scheduleRaf(lifetime, sid)
    }, RESIZE_DEBOUNCE_MS)
    fitTimerRef.current = handle
  }

  const cancelTimers = (): void => {
    clearScheduled()
  }

  const observeContainer = (element: HTMLElement): (() => void) => {
    const owner = ownerRef.current
    if (sessionId !== owner.sessionId) return () => undefined
    const lifetime = owner.lifetime
    const sid = owner.sessionId
    let active = true
    const ro = new ResizeObserver(() => {
      if (!active || !isCurrent(lifetime, sid)) return
      metricsRef.current.resizeObserverCount++
      publishMetrics(sid, metricsRef.current)
      scheduleFit(false)
    })
    ro.observe(element)
    return () => {
      active = false
      ro.disconnect()
    }
  }

  /** Release scheduling state when the owning terminal instance is torn down. */
  const dispose = (): void => {
    const owner = ownerRef.current
    // A stale session's teardown must not invalidate the committed replacement.
    if (owner.sessionId !== sessionId) return
    ownerRef.current = { sessionId, lifetime: owner.lifetime + 1 }
    resetResizeState()
  }

  return { scheduleFit, observeContainer, cancelTimers, dispose }
}
