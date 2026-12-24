import styles from './hosts.module.css'
import { bindStyles } from '../../ui/class-names'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faArrowsRotate, faPlus, faServer, faXmark } from '@fortawesome/free-solid-svg-icons'
import { Button } from '../../ui/button'
import { IconButton } from '../../ui/icon-button'

const classes = bindStyles(styles)

interface HostPickerHeaderProps {
  busy: boolean
  loading: boolean
  refreshing: boolean
  loadError: string | null
  hasData: boolean
  commandError: string | null
  onRefresh?: () => void
  onCreate: () => void
  onRequestClose: () => void
}

export function HostPickerHeader({
  busy,
  loading,
  refreshing,
  loadError,
  hasData,
  commandError,
  onRefresh,
  onCreate,
  onRequestClose
}: HostPickerHeaderProps): React.JSX.Element {
  const { t } = useTranslation()

  return (
    <>
      <div className={classes('host-picker-header')}>
        <div className={classes('host-picker-title-block')}>
          <div className={classes('host-picker-title-row')}>
            <FontAwesomeIcon
              icon={faServer}
              className={classes('host-picker-header-icon')}
              aria-hidden="true"
            />
            <h3 id="host-picker-title" className={classes('modal-title')}>
              {t('hostsPicker.title')}
            </h3>
          </div>
          <p className={classes('modal-subtitle')}>{t('hostsPicker.subtitle')}</p>
        </div>
        <div className={classes('host-picker-header-actions')}>
          {onRefresh && (
            <IconButton
              aria-label={t('hostsPicker.refresh')}
              title={t('hostsPicker.refresh')}
              onClick={onRefresh}
              disabled={busy || refreshing}
            >
              <FontAwesomeIcon icon={faArrowsRotate} />
            </IconButton>
          )}
          <Button
            type="button"
            variant="primary"
            size="small"
            onClick={onCreate}
            disabled={busy || loading || (!hasData && Boolean(loadError))}
            startIcon={<FontAwesomeIcon icon={faPlus} />}
          >
            {t('hosts.new')}
          </Button>
          <IconButton
            type="button"
            className={classes('settings-modal-close')}
            aria-label={t('common.dismiss')}
            onClick={onRequestClose}
            disabled={busy}
          >
            <FontAwesomeIcon icon={faXmark} />
          </IconButton>
        </div>
      </div>

      {loadError && (
        <div className={classes('host-query-feedback')} role="alert">
          <p>{t(hasData ? 'hostsPicker.refreshFailed' : 'hostsPicker.loadFailed')}</p>
          <p>{loadError}</p>
          {onRefresh && (
            <Button
              variant="secondary"
              size="small"
              onClick={onRefresh}
              disabled={busy || refreshing}
            >
              {t('hostsPicker.retry')}
            </Button>
          )}
        </div>
      )}
      {commandError && (
        <p className={classes('host-query-feedback form-inline-error')} role="alert">
          {commandError}
        </p>
      )}
      {refreshing && (
        <p className={classes('host-query-feedback')} role="status">
          {t('hostsPicker.loading')}
        </p>
      )}
    </>
  )
}
