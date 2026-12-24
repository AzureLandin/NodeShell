import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type Dispatch,
  type SetStateAction
} from 'react'
import { parseIpcThrownError } from '../../../../shared/ipc-error'
import type { ConnectOptions, HostConfig } from '../../../../shared/types'
import {
  abortConnecting,
  beginPendingConnect,
  EMPTY_SESSION_STATE,
  isPendingSessionId,
  markDisconnected,
  markReconnecting,
  markSessionError,
  removeSession,
  replaceSession,
  setActiveSession,
  type SessionState,
  type UiSession,
  type UiSessionStatus
} from './session-model'

export { isPendingSessionId }
export type { UiSession, UiSessionStatus }

export class ConnectError extends Error {
  constructor(
    public code: string,
    message: string
  ) {
    super(message)
    this.name = 'ConnectError'
  }
}

/** Internal signal that a connect/reconnect result no longer owns a UI tab. */
export class SessionAttemptInvalidated extends Error {
  constructor() {
    super('Session attempt is no longer active')
    this.name = 'SessionAttemptInvalidated'
  }
}

/** Bound background output while a tab's TerminalView is unmounted. */
const OUTPUT_RING_MAX = 96 * 1024

async function invokeConnect(
  hostId: string,
  options?: ConnectOptions
): Promise<{ sessionId: string }> {
  try {
    return await window.api.sessions.connect(hostId, options)
  } catch (e) {
    const { code, message } = parseIpcThrownError(e)
    if (code) throw new ConnectError(code, message)
    throw new Error(message)
  }
}

function appendRing(prev: string, data: string, max: number): string {
  const next = prev.length === 0 ? data : prev + data
  if (next.length <= max) return next
  return next.slice(next.length - max)
}

function releaseLateSession(sessionId: string): void {
  void (async () => {
    try {
      await window.api.sessions.disconnect(sessionId)
    } catch {
      /* late session may already be gone */
    }
  })()
}

interface SessionAttempt {
  targetId: string
  hostId: string
  invalidated: boolean
}

