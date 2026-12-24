import { useCallback, useLayoutEffect, useRef } from 'react'

/**
 * Generation guard for IPC work owned by a session activation.
 *
 * Call `currentGeneration()` before an await and pass it to `isCurrent(id, gen)`
 * afterwards: switching sessions, disconnecting, or unmounting invalidates the
 * captured generation so late results cannot update the new activation.
 */
export interface SessionLifetime {
  /** Stable across renders; true only for the active owner/generation pair. */
  isCurrent: (sessionId: string, generation: number) => boolean
  /** Generation of the current activation; capture before asynchronous work. */
  currentGeneration: () => number
  /** Start a new generation, invalidating all work captured under the old one. */
  nextGeneration: () => number
  /** Invalidate the current generation (used when an owner is disposed). */
  dispose: () => void
}

/**
 * Tracks the lifetime of `sessionId` while `active` is true. The generation is
 * bumped on every activation change and again on cleanup, mirroring the layout
 * effect that resets a panel's view state.
 */
export function useSessionLifetime(sessionId: string | null, active = true): SessionLifetime {
  const generation = useRef(0)
  const owner = useRef<string | null>(null)

  const nextGeneration = useCallback((): number => {
    generation.current += 1
    return generation.current
  }, [])

  const dispose = useCallback((): void => {
    generation.current += 1
    owner.current = null
  }, [])

  const currentGeneration = useCallback((): number => generation.current, [])

  const isCurrent = useCallback(
    (id: string, captured: number): boolean =>
      owner.current === id && generation.current === captured,
    []
  )

  useLayoutEffect(() => {
    generation.current += 1
    owner.current = active ? sessionId : null
    return () => {
      generation.current += 1
      owner.current = null
    }
  }, [sessionId, active])

  return { isCurrent, currentGeneration, nextGeneration, dispose }
}
