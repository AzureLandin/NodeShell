import styles from './hosts.module.css'
import { bindStyles } from '../../ui/class-names'
import { useMemo } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import {
  faBolt,
  faMagnifyingGlass,
  faPen,
  faTrash,
  faXmark
} from '@fortawesome/free-solid-svg-icons'
import type { HostConfig } from '../../../../shared/types'
import { Button } from '../../ui/button'
import { filterHostPickerHosts } from './host-picker-filter'

const classes = bindStyles(styles)

interface HostPickerHostListProps {
  hosts: HostConfig[]
  searchTerm: string
  onSearchChange: (value: string) => void
  selectedHostId: string | null
  connecting: boolean
  connectingHost: HostConfig | null
  busy: boolean
  onConnect: (host: HostConfig) => void
  onEdit: (host: HostConfig) => void
  onDelete: (host: HostConfig) => void
}

export function HostPickerHostList({
  hosts,
  searchTerm,
  onSearchChange,
  selectedHostId,
  connecting,
  connectingHost,
  busy,
  onConnect,
  onEdit,
  onDelete
}: HostPickerHostListProps): React.JSX.Element {
  const { t } = useTranslation()
  const filteredHosts = useMemo(() => filterHostPickerHosts(hosts, searchTerm), [hosts, searchTerm])

  return (
    <aside className={classes('host-directory')}>
      <div className={classes('host-search-bar')}>
        <div className={classes('host-search-input-wrap')}>
          <FontAwesomeIcon
            icon={faMagnifyingGlass}
            className={classes('host-search-icon')}
            aria-hidden="true"
          />
          <input
            type="text"
            className={classes('host-search-input')}
            placeholder={t('hostsPicker.search')}
            value={searchTerm}
            onChange={(e) => onSearchChange(e.target.value)}
            aria-label={t('hostsPicker.search')}
          />
          {searchTerm && (
            <button
              type="button"
              className={classes('host-search-clear')}
              onClick={() => onSearchChange('')}
              aria-label={t('hostsPicker.clearSearch')}
            >
              <FontAwesomeIcon icon={faXmark} aria-hidden="true" />
            </button>
          )}
        </div>
        <div className={classes('host-directory-count')}>
          {t('hostsPicker.hostCount', { count: filteredHosts.length })}
        </div>
      </div>

      <ul className={classes('host-directory-list')} role="list">
        {filteredHosts.length === 0 ? (
          <li className={classes('host-search-empty')}>
            <p className={classes('host-search-empty-text')}>{t('hostsPicker.noSearchResult')}</p>
            <button
              type="button"
              className={classes('btn-secondary btn-sm')}
              onClick={() => onSearchChange('')}
            >
              {t('hostsPicker.clearSearch')}
            </button>
          </li>
        ) : (
          filteredHosts.map((host) => {
            const initial = host.name.trim().charAt(0).toUpperCase() || '#'
            const authLabel =
              host.authMethod === 'privateKey' ? t('form.privateKey') : t('form.password')
            const isTarget = connecting && connectingHost?.id === host.id
            const isSelected = selectedHostId === host.id

            return (
              <li
                key={host.id}
                className={classes(`host-item${isSelected ? ' is-selected' : ''}`)}
                aria-current={isSelected ? 'true' : undefined}
                tabIndex={0}
                onClick={() => {
                  if (!busy) onEdit(host)
                }}
                onKeyDown={(e) => {
                  // Only activate when the row itself has focus; nested
                  // action buttons keep their own keyboard behaviour.
                  if (e.target !== e.currentTarget) return
                  if (e.key !== 'Enter' && e.key !== ' ') return
                  e.preventDefault()
                  if (!busy) onEdit(host)
                }}
              >
                <div className={classes('host-item-top')}>
                  <div className={classes('host-item-avatar')} aria-hidden="true">
                    {initial}
                  </div>
                  <div className={classes('host-item-headline')}>
                    <span className={classes('host-item-name')} title={host.name}>
                      {host.name}
                    </span>
                    <span className={classes('host-item-badge')}>{authLabel}</span>
                  </div>
                </div>

                <div className={classes('host-item-endpoint')}>
                  <span
                    className={classes('host-item-endpoint-text')}
                    title={`${host.username}@${host.host}:${host.port}`}
                  >
                    {host.username}@{host.host}:{host.port}
                  </span>
                </div>

                <div className={classes('host-item-actions')} onClick={(e) => e.stopPropagation()}>
                  <Button
                    type="button"
                    variant="primary"
                    size="small"
                    className={classes('host-item-btn-connect')}
                    disabled={busy}
                    onClick={() => onConnect(host)}
                    title={isTarget ? t('auth.connecting') : t('hosts.connect')}
                    startIcon={<FontAwesomeIcon icon={faBolt} />}
                  >
                    {isTarget ? t('auth.connecting') : t('hosts.connect')}
                  </Button>
                  <Button
                    type="button"
                    variant="secondary"
                    size="small"
                    disabled={busy}
                    onClick={() => {
                      if (!busy) onEdit(host)
                    }}
                    title={t('hosts.edit')}
                    aria-label={t('hosts.edit')}
                    startIcon={<FontAwesomeIcon icon={faPen} />}
                  >
                    {t('hosts.edit')}
                  </Button>
                  <Button
                    type="button"
                    variant="danger"
                    size="small"
                    disabled={busy}
                    onClick={() => onDelete(host)}
                    title={t('hosts.delete')}
                    aria-label={t('hosts.delete')}
                    startIcon={<FontAwesomeIcon icon={faTrash} />}
                  >
                    {t('hosts.delete')}
                  </Button>
                </div>
              </li>
            )
          })
        )}
      </ul>
    </aside>
  )
}
