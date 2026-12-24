import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { parseIpcThrownError } from '../../../../shared/ipc-error'
import type { AgentConfigStatus } from '../../../../shared/types'
import type { SelectGroup } from '../../ui/select'
import { decodePick, encodePick, modelGroups, pickFromStatus, type ModelPick } from './agent-model'
import { scheduleFrame } from './agent-frame'
import { nextEntryId } from './agent-ids'
import type { AgentSessionState } from './use-agent-session'

interface AgentRunOptions {
  activeSessionId: string | null
  activeSessionTitle: string | null
  connected: boolean
  session: AgentSessionState
}

export interface AgentRunState {
  input: string
  inputRef: React.RefObject<HTMLTextAreaElement | null>
  configured: boolean | null
  usable: boolean
  activePick: ModelPick | null
  groups: SelectGroup[]
  modelValue: string | null
  onInputChange: (value: string) => void
  send: () => Promise<void>
  stop: () => void
  clear: () => void
  onModelChange: (value: string) => void
}

/** Prompt input, provider/model resolution and send/stop/clear orchestration. */
export function useAgentRun({
  activeSessionId,
  activeSessionTitle,
  connected,
  session
}: AgentRunOptions): AgentRunState {
  const { t } = useTranslation()
  const {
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
  } = session
  const [input, setInput] = useState('')
  const [configured, setConfigured] = useState<boolean | null>(null)
  const [agentStatus, setAgentStatus] = useState<AgentConfigStatus | null>(null)
  const inputRef = useRef<HTMLTextAreaElement | null>(null)
  // Monotonic status-read ownership: an older mount/error read must not
  // overwrite a status that a newer send preflight already applied.
  const statusSeqRef = useRef(0)

  const refreshStatus = useCallback(async (): Promise<boolean> => {
    const agent = window.api.agent
    const seq = ++statusSeqRef.current
    if (!agent) {
      setConfigured(false)
      setAgentStatus(null)
      return false
    }
    try {
      const status = await agent.status()
      if (seq === statusSeqRef.current) {
        setAgentStatus(status)
        setConfigured(status.configured)
      }
      return status.configured
    } catch {
      if (seq === statusSeqRef.current) {
        setConfigured(false)
        setAgentStatus(null)
      }
      return false
    }
  }, [])

  useEffect(() => {
    void refreshStatus()
    return () => {
      statusSeqRef.current += 1
    }
  }, [refreshStatus])

  const activePick = useMemo(
    () =>
      activeSessionId && agentStatus ? pickFromStatus(agentStatus, picks[activeSessionId]) : null,
    [activeSessionId, agentStatus, picks]
  )
  const groups = agentStatus ? modelGroups(agentStatus) : []

  useEffect(() => {
    if (!activeSessionId || !activePick) return
    syncPick(activeSessionId, activePick)
  }, [activeSessionId, activePick, syncPick])

  const usable = Boolean(activeSessionId && connected)

  const fitInput = useCallback((): void => {
    const el = inputRef.current
    if (!el) return
    el.style.height = 'auto'
    el.style.height = `${Math.min(el.scrollHeight, 120)}px`
  }, [])

  const onInputChange = useCallback(
    (value: string): void => {
      setInput(value)
      fitInput()
    },
    [fitInput]
  )

  const reportError = (sessionId: string, error: unknown): void => {
    append(sessionId, {
      kind: 'notice',
      id: nextEntryId(),
      tone: 'error',
      text: parseIpcThrownError(error).message || t('agent.failed')
    })
  }

  // The composer stays enabled without a key: the status is only re-resolved on
  // a send, so disabling it here would stay stuck after the user adds a key in
  // settings. An unconfigured send is rejected before any request and reported
  // in the transcript.
  const send = async (): Promise<void> => {
    const text = input.trim()
    const agent = window.api.agent
    const sessionId = activeSessionId
    if (!text || !sessionId || !usable || !agent) return
    // Claim the run synchronously, before the first await: a same-tick second
    // click or Enter must not issue another prompt or end the first run.
    const token = beginRun(sessionId)
    if (token === null) return
    setInput('')
    scheduleFrame(fitInput)
    append(sessionId, { kind: 'user', id: nextEntryId(), text })
    try {
      // Re-read providers on send so a key added in settings applies without
      // remounting the panel.
      const statusSeq = ++statusSeqRef.current
      const status = await agent.status()
      if (!isCurrentRun(sessionId, token)) return
      if (statusSeq === statusSeqRef.current) {
        setAgentStatus(status)
        setConfigured(status.configured)
      }
      const pick = pickFromStatus(status, picks[sessionId] ?? activePick ?? undefined)
      if (!pick) {
        finishRun(sessionId, token)
        append(sessionId, {
          kind: 'notice',
          id: nextEntryId(),
          tone: 'error',
          text: t('agent.notConfigured')
        })
        return
      }
      setPick(sessionId, pick)
      markRunSent(sessionId, token)
      await agent.prompt(sessionId, activeSessionTitle ?? '', text, pick.providerId, pick.model)
    } catch (e) {
      // A rejection can belong to a run that already ended (or to a newer one):
      // only the owning token may clear flags or report the failure.
      if (!isCurrentRun(sessionId, token)) return
      finishRun(sessionId, token)
      // A rejection can mean the key was cleared elsewhere, so the configured
      // hint is re-resolved instead of showing a stale composer.
      const parsed = parseIpcThrownError(e)
      const stillConfigured = await refreshStatus()
      // Clear/close or a newer run while status was refreshing owns the
      // transcript; the old failure must not land in it.
      if (!isLatestAttempt(sessionId, token)) return
      append(sessionId, {
        kind: 'notice',
        id: nextEntryId(),
        tone: 'error',
        text: stillConfigured ? parsed.message || t('agent.failed') : t('agent.notConfigured')
      })
    }
  }

  const stop = (): void => {
    const sessionId = activeSessionId
    if (!sessionId) return
    const token = runToken(sessionId)
    // Stop during preflight has no backend request to abort: invalidate the
    // pending token synchronously and restore the composer right away.
    if (token !== undefined && !isRunSent(sessionId, token)) {
      finishRun(sessionId, token)
      return
    }
    // Stop is optimistic. If the backend is already gone, abort may reject —
    // the UI must not stay stuck showing "working" after the user stops it.
    void Promise.resolve(window.api.agent?.abort(sessionId)).catch(() => {
      if (token !== undefined) finishRun(sessionId, token)
    })
  }

  const clear = (): void => {
    const sessionId = activeSessionId
    if (!sessionId) return
    clearSession(sessionId)
    const agent = window.api.agent
    if (!agent) return
    void Promise.resolve(agent.clear(sessionId)).catch((e) => reportError(sessionId, e))
  }

  const onModelChange = (value: string): void => {
    const pick = decodePick(value)
    if (!pick || !activeSessionId) return
    setPick(activeSessionId, pick)
    const agent = window.api.agent
    if (!agent) return
    void Promise.resolve(agent.setDefaultModel(pick.providerId, pick.model)).catch((e) =>
      reportError(activeSessionId, e)
    )
  }

  return {
    input,
    inputRef,
    configured,
    usable,
    activePick,
    groups,
    modelValue: activePick ? encodePick(activePick) : null,
    onInputChange,
    send,
    stop,
    clear,
    onModelChange
  }
}