export function useSessions(onError: (message: string) => void): {
  sessions: UiSession[]
  activeSessionId: string | null
  setActiveSessionId: Dispatch<SetStateAction<string | null>>
  connect: (host: HostConfig, options?: ConnectOptions) => Promise<string>
  disconnect: (sessionId: string) => Promise<void>
  abortConnectingUi: (hostId: string) => void
  reconnect: (session: UiSession, host: HostConfig, options?: ConnectOptions) => Promise<void>
  registerDataListener: (sessionId: string, cb: (data: string) => void) => () => void
  isSessionActive: (sessionId: string, status?: UiSessionStatus) => boolean
  hasConnectingSession: (hostId: string) => boolean
} {
  const [state, setState] = useState<SessionState>(EMPTY_SESSION_STATE)
  const { sessions, activeSessionId } = state
  // Presentation belongs to the application. Keep subscriptions stable while
  // their error reporter follows the current language and notification scope.
  const onErrorRef = useRef(onError)
  onErrorRef.current = onError
  const dataListenersRef = useRef(new Map<string, (data: string) => void>())
  const outputRingsRef = useRef(new Map<string, string>())
  // Synchronous mirror of session state so ownership checks and follow-up
  // commands never depend on a delayed React render.
  const stateRef = useRef<SessionState>(EMPTY_SESSION_STATE)
  const updateState = useCallback((updater: (prev: SessionState) => SessionState): void => {
    const prev = stateRef.current
    const next = updater(prev)
    if (next === prev) return
    stateRef.current = next
    setState(next)
  }, [])
  const isSessionActive = useCallback(
    (sessionId: string, status?: UiSessionStatus): boolean =>
      stateRef.current.sessions.some(
        (session) =>
          session.sessionId === sessionId && (status === undefined || session.status === status)
      ),
    []
  )
  const hasConnectingSession = useCallback(
    (hostId: string): boolean =>
      stateRef.current.sessions.some(
        (session) => session.status === 'connecting' && session.hostId === hostId
      ),
    []
  )
  // Synchronous guard so a double click (or any re-entrant close) can only
  // issue one backend command and one removal for a given session.
  const closingIdsRef = useRef<Set<string>>(new Set())
  // Each backend connect/reconnect is owned by one UI attempt until it settles;
  // close/abort/disposal invalidates that ownership synchronously.
  const attemptsRef = useRef<Set<SessionAttempt>>(new Set())
  const disposedRef = useRef(false)

  const registerAttempt = useCallback((targetId: string, hostId: string): SessionAttempt => {
    const attempt: SessionAttempt = { targetId, hostId, invalidated: false }
    attemptsRef.current.add(attempt)
    return attempt
  }, [])
  const finishAttempt = useCallback((attempt: SessionAttempt): void => {
    attemptsRef.current.delete(attempt)
  }, [])
  const invalidateAttempts = useCallback(
    (predicate: (attempt: SessionAttempt) => boolean): void => {
      for (const attempt of attemptsRef.current) {
        if (predicate(attempt)) attempt.invalidated = true
      }
    },
    []
  )

  useLayoutEffect(() => {
    disposedRef.current = false
    const attempts = attemptsRef.current
    return () => {
      disposedRef.current = true
      for (const attempt of attempts) attempt.invalidated = true
    }
  }, [])

  const setActiveSessionId = useCallback<Dispatch<SetStateAction<string | null>>>(
    (action) => {
      updateState((prev) => setActiveSession(prev, action))
    },
    [updateState]
  )

  useEffect(() => {
    const offData = window.api.sessions.onData(({ sessionId, data }) => {
      const listener = dataListenersRef.current.get(sessionId)
      if (listener) {
        listener(data)
        return
      }
      // Inactive / unmounted terminal — keep a bounded ring for replay on remount.
      const prev = outputRingsRef.current.get(sessionId) ?? ''
      outputRingsRef.current.set(sessionId, appendRing(prev, data, OUTPUT_RING_MAX))
    })
    const offClosed = window.api.sessions.onClosed(({ sessionId }) => {
      outputRingsRef.current.delete(sessionId)
      updateState((prev) => markDisconnected(prev, sessionId))
    })
    const offError = window.api.sessions.onError(({ sessionId, error }) => {
      // A backend error can arrive after the tab has been removed (e.g. the
      // user closed it while the transport was failing). Ignore those ghosts.
      if (!stateRef.current.sessions.some((s) => s.sessionId === sessionId)) return
      updateState((prev) => markSessionError(prev, sessionId, error.message))
      onErrorRef.current(error.message)
    })
    return () => {
      offData()
      offClosed()
      offError()
    }
  }, [updateState])

  const registerDataListener = useCallback(
    (sessionId: string, cb: (data: string) => void): (() => void) => {
      const buffered = outputRingsRef.current.get(sessionId)
      if (buffered) {
        outputRingsRef.current.delete(sessionId)
        cb(buffered)
      }
      dataListenersRef.current.set(sessionId, cb)
      return () => {
        dataListenersRef.current.delete(sessionId)
      }
    },
    []
  )

  const connect = useCallback(
    async (host: HostConfig, options?: ConnectOptions): Promise<string> => {
      if (disposedRef.current) throw new SessionAttemptInvalidated()
      // Resolve the pending id from the latest sessions snapshot — never from a
      // setState updater side effect (batched updates can run the updater later).
      const existing = stateRef.current.sessions.find(
        (s) => s.status === 'connecting' && s.hostId === host.id
      )
      const pendingId = existing?.sessionId ?? `pending-${crypto.randomUUID()}`
      const pending: UiSession = {
        sessionId: pendingId,
        hostId: host.id,
        title: host.name,
        status: 'connecting',
        authMethod: host.authMethod,
        remoteHost: host.host,
        remotePort: host.port
      }
      const attempt = registerAttempt(pendingId, host.id)
      updateState((prev) => beginPendingConnect(prev, pending).state)

      let result: { sessionId: string }
      try {
        result = await invokeConnect(host.id, options)
      } catch (e) {
        finishAttempt(attempt)
        if (attempt.invalidated) throw new SessionAttemptInvalidated()
        // Keep the pending tab during host-key confirm so the user stays on the
        // terminal view; App.abortConnectingUi cleans up if they decline.
        if (
          e instanceof ConnectError &&
          (e.code === 'HOST_KEY_CHANGED' || e.code === 'HOST_KEY_UNKNOWN')
        ) {
          throw e
        }
        updateState((prev) => removeSession(prev, pendingId))
        throw e
      }
      finishAttempt(attempt)
      if (attempt.invalidated) {
        releaseLateSession(result.sessionId)
        throw new SessionAttemptInvalidated()
      }
      updateState((prev) =>
        replaceSession(prev, pendingId, {
          sessionId: result.sessionId,
          hostId: host.id,
          title: host.name,
          status: 'connected',
          authMethod: host.authMethod,
          remoteHost: host.host,
          remotePort: host.port
        })
      )
      return result.sessionId
    },
    [finishAttempt, registerAttempt, updateState]
  )

  /** Remove a pending connect tab, or restore a reconnecting tab to disconnected. */
  const abortConnectingUi = useCallback(
    (hostId: string): void => {
      invalidateAttempts((attempt) => attempt.hostId === hostId)
      updateState((prev) => abortConnecting(prev, hostId))
    },
    [invalidateAttempts, updateState]
  )

  const disconnect = useCallback(
    async (sessionId: string): Promise<void> => {
      if (closingIdsRef.current.has(sessionId)) return
      closingIdsRef.current.add(sessionId)
      // Invalidate before awaiting IPC so a late backend result can never
      // resurrect the closing tab or steal selection.
      invalidateAttempts((attempt) => attempt.targetId === sessionId)
      updateState((prev) => removeSession(prev, sessionId))
      try {
        if (isPendingSessionId(sessionId)) {
          try {
            await window.api.sessions.cancelConnect()
          } catch {
            /* ignore */
          }
        } else {
          try {
            await window.api.sessions.disconnect(sessionId)
          } catch {
            /* session may already be gone */
          }
        }
        outputRingsRef.current.delete(sessionId)
        dataListenersRef.current.delete(sessionId)
      } finally {
        closingIdsRef.current.delete(sessionId)
      }
    },
    [invalidateAttempts, updateState]
  )

  const reconnect = useCallback(
    async (session: UiSession, host: HostConfig, options?: ConnectOptions): Promise<void> => {
      if (disposedRef.current) throw new SessionAttemptInvalidated()
      const oldId = session.sessionId
      if (!isSessionActive(oldId)) {
        throw new SessionAttemptInvalidated()
      }
      const attempt = registerAttempt(oldId, host.id)
      // Connect first, then swap — keeps the old session alive if the new connect fails.
      updateState((prev) => markReconnecting(prev, oldId))
      let result: { sessionId: string }
      try {
        result = await invokeConnect(host.id, options)
      } catch (e) {
        finishAttempt(attempt)
        if (attempt.invalidated) throw new SessionAttemptInvalidated()
        const { code, message } =
          e instanceof ConnectError ? { code: e.code, message: e.message } : parseIpcThrownError(e)
        if (code === 'HOST_KEY_CHANGED' || code === 'HOST_KEY_UNKNOWN') {
          // Leave status as connecting for the confirm dialog; App restores on decline.
          throw new ConnectError(code, message)
        }
        if (code) {
          updateState((prev) => markDisconnected(prev, oldId, true))
          throw new ConnectError(code, message)
        }
        onErrorRef.current(message)
        updateState((prev) => markSessionError(prev, oldId, message))
        return
      }
      finishAttempt(attempt)
      const { sessionId } = result
      if (attempt.invalidated) {
        if (sessionId !== oldId) releaseLateSession(sessionId)
        throw new SessionAttemptInvalidated()
      }
      outputRingsRef.current.delete(oldId)
      updateState((prev) =>
        replaceSession(prev, oldId, {
          sessionId,
          hostId: host.id,
          title: host.name,
          status: 'connected',
          authMethod: host.authMethod,
          remoteHost: host.host,
          remotePort: host.port
        })
      )
      try {
        await window.api.sessions.disconnect(oldId)
      } catch {
        /* old session may already be gone */
      }
      dataListenersRef.current.delete(oldId)
    },
    [finishAttempt, isSessionActive, registerAttempt, updateState]
  )

  return {
    sessions,
    activeSessionId,
    setActiveSessionId,
    connect,
    disconnect,
    abortConnectingUi,
    reconnect,
    registerDataListener,
    isSessionActive,
    hasConnectingSession
  }
}
