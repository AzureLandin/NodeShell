import styles from './tunnels.module.css'
import { bindStyles } from '../../ui/class-names'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import {
  faArrowUpRightFromSquare,
  faCheck,
  faCopy,
  faRightLeft,
  faSpinner,
  faStop
} from '@fortawesome/free-solid-svg-icons'
import type { Tunnel, TunnelListener } from '../../../../shared/types'

const classes = bindStyles(styles)

interface TunnelListenerRowProps {
  listener: TunnelListener
  tunnel: Tunnel | undefined
  rowKey: string
  selected: boolean
  busy: boolean
  copied: boolean
  loading: boolean
  busyKey: string | null
  onToggle: (key: string) => void
  onForward: (bind: string, port: number) => void
  onCopy: (tunnel: Tunnel) => void
  onOpen: (tunnel: Tunnel) => void
  onStop: (tunnel: Tunnel) => void
}

/** One discovered listener; selection and commands stay owned by the panel. */
export function TunnelListenerRow({
  listener,
  tunnel,
  rowKey,
  selected,
  busy,
  copied,
  loading,
  busyKey,
  onToggle,
  onForward,
  onCopy,
  onOpen,
  onStop
}: TunnelListenerRowProps): React.JSX.Element {
  const { t } = useTranslation()

  return (
    <li className={classes(`tunnel-row${tunnel ? ' is-mapped' : ''}`)}>
      <div className={classes('tunnel-row-header')}>
        <label className={classes('tunnel-pick')}>
          <input
            type="checkbox"
            checked={selected}
            disabled={loading || busyKey !== null}
            onChange={() => onToggle(rowKey)}
            aria-label={t('tunnels.portLabel', { bind: listener.bind, port: listener.port })}
          />
          <span className={classes('tunnel-port')}>{listener.port}</span>
          <span className={classes('tunnel-bind')} title={listener.bind}>
            {listener.bind}
          </span>
        </label>
        <span
          className={classes(
            `tunnel-state-tag ${busy ? 'is-busy' : tunnel ? 'is-mapped' : 'is-unmapped'}`
          )}
        >
          {busy
            ? t('tunnels.statusMapping')
            : tunnel
              ? t('tunnels.statusMapped')
              : t('tunnels.statusUnmapped')}
        </span>
      </div>

      {tunnel ? (
        <div className={classes('tunnel-live')}>
          <span
            className={classes('tunnel-local')}
            title={`${tunnel.localHost}:${tunnel.localPort}`}
          >
            {tunnel.localHost}:{tunnel.localPort}
          </span>
          <div className={classes('tunnel-item-actions')}>
            <button
              type="button"
              className={classes('btn-secondary btn-sm')}
              onClick={() => onCopy(tunnel)}
              title={t('tunnels.copy')}
              aria-label={t('tunnels.copy')}
            >
              <FontAwesomeIcon icon={copied ? faCheck : faCopy} aria-hidden="true" />
              <span>{copied ? t('tunnels.copied') : t('tunnels.copy')}</span>
            </button>
            <button
              type="button"
              className={classes('btn-secondary btn-sm')}
              onClick={() => onOpen(tunnel)}
              title={t('tunnels.open')}
              aria-label={t('tunnels.open')}
            >
              <FontAwesomeIcon icon={faArrowUpRightFromSquare} aria-hidden="true" />
              <span>{t('tunnels.open')}</span>
            </button>
            <button
              type="button"
              className={classes('btn-danger btn-sm')}
              disabled={loading || busyKey !== null}
              onClick={() => onStop(tunnel)}
              title={t('tunnels.stop')}
              aria-label={t('tunnels.stop')}
            >
              <FontAwesomeIcon icon={faStop} aria-hidden="true" />
              <span>{t('tunnels.stop')}</span>
            </button>
          </div>
        </div>
      ) : (
        <div className={classes('tunnel-unmapped-action')}>
          <button
            type="button"
            className={classes('btn-secondary btn-sm')}
            disabled={loading || busyKey !== null}
            onClick={() => onForward(listener.bind, listener.port)}
            title={t('tunnels.map')}
          >
            <FontAwesomeIcon
              icon={busy ? faSpinner : faRightLeft}
              className={classes(busy ? 'fa-spin' : '')}
              aria-hidden="true"
            />
            <span>{t('tunnels.map')}</span>
          </button>
        </div>
      )}
    </li>
  )
}
