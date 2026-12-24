import styles from './monitoring.module.css'
import { bindStyles } from '../../ui/class-names'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { formatBytes as formatSharedBytes } from '../../../../shared/format-bytes'
import type { MonitorSnapshot } from '../../../../shared/types'

const classes = bindStyles(styles)

interface NetSample {
  rx: number
  tx: number
}

const NET_HISTORY = 36
const CHART_W = 180
const CHART_H = 72
const LABEL_W = 28

function formatBytes(bytes: number): string {
  return formatSharedBytes(bytes, { compact: true })
}

function formatRate(bps: number | null): string {
  if (bps === null) return '—'
  return `${formatBytes(bps)}/s`
}

function formatAxis(bytes: number): string {
  return formatBytes(bytes)
}

function niceCeiling(value: number): number {
  if (!Number.isFinite(value) || value <= 0) return 3
  const exp = Math.pow(10, Math.floor(Math.log10(value)))
  if (!Number.isFinite(exp) || exp <= 0) return 3
  const scaled = value / exp
  const nice = scaled <= 1 ? 1 : scaled <= 2 ? 2 : scaled <= 3 ? 3 : scaled <= 5 ? 5 : 10
  return nice * exp
}

function percent(used: number, total: number): number {
  if (total <= 0) return 0
  return Math.min(100, Math.max(0, (used / total) * 100))
}

function toPolyline(values: number[], max: number, width: number, height: number): string {
  if (values.length === 0 || max <= 0) return ''
  const n = Math.max(values.length - 1, 1)
  return values
    .map((v, i) => {
      const x = (i / n) * width
      const y = height - (Math.min(v, max) / max) * height
      return `${x.toFixed(1)},${y.toFixed(1)}`
    })
    .join(' ')
}

function MetricBar({
  label,
  percentText,
  detailText,
  ratio,
  tone
}: {
  label: string
  percentText: string
  detailText?: string
  ratio: number
  tone: 'cpu' | 'mem' | 'swap'
}): React.JSX.Element {
  return (
    <div className={classes('monitor-metric')}>
      <div className={classes('monitor-metric-label')}>{label}</div>
      <div className={classes(`monitor-bar monitor-bar-${tone}`)}>
        <div
          className={classes('monitor-bar-fill')}
          style={{ width: `${Math.min(100, Math.max(0, ratio))}%` }}
        />
        <div className={classes('monitor-bar-text')}>
          <span>{percentText}</span>
          {detailText ? <span>{detailText}</span> : <span />}
        </div>
      </div>
    </div>
  )
}

