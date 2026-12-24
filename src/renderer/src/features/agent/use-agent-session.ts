import { useCallback, useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { AgentToolEvent } from '../../../../shared/types'
import { scheduleFrame, type FrameHandle } from './agent-frame'
import { nextEntryId, nextRunToken } from './agent-ids'
import {
  appendDelta,
  appendEntry,
  clearTranscript,
  removeSession,
  upsertToolEntry,
  type AgentEntry,
  type Transcripts
} from './agent-transcript'
import type { ModelPick } from './agent-model'

type RunFlags = Record<string, boolean>
type ModelPicks = Record<string, ModelPick>
type RunState = { token?: number; runGen: number; sent: boolean }

// Session ids are unique, so a bounded history is enough to reject late work
// for recently closed sessions without retaining them for the panel lifetime.
const MAX_CLOSED_SESSIONS = 100

export interface AgentSessionState {
  transcripts: Transcripts
  running: RunFlags
  picks: ModelPicks
  append: (sessionId: string, entry: AgentEntry) => void
  beginRun: (sessionId: string) => number | null
  isCurrentRun: (sessionId: string, token: number) => boolean
  isLatestAttempt: (sessionId: string, token: number) => boolean
  finishRun: (sessionId: string, token?: number) => void
  runToken: (sessionId: string) => number | undefined
  markRunSent: (sessionId: string, token: number) => void
  isRunSent: (sessionId: string, token: number) => boolean
  clearSession: (sessionId: string) => void
  setPick: (sessionId: string, pick: ModelPick) => void
  syncPick: (sessionId: string, pick: ModelPick) => void
}

/**
 * Session-scoped transcript, run-guard and model-pick lifecycle: event
 * subscriptions, batched streamed deltas and cleanup when a session closes.
 */
export function useAgentSession(): AgentSessionState {
  const { t } = useTranslation()
  const [transcripts, setTranscripts] = useState<Transcripts>({})
  const [running, setRunning] = useState<RunFlags>({})
  const [picks, setPicks] = useState<ModelPicks>({})
  const genRef = useRef<Record<string, number>>({})
  // Synchronous per-session run identity and preflight/sent phase: React state
  // lags a same-tick click/Enter, so this is the authority on in-flight runs.
  const runRef = useRef<Record<string, RunState>>({})
  // Keeps the last started token after finishRun so a rejected send can tell
  // whether clear/close or a newer run superseded it while it awaited status.
  const attemptRef = useRef<Record<string, number>>({})
  const closedRef = useRef<Set<string>>(new Set())
  // Streamed text work is coalesced to one frame per session.
  const pendingDeltaRef = useRef<Record<string, string>>({})
  const deltaFrameRef = useRef<Record<string, FrameHandle | undefined>>({})

  const eventLive = useCallback((sessionId: string): boolean => {
    if (closedRef.current.has(sessionId)) return false
    const gen = genRef.current[sessionId] ?? 0
    const runGen = runRef.current[sessionId]?.runGen
    if (runGen === undefined) return gen === 0
    return runGen === gen
  }, [])

  const isCurrentRun = useCallback(
    (sessionId: string, token: number): boolean => runRef.current[sessionId]?.token === token,
    []
  )

  const isLatestAttempt = useCallback(
    (sessionId: string, token: number): boolean =>
      attemptRef.current[sessionId] === token && !closedRef.current.has(sessionId),
    []
  )

  /** End a run only for its owning token; a stale rejection must not clobber a newer run. */
  const finishRun = useCallback(
    (sessionId: string, token?: number): void => {
      if (token !== undefined && !isCurrentRun(sessionId, token)) return
      const run = runRef.current[sessionId]
      if (run) {
        delete run.token
        run.sent = false
      }
      setRunning((prev) => {
        if (!prev[sessionId]) return prev
        const next = { ...prev }
        delete next[sessionId]
        return next
      })
    },
    [isCurrentRun]
  )

  const cancelDeltaFlush = useCallback((sessionId: string): void => {
    deltaFrameRef.current[sessionId]?.cancel()
    delete deltaFrameRef.current[sessionId]
  }, [])

  /** Apply all buffered deltas for a session in one transcript update. */
  const flushDeltas = useCallback(
    (sessionId: string): void => {
      cancelDeltaFlush(sessionId)
      const pending = pendingDeltaRef.current[sessionId]
      if (pending === undefined) return
      delete pendingDeltaRef.current[sessionId]
      if (!eventLive(sessionId)) return
      setTranscripts((prev) => {
        if (!eventLive(sessionId)) return prev
        return appendDelta(prev, sessionId, pending, nextEntryId)
      })
    },
    [cancelDeltaFlush, eventLive]
  )

  const append = useCallback((sessionId: string, entry: AgentEntry): void => {
    if (closedRef.current.has(sessionId)) return
    setTranscripts((prev) => appendEntry(prev, sessionId, entry))
  }, [])

  const beginRun = useCallback((sessionId: string): number | null => {
    if (closedRef.current.has(sessionId) || runRef.current[sessionId]?.token !== undefined) {
      return null
    }
    const token = nextRunToken()
    runRef.current[sessionId] = {
      token,
      runGen: genRef.current[sessionId] ?? 0,
      sent: false
    }
    attemptRef.current[sessionId] = token
    setRunning((prev) => ({ ...prev, [sessionId]: true }))
    return token
  }, [])

  const runToken = useCallback(
    (sessionId: string): number | undefined => runRef.current[sessionId]?.token,
    []
  )

  const markRunSent = useCallback((sessionId: string, token: number): void => {
    const run = runRef.current[sessionId]
    if (run?.token === token) run.sent = true
  }, [])

  const isRunSent = useCallback((sessionId: string, token: number): boolean => {
    const run = runRef.current[sessionId]
    return run?.token === token && run.sent
  }, [])

  const clearSession = useCallback(
    (sessionId: string): void => {
      genRef.current[sessionId] = (genRef.current[sessionId] ?? 0) + 1
      delete runRef.current[sessionId]
      delete attemptRef.current[sessionId]
      cancelDeltaFlush(sessionId)
      delete pendingDeltaRef.current[sessionId]
      setTranscripts((prev) => clearTranscript(prev, sessionId))
      setRunning((prev) => ({ ...prev, [sessionId]: false }))
    },
    [cancelDeltaFlush]
  )

  const setPick = useCallback((sessionId: string, pick: ModelPick): void => {
    setPicks((prev) => ({ ...prev, [sessionId]: pick }))
  }, [])

  const syncPick = useCallback((sessionId: string, pick: ModelPick): void => {
    setPicks((prev) => {
      const current = prev[sessionId]
      if (current?.providerId === pick.providerId && current.model === pick.model) {
        return prev
      }
      return { ...prev, [sessionId]: pick }
    })
  }, [])

  useEffect(() => {
    const agent = window.api.agent
    if (!agent) return
    // Buffer high-frequency chunks and commit one transcript update per frame.
    // A text fragment extends the assistant entry still being written; a tool
    // card closes it, so the next fragment starts a new one.
    const offDelta = agent.onDelta(({ sessionId, delta }) => {
      if (!eventLive(sessionId)) return
      pendingDeltaRef.current[sessionId] = (pendingDeltaRef.current[sessionId] ?? '') + delta
      if (deltaFrameRef.current[sessionId]) return
      deltaFrameRef.current[sessionId] = scheduleFrame(() => {
        delete deltaFrameRef.current[sessionId]
        flushDeltas(sessionId)
      })
    })
    const offTool = agent.onTool((event: AgentToolEvent) => {
      if (!eventLive(event.sessionId)) return
      // A tool card closes the assistant entry being streamed, so commit any
      // buffered text before inserting it; later deltas start a new entry.
      flushDeltas(event.sessionId)
      const fallbackId = event.callId ? '' : nextEntryId()
      setTranscripts((prev) => {
        if (!eventLive(event.sessionId)) return prev
        return upsertToolEntry(prev, event.sessionId, event, fallbackId)
      })
    })
    const offError = agent.onError(({ sessionId, error }) => {
      if (!eventLive(sessionId)) return
      // Nothing streamed may stay buffered past the end of a run.
      flushDeltas(sessionId)
      append(sessionId, {
        kind: 'notice',
        id: nextEntryId(),
        tone: 'error',
        text: error.message || t('agent.failed')
      })
    })
    const offDone = agent.onDone(({ sessionId, aborted }) => {
      if (!eventLive(sessionId)) return
      flushDeltas(sessionId)
      finishRun(sessionId)
      if (aborted) {
        append(sessionId, {
          kind: 'notice',
          id: nextEntryId(),
          tone: 'muted',
          text: t('agent.aborted')
        })
      }
    })
    return () => {
      offDelta()
      offTool()
      offError()
      offDone()
    }
  }, [append, eventLive, finishRun, flushDeltas, t])

  // Closed sessions never come back: drop their local UI state instead of
  // accumulating transcripts/picks/generations for the lifetime of the panel.
  useEffect(() => {
    const sessions = window.api.sessions
    if (!sessions?.onClosed) return
    return sessions.onClosed(({ sessionId }) => {
      const closed = closedRef.current
      closed.delete(sessionId)
      closed.add(sessionId)
      if (closed.size > MAX_CLOSED_SESSIONS) {
        const oldest = closed.values().next().value
        if (oldest !== undefined) closed.delete(oldest)
      }
      cancelDeltaFlush(sessionId)
      delete pendingDeltaRef.current[sessionId]
      delete runRef.current[sessionId]
      delete attemptRef.current[sessionId]
      delete genRef.current[sessionId]
      setTranscripts((prev) => removeSession(prev, sessionId))
      setRunning((prev) => removeSession(prev, sessionId))
      setPicks((prev) => removeSession(prev, sessionId))
    })
  }, [cancelDeltaFlush])

  useEffect(
    () => () => {
      for (const sessionId of Object.keys(pendingDeltaRef.current)) {
        cancelDeltaFlush(sessionId)
      }
      // Invalidate pending preflight sends so a late status result cannot
      // reach the backend after the panel is gone.
      runRef.current = {}
      attemptRef.current = {}
      genRef.current = {}
      closedRef.current.clear()
    },
    [cancelDeltaFlush]
  )

  return {
    transcripts,
    running,
    picks,
    append,
    beginRun,
    isCurrentRun,
    isLatestAttempt,
    finishRun,
    runToken,
    markRunSent,
    isRunSent,
    clearSession,
    setPick,
    syncPick
  }
}
