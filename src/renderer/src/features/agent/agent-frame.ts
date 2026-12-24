/** One coalesced frame callback, with an idempotent cancel. */
export interface FrameHandle {
  cancel: () => void
}

/**
 * Prefer RAF for event/stream coalescing. jsdom (and some test timers) may not
 * expose it, so fall back to a macrotask rather than applying every delta
 * synchronously — callers still flush on completion, so nothing is lost.
 */
export function scheduleFrame(run: () => void): FrameHandle {
  let cancelled = false
  if (typeof window !== 'undefined' && typeof window.requestAnimationFrame === 'function') {
    const id = window.requestAnimationFrame(() => {
      if (!cancelled) run()
    })
    return {
      cancel: () => {
        cancelled = true
        window.cancelAnimationFrame(id)
      }
    }
  }
  const id = setTimeout(run, 0)
  return {
    cancel: () => {
      cancelled = true
      clearTimeout(id)
    }
  }
}