function NetProbe({
  rxBps,
  txBps,
  history
}: {
  rxBps: number | null
  txBps: number | null
  history: NetSample[]
}): React.JSX.Element {
  const { t } = useTranslation()

  const maxRate = useMemo(() => {
    let peak = 0
    for (const s of history) {
      peak = Math.max(peak, s.rx, s.tx)
    }
    if (rxBps != null) peak = Math.max(peak, rxBps)
    if (txBps != null) peak = Math.max(peak, txBps)
    return niceCeiling(peak || 3)
  }, [history, rxBps, txBps])

  const yLabels = [maxRate, (maxRate * 2) / 3, maxRate / 3]
  const plotW = CHART_W - LABEL_W - 4
  const txLine = toPolyline(
    history.map((s) => s.tx),
    maxRate,
    plotW,
    CHART_H
  )
  const rxLine = toPolyline(
    history.map((s) => s.rx),
    maxRate,
    plotW,
    CHART_H
  )

  return (
    <div className={classes('net-probe')}>
      <div className={classes('net-probe-header')}>
        <span
          className={classes('net-probe-dir net-probe-up')}
          title={t('monitor.netUp')}
          aria-label={`${t('monitor.netUp')}: ${formatRate(txBps)}`}
        >
          <span className={classes('net-probe-arrow')} aria-hidden>
            ↑
          </span>
          <span>{formatRate(txBps)}</span>
        </span>
        <span
          className={classes('net-probe-dir net-probe-down')}
          title={t('monitor.netDown')}
          aria-label={`${t('monitor.netDown')}: ${formatRate(rxBps)}`}
        >
          <span className={classes('net-probe-arrow')} aria-hidden>
            ↓
          </span>
          <span>{formatRate(rxBps)}</span>
        </span>
      </div>

      <div className={classes('net-probe-chart')} style={{ height: CHART_H }}>
        <div className={classes('net-probe-ylabels')} style={{ width: LABEL_W }}>
          {yLabels.map((v) => (
            <span key={v}>{formatAxis(v)}</span>
          ))}
        </div>
        <svg
          className={classes('net-probe-svg')}
          viewBox={`0 0 ${plotW} ${CHART_H}`}
          width={plotW}
          height={CHART_H}
          preserveAspectRatio="none"
        >
          {[0.0, 1 / 3, 2 / 3, 1].map((p) => {
            const y = CHART_H * (1 - p)
            return (
              <line key={p} x1={0} y1={y} x2={plotW} y2={y} className={classes('net-probe-grid')} />
            )
          })}
          {txLine && (
            <polyline
              points={txLine}
              className={classes('net-probe-line net-probe-line-up')}
              fill="none"
            />
          )}
          {rxLine && (
            <polyline
              points={rxLine}
              className={classes('net-probe-line net-probe-line-down')}
              fill="none"
            />
          )}
        </svg>
      </div>
    </div>
  )
}

