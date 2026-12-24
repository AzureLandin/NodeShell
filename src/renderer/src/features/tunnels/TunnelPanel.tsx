import styles from './tunnels.module.css'
import { bindStyles } from '../../ui/class-names'
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import {
  faArrowsRotate,
  faNetworkWired,
  faRightLeft,
  faSpinner,
  faTriangleExclamation
} from '@fortawesome/free-solid-svg-icons'
import { parseIpcThrownError } from '../../../../shared/ipc-error'
import type { Tunnel, TunnelListener } from '../../../../shared/types'
import { useSessionLifetime } from '../../ui/use-session-lifetime'
import { TunnelListenerRow } from './TunnelListenerRow'

const classes = bindStyles(styles)

interface TunnelPanelProps {
  activeSessionId: string | null
  connected: boolean
}

function listenerKey(bind: string, port: number): string {
  return `${bind}\0${port}`
}

function findTunnel(tunnels: Tunnel[], bind: string, port: number): Tunnel | undefined {
  return tunnels.find((t) => t.remoteAddr === bind && t.remotePort === port)
}

/**
 * Discover remote TCP listeners and open SSH local forwards onto 127.0.0.1.
 */
export function TunnelPanel({ activeSessionId, connected }: TunnelPanelProps): React.JSX.Element {
  const { t } = useTranslation()
  const [listeners, setListeners] = useState<TunnelListener[]>([])
  const [tunnels, setTunnels] = useState<Tunnel[]>([])
  const [selected, setSelected] = useState<Set<string>>(new Set())
  const [loading, setLoading] = useState(false)
  const [busyKey, setBusyKey] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [copiedKey, setCopiedKey] = useState<string | null>(null)
  const { isCurrent, currentGeneration } = useSessionLifetime(activeSessionId, connected)
  const readRevision = useRef(0)
  const commandPending = useRef(false)
  const copyTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // `refresh` is the auto-refresh effect's callback. Keep the translator in a
  // ref so a language switch only re-renders labels, not re-runs remote scans.
  const tRef = useRef(t)
  tRef.current = t

  useLayoutEffect(() => {
    commandPending.current = false
    setListeners([])
    setTunnels([])
    setSelected(new Set())
    setLoading(false)
    setBusyKey(null)
    setError(null)
    setCopiedKey(null)
    return () => {
      readRevision.current += 1
      if (copyTimer.current !== null) clearTimeout(copyTimer.current)
    }
  }, [activeSessionId, connected])

  const usable = Boolean(activeSessionId && connected)

  const refresh = useCallback(async (): Promise<void> => {
    const generation = currentGeneration()
    if (
      !activeSessionId ||
      !connected ||
      !isCurrent(activeSessionId, generation) ||
      commandPending.current
    ) {
      return
    }
    const revision = ++readRevision.current
    setLoading(true)
    setError(null)
    try {
      const [found, live] = await Promise.all([
        window.api.tunnels.discover(activeSessionId),
        window.api.tunnels.list(activeSessionId)
      ])
      if (!isCurrent(activeSessionId, generation) || revision !== readRevision.current) return
      setListeners(found)
      setTunnels(live)
      setSelected((prev) => {
        const next = new Set<string>()
        for (const l of found) {
          const key = listenerKey(l.bind, l.port)
          if (prev.has(key)) next.add(key)
        }
        return next
      })
    } catch (e) {
      if (!isCurrent(activeSessionId, generation) || revision !== readRevision.current) return
      setListeners([])
      setError(parseIpcThrownError(e).message || tRef.current('tunnels.unavailable'))
    } finally {
      if (isCurrent(activeSessionId, generation) && revision === readRevision.current)
        setLoading(false)
    }
  }, [activeSessionId, connected, isCurrent, currentGeneration])

  useEffect(() => {
    void refresh()
  }, [refresh])

  const toggle = (key: string): void => {
    setSelected((prev) => {
      const next = new Set(prev)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }

  const forward = async (targets: TunnelListener[]): Promise<void> => {
    const generation = currentGeneration()
    if (!activeSessionId || !isCurrent(activeSessionId, generation) || commandPending.current)
      return
    commandPending.current = true
    readRevision.current += 1
    setLoading(false)
    setError(null)
    try {
      for (const { bind, port } of targets) {
        if (!isCurrent(activeSessionId, generation)) return
        setBusyKey(listenerKey(bind, port))
        try {
          const tun = await window.api.tunnels.start(activeSessionId, bind, port)
          if (!isCurrent(activeSessionId, generation)) return
          setTunnels((prev) => [...prev.filter((item) => item.id !== tun.id), tun])
        } catch (e) {
          if (!isCurrent(activeSessionId, generation)) return
          setError(parseIpcThrownError(e).message || t('tunnels.forwardFailed'))
        }
      }
    } finally {
      if (isCurrent(activeSessionId, generation)) {
        commandPending.current = false
        setBusyKey(null)
      }
    }
  }

  const forwardOne = (bind: string, port: number): Promise<void> => forward([{ bind, port }])

  const forwardSelected = (): Promise<void> =>
    forward(
      listeners.filter(
        (item) =>
          selected.has(listenerKey(item.bind, item.port)) &&
          !findTunnel(tunnels, item.bind, item.port)
      )
    )

  const stopOne = async (tun: Tunnel): Promise<void> => {
    const generation = currentGeneration()
    if (!activeSessionId || !isCurrent(activeSessionId, generation) || commandPending.current)
      return
    commandPending.current = true
    readRevision.current += 1
    setLoading(false)
    const key = listenerKey(tun.remoteAddr, tun.remotePort)
    setBusyKey(key)
    setError(null)
    try {
      await window.api.tunnels.stop(activeSessionId, tun.id)
      if (!isCurrent(activeSessionId, generation)) return
      setTunnels((prev) => prev.filter((x) => x.id !== tun.id))
    } catch (e) {
      if (isCurrent(activeSessionId, generation))
        setError(parseIpcThrownError(e).message || t('tunnels.stopFailed'))
    } finally {
      if (isCurrent(activeSessionId, generation)) {
        commandPending.current = false
        setBusyKey(null)
      }
    }
  }

  const copyLocal = async (tun: Tunnel): Promise<void> => {
    const generation = currentGeneration()
    const text = `${tun.localHost}:${tun.localPort}`
    const key = listenerKey(tun.remoteAddr, tun.remotePort)
    try {
      await navigator.clipboard.writeText(text)
      // Match refresh/start/stop: ownership is the active panel session, not
      // the id baked into a possibly stale tunnel record.
      if (!activeSessionId || !isCurrent(activeSessionId, generation)) return
      setCopiedKey(key)
      if (copyTimer.current !== null) clearTimeout(copyTimer.current)
      copyTimer.current = setTimeout(() => {
        copyTimer.current = null
        setCopiedKey((curr) => (curr === key ? null : curr))
      }, 1500)
    } catch {
      /* clipboard may be denied */
    }
  }

  const openLocal = (tun: Tunnel): void => {
    const promise = window.api.app.openExternal?.(`http://${tun.localHost}:${tun.localPort}`)
    // Opening the URL is best-effort: a rejected IPC must not surface as an
    // unhandled promise rejection (the panel may already be stale/unmounted).
    if (promise) void promise.catch(() => undefined)
  }

  const selectedUnmappedCount = listeners.filter((l) => {
    const key = listenerKey(l.bind, l.port)
    return selected.has(key) && !findTunnel(tunnels, l.bind, l.port)
  }).length

  const activeTunnelCount = listeners.filter((l) =>
    Boolean(findTunnel(tunnels, l.bind, l.port))
  ).length

  return (
    <div className={classes('sidebar-tunnels')}>
      <div className={classes('tunnel-header-block')}>
        <div className={classes('tunnel-header-row')}>
          <div className={classes('tunnel-header-identity')}>
            <FontAwesomeIcon
              icon={faNetworkWired}
              className={classes('tunnel-header-icon')}
              aria-hidden="true"
            />
            <h3 className={classes('tunnel-title')}>{t('tunnels.headerTitle')}</h3>
          </div>
          <span className={classes(`tunnel-session-badge${usable ? ' is-connected' : ''}`)}>
            <span className={classes('tunnel-status-dot')} aria-hidden="true" />
            <span>{usable ? t('tunnels.connected') : t('tunnels.disconnected')}</span>
          </span>
        </div>

        <div className={classes('tunnel-toolbar')}>
          <button
            type="button"
            className={classes('btn-secondary btn-sm')}
            disabled={!usable || loading || busyKey !== null}
            onClick={() => void refresh()}
            aria-label={t('tunnels.refresh')}
            title={t('tunnels.refresh')}
          >
            <FontAwesomeIcon
              icon={faArrowsRotate}
              className={classes(loading ? 'fa-spin' : '')}
              aria-hidden="true"
            />
            <span>{t('tunnels.refresh')}</span>
          </button>
          <button
            type="button"
            className={classes('btn-primary btn-sm')}
            disabled={!usable || loading || selectedUnmappedCount === 0 || busyKey != null}
            onClick={() => void forwardSelected()}
            aria-label={t('tunnels.forward')}
          >
            <FontAwesomeIcon icon={faRightLeft} aria-hidden="true" />
            <span>
              {t('tunnels.forward')}
              {selectedUnmappedCount > 0 ? ` (${selectedUnmappedCount})` : ''}
            </span>
          </button>
        </div>

        {usable && listeners.length > 0 && (
          <div className={classes('tunnel-summary')}>
            <span>{t('tunnels.discoveredCount', { count: listeners.length })}</span>
            <span className={classes('tunnel-summary-divider')}>·</span>
            <span>{t('tunnels.forwardedCount', { count: activeTunnelCount })}</span>
          </div>
        )}
      </div>

      {!usable && (
        <div className={classes('tunnel-empty')}>
          <div className={classes('tunnel-empty-icon-wrap')} aria-hidden="true">
            <FontAwesomeIcon icon={faNetworkWired} className={classes('tunnel-empty-icon')} />
          </div>
          <p className={classes('tunnel-empty-title')}>{t('tunnels.unconnectedTitle')}</p>
          <p className={classes('tunnel-empty-description')}>{t('tunnels.unconnectedHint')}</p>
        </div>
      )}

      {usable && loading && listeners.length === 0 && (
        <div className={classes('tunnel-empty tunnel-loading')}>
          <FontAwesomeIcon
            icon={faSpinner}
            spin
            className={classes('tunnel-loading-spinner')}
            aria-hidden="true"
          />
          <p className={classes('tunnel-empty-title')}>{t('tunnels.loading')}</p>
        </div>
      )}

      {usable && error && (
        <div className={classes('tunnel-empty tunnel-empty-error')} role="alert">
          <div className={classes('tunnel-empty-icon-wrap is-error')} aria-hidden="true">
            <FontAwesomeIcon
              icon={faTriangleExclamation}
              className={classes('tunnel-empty-icon')}
            />
          </div>
          <p className={classes('tunnel-empty-title')}>{t('tunnels.errorTitle')}</p>
          <p className={classes('tunnel-empty-description')}>{error}</p>
          <button
            type="button"
            className={classes('btn-secondary btn-sm')}
            disabled={loading || busyKey !== null}
            onClick={() => void refresh()}
          >
            <FontAwesomeIcon icon={faArrowsRotate} aria-hidden="true" />
            <span>{t('tunnels.retry')}</span>
          </button>
        </div>
      )}

      {usable && !error && !loading && listeners.length === 0 && (
        <div className={classes('tunnel-empty')}>
          <div className={classes('tunnel-empty-icon-wrap')} aria-hidden="true">
            <FontAwesomeIcon icon={faNetworkWired} className={classes('tunnel-empty-icon')} />
          </div>
          <p className={classes('tunnel-empty-title')}>{t('tunnels.emptyTitle')}</p>
          <p className={classes('tunnel-empty-description')}>{t('tunnels.emptyHint')}</p>
        </div>
      )}

      {usable && listeners.length > 0 && (
        <ul className={classes('tunnel-list')}>
          {listeners.map((l) => {
            const key = listenerKey(l.bind, l.port)
            return (
              <TunnelListenerRow
                key={key}
                rowKey={key}
                listener={l}
                tunnel={findTunnel(tunnels, l.bind, l.port)}
                selected={selected.has(key)}
                busy={busyKey === key}
                copied={copiedKey === key}
                loading={loading}
                busyKey={busyKey}
                onToggle={toggle}
                onForward={(bind, port) => void forwardOne(bind, port)}
                onCopy={(tun) => void copyLocal(tun)}
                onOpen={openLocal}
                onStop={(tun) => void stopOne(tun)}
              />
            )
          })}
        </ul>
      )}
    </div>
  )
}
