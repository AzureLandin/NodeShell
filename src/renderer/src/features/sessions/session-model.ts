export type UiSessionStatus = 'connecting' | 'connected' | 'disconnected' | 'error'

export interface UiSession {
  sessionId: string
  hostId: string
  title: string
  status: UiSessionStatus
  errorMessage?: string
  authMethod: 'password' | 'privateKey'
  /** SSH endpoint for connecting / status UI (host name as configured). */
  remoteHost?: string
  remotePort?: number
}

export function isPendingSessionId(sessionId: string): boolean {
  return sessionId.startsWith('pending-')
}

export interface SessionState {
  sessions: UiSession[]
  activeSessionId: string | null
}

export const EMPTY_SESSION_STATE: SessionState = {
  sessions: [],
  activeSessionId: null
}

export type ActiveSessionAction = string | null | ((current: string | null) => string | null)

export function setActiveSession(state: SessionState, action: ActiveSessionAction): SessionState {
  const next = typeof action === 'function' ? action(state.activeSessionId) : action
  return next === state.activeSessionId ? state : { ...state, activeSessionId: next }
}

/** Add a pending tab for a new connect, reusing an existing connecting tab for the host. */
export function beginPendingConnect(
  state: SessionState,
  pending: UiSession
): { state: SessionState; sessionId: string } {
  const existing = state.sessions.find(
    (session) => session.status === 'connecting' && session.hostId === pending.hostId
  )
  if (existing) {
    return { state: setActiveSession(state, existing.sessionId), sessionId: existing.sessionId }
  }
  if (state.sessions.some((session) => session.sessionId === pending.sessionId)) {
    return { state: setActiveSession(state, pending.sessionId), sessionId: pending.sessionId }
  }
  return {
    state: {
      sessions: [...state.sessions, pending],
      activeSessionId: pending.sessionId
    },
    sessionId: pending.sessionId
  }
}

/** Replace one tab in place, moving selection only when that tab was selected. */
export function replaceSession(
  state: SessionState,
  oldSessionId: string,
  next: UiSession
): SessionState {
  let found = false
  const sessions = state.sessions.map((session) => {
    if (session.sessionId !== oldSessionId) return session
    found = true
    return next
  })
  if (!found) return state
  return {
    sessions,
    activeSessionId: state.activeSessionId === oldSessionId ? next.sessionId : state.activeSessionId
  }
}

export function removeSession(state: SessionState, sessionId: string): SessionState {
  const sessions = state.sessions.filter((session) => session.sessionId !== sessionId)
  if (sessions.length === state.sessions.length) return state
  const activeSessionId =
    state.activeSessionId === sessionId
      ? sessions.length > 0
        ? sessions[sessions.length - 1]!.sessionId
        : null
      : state.activeSessionId
  return { sessions, activeSessionId }
}

export function markReconnecting(state: SessionState, sessionId: string): SessionState {
  return {
    ...state,
    sessions: state.sessions.map((session) =>
      session.sessionId === sessionId ? { ...session, status: 'connecting' } : session
    )
  }
}

export function markDisconnected(
  state: SessionState,
  sessionId: string,
  clearError = false
): SessionState {
  return {
    ...state,
    sessions: state.sessions.map((session) =>
      session.sessionId === sessionId
        ? {
            ...session,
            status: 'disconnected',
            ...(clearError ? { errorMessage: undefined } : {})
          }
        : session
    )
  }
}

export function markSessionError(
  state: SessionState,
  sessionId: string,
  errorMessage: string
): SessionState {
  return {
    ...state,
    sessions: state.sessions.map((session) =>
      session.sessionId === sessionId ? { ...session, status: 'error', errorMessage } : session
    )
  }
}

export function abortConnecting(state: SessionState, hostId: string): SessionState {
  const pending = state.sessions.find(
    (session) =>
      session.status === 'connecting' &&
      session.hostId === hostId &&
      isPendingSessionId(session.sessionId)
  )
  if (pending) return removeSession(state, pending.sessionId)
  let changed = false
  const sessions = state.sessions.map((session) => {
    if (session.status !== 'connecting' || session.hostId !== hostId) return session
    changed = true
    return { ...session, status: 'disconnected' as const, errorMessage: undefined }
  })
  return changed ? { ...state, sessions } : state
}
