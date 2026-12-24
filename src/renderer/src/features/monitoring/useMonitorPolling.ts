import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { MonitorSnapshot } from '../../../../shared/types'
import { useSessionLifetime } from '../../ui/use-session-lifetime'
import { monitorCommandsFor } from './monitorCommands'

export interface MonitorNetSample {
  rx: number
  tx: number
}

export interface MonitorPollingState {
  snapshot: MonitorSnapshot | null
  error: string | null
  netHistory: MonitorNetSample[]
}

interface MonitorPollingOptions {
  activeSessionId: string | null
  activeSessionTitle: string | null
  connected: boolean
}

const ACTIVE_DEBOUNCE_MS = 400
const NET_HISTORY = 36

/**
 * Owns the sidebar monitor activation lifecycle: debounced backend polling,
 * snapshot/error state and bounded network history. The per-api command
 * coordinator serializes activation and cleanup across remounts.
 */
export function useMonitorPolling({
  activeSessionId,
  activeSessionTitle,
  connected
}: MonitorPollingOptions): MonitorPollingState {
  const { t } = useTranslation()
  const [snapshot, setSnapshot] = useState<MonitorSnapshot | null>(null)
  const [eventError, setEventError] = useState<string | null>(null)
  const [commandError, setCommandError] = useState<string | null>(null)
  const [netHistory, setNetHistory] = useState<MonitorNetSample[]>([])

  const { isCurrent, currentGeneration } = useSessionLifetime(activeSessionId, connected)
  const mountedRef = useRef(false)
  const activationSeqRef = useRef(0)
  const tRef = useRef(t)

  useEffect(() => {
    tRef.current = t
  }, [t])

  // View state belongs to the current session/connection identity. Reset in a
  // layout effect so the previous host's snapshot, error and history disappear
  // before paint when switching or disconnecting.
  useLayoutEffect(() => {
    mountedRef.current = true
    setSnapshot(null)
    setEventError(null)
    setCommandError(null)
    setNetHistory([])
    return () => {
      mountedRef.current = false
    }
  }, [activeSessionId, connected])

  useEffect(() => {
    const monitor = window.api.monitor
    if (!monitor) return
    const generation = currentGeneration()
    return monitor.onUpdate((event) => {
      if (!activeSessionId || !connected) return
      if (!isCurrent(activeSessionId, generation)) return
      if (event.sessionId !== activeSessionId) return

      setSnapshot(event.snapshot)
      setEventError(event.error ?? null)
      setCommandError(null)
      if (!event.snapshot) {
        setNetHistory([])
        return
      }
      const { netRxBps, netTxBps } = event.snapshot
      if (
        netRxBps !== null &&
        netTxBps !== null &&
        Number.isFinite(netRxBps) &&
        Number.isFinite(netTxBps)
      ) {
        setNetHistory((prev) => {
          const next = [...prev, { rx: netRxBps, tx: netTxBps }]
          return next.length > NET_HISTORY ? next.slice(-NET_HISTORY) : next
        })
      }
    })
  }, [activeSessionId, connected, currentGeneration, isCurrent])

  useEffect(() => {
    const monitor = window.api.monitor
    if (!monitor) return
    const commands = monitorCommandsFor(monitor)
    const attempt = ++activationSeqRef.current
    const generation = currentGeneration()

    if (activeSessionId && connected) {
      const sessionId = activeSessionId
      const title = activeSessionTitle ?? ''
      const isCurrentActivation = (): boolean =>
        mountedRef.current &&
        activationSeqRef.current === attempt &&
        isCurrent(sessionId, generation)

      const timer = window.setTimeout(() => {
        if (!isCurrentActivation()) return
        commands.submit({
          sessionId,
          title,
          onSuccess: () => {
            if (isCurrentActivation()) setCommandError(null)
          },
          onError: () => {
            if (isCurrentActivation()) setCommandError(tRef.current('monitor.unavailable'))
          }
        })
      }, ACTIVE_DEBOUNCE_MS)
      return () => {
        window.clearTimeout(timer)
        if (activationSeqRef.current === attempt) activationSeqRef.current += 1
        commands.submit({ sessionId: null })
      }
    }

    commands.submit({ sessionId: null })
    return () => {
      if (activationSeqRef.current === attempt) activationSeqRef.current += 1
    }
  }, [activeSessionId, activeSessionTitle, connected, currentGeneration, isCurrent])

  return {
    snapshot,
    error: commandError ?? eventError,
    netHistory
  }
}