export function MonitorPanel({
  activeSessionId,
  activeSessionTitle,
  connected
}: {
  activeSessionId: string | null
  activeSessionTitle: string | null
  connected: boolean
}): React.JSX.Element {
  const { t } = useTranslation()
  const [snapshot, setSnapshot] = useState<MonitorSnapshot | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [netHistory, setNetHistory] = useState<NetSample[]>([])
  const activeSessionRef = useRef(activeSessionId)
  const connectedRef = useRef(connected)
  const previousSessionRef = useRef<string | null>(null)
  // Incremented when the monitored session identity changes; a subscription
  // created for an older activation must not apply its late events.
  const generationRef = useRef(0)

  useEffect(() => {
    activeSessionRef.current = activeSessionId
    connectedRef.current = connected
    if (previousSessionRef.current !== activeSessionId) {
      previousSessionRef.current = activeSessionId
      generationRef.current += 1
    }
    // Clear immediately on any session switch or disconnect so the previous
    // host's title/metrics/graph can never bleed into the new activation.
    setSnapshot(null)
    setError(null)
    setNetHistory([])
  }, [activeSessionId, connected])

  useEffect(() => {
    const monitor = window.api.monitor
    if (!monitor) return
    const generation = generationRef.current
    return monitor.onUpdate((event) => {
      // Drop frames from a previous activation (or a disconnected session)
      // that arrive during the debounce before the new session is active.
      if (
        generationRef.current !== generation ||
        !connectedRef.current ||
        event.sessionId !== activeSessionRef.current
      ) {
        return
      }
      setSnapshot(event.snapshot)
      setError(event.error ?? null)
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
  }, [activeSessionId])

  useEffect(() => {
    const monitor = window.api.monitor
    if (!monitor) return
    if (activeSessionId && connected) {
      const timer = window.setTimeout(() => {
        void monitor.setActive(activeSessionId, activeSessionTitle ?? '')
      }, 400)
      return () => {
        window.clearTimeout(timer)
        void monitor.setActive(null)
      }
    }
    void monitor.setActive(null)
    return undefined
  }, [activeSessionId, activeSessionTitle, connected])

  const showLive = Boolean(activeSessionId && connected)
  const hostLabel = snapshot?.title || activeSessionTitle || '—'
  const cpuText = snapshot?.cpuPercent == null ? '—' : `${snapshot.cpuPercent.toFixed(0)}%`
  const memPct = snapshot ? percent(snapshot.memUsedBytes, snapshot.memTotalBytes) : 0
  const swapPct =
    snapshot && snapshot.swapTotalBytes > 0
      ? percent(snapshot.swapUsedBytes, snapshot.swapTotalBytes)
      : 0

  return (
    <div className={classes('sidebar-monitor')}>
      <h2 className={classes('sidebar-placeholder-title')}>{t('monitor.title')}</h2>

      {showLive && error && !snapshot && (
        <p className={classes('monitor-error')} role="alert">
          {error || t('monitor.unavailable')}
        </p>
      )}

      <div className={classes(`monitor-body${!snapshot ? ' monitor-body-idle' : ''}`)}>
        <p
          className={classes('monitor-host-chip')}
          title={hostLabel === '—' ? undefined : hostLabel}
        >
          <span
            className={classes(
              `session-status-dot ${connected ? 'session-status-connected' : 'session-status-disconnected'}`
            )}
            aria-hidden
          />
          <span className={classes('monitor-host-chip-label')}>{hostLabel}</span>
        </p>

        <MetricBar
          label={t('monitor.cpu')}
          percentText={cpuText}
          ratio={snapshot?.cpuPercent ?? 0}
          tone="cpu"
        />

        <MetricBar
          label={t('monitor.memory')}
          percentText={!snapshot ? '—' : `${memPct.toFixed(0)}%`}
          detailText={
            !snapshot
              ? '—/—'
              : `${formatBytes(snapshot.memUsedBytes)}/${formatBytes(snapshot.memTotalBytes)}`
          }
          ratio={memPct}
          tone="mem"
        />

        <MetricBar
          label={t('monitor.swap')}
          percentText={
            !snapshot ? '—' : snapshot.swapTotalBytes <= 0 ? '0%' : `${swapPct.toFixed(0)}%`
          }
          detailText={
            !snapshot
              ? '—/—'
              : snapshot.swapTotalBytes <= 0
                ? t('monitor.noSwap')
                : `${formatBytes(snapshot.swapUsedBytes)}/${formatBytes(snapshot.swapTotalBytes)}`
          }
          ratio={swapPct}
          tone="swap"
        />

        <div className={classes('monitor-load')}>
          <span>{t('monitor.load')}</span>
          <span>
            {!snapshot
              ? '— / — / —'
              : `${snapshot.load1.toFixed(2)} / ${snapshot.load5.toFixed(2)} / ${snapshot.load15.toFixed(2)}`}
          </span>
        </div>

        <div className={classes('monitor-proc')}>
          <div className={classes('monitor-proc-head')}>
            <span>{t('monitor.colMem')}</span>
            <span className={classes('monitor-proc-cpu')}>{t('monitor.colCpu')}</span>
            <span>{t('monitor.colCmd')}</span>
          </div>
          <ul className={classes('monitor-proc-list')}>
            {(snapshot?.processes ?? []).length === 0 ? (
              <li className={classes('monitor-proc-empty')}>
                {!snapshot ? '—' : t('monitor.procEmpty')}
              </li>
            ) : (
              (snapshot?.processes ?? []).slice(0, 5).map((p, i) => (
                <li key={`${p.command}-${i}`} className={classes('monitor-proc-row')}>
                  <span>{formatBytes(p.memBytes ?? 0)}</span>
                  <span className={classes('monitor-proc-cpu')}>
                    {Number(p.cpuPercent ?? 0).toFixed(1)}
                  </span>
                  <span className={classes('monitor-proc-cmd')} title={p.command}>
                    {p.command}
                  </span>
                </li>
              ))
            )}
          </ul>
        </div>

        <NetProbe
          rxBps={snapshot?.netRxBps ?? null}
          txBps={snapshot?.netTxBps ?? null}
          history={netHistory}
        />

        {showLive && error && snapshot && (
          <p className={classes('monitor-error')} role="alert">
            {error}
          </p>
        )}
      </div>
    </div>
  )
}
