import styles from './transfers.module.css'
import { bindStyles } from '../../ui/class-names'
import { useCallback, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import {
  faArrowDown,
  faArrowUp,
  faBan,
  faCheck,
  faRightLeft,
  faRotateRight,
  faSpinner,
  faTrashCan,
  faXmark
} from '@fortawesome/free-solid-svg-icons'
import {
  formatBytes,
  formatEta,
  formatSpeed,
  useTransferTasks,
  type TransferActionError,
  type TransferTaskWithMetrics
} from './useTransferTasks'
import { useNotify } from '../../ui/use-notify'
import { PopoverClose, PopoverRoot, PopoverSurface, PopoverTrigger } from '../../ui/popover'

const classes = bindStyles(styles)

export function TransferCenter(): React.JSX.Element {
  const { t } = useTranslation()
  const notify = useNotify()
  const [isOpen, setIsOpen] = useState(false)
  const [isHovered, setIsHovered] = useState(false)

  const handleTransferError = useCallback(
    (action: TransferActionError): void => {
      if (action === 'load') notify(t('transfer.loadFailed'))
      else if (action === 'retry') notify(t('transfer.retryFailed'))
      else if (action === 'cancel') notify(t('transfer.cancelFailed'))
      else if (action === 'clear') notify(t('transfer.clearFailed'))
      else notify(t('transfer.clearCompletedFailed'))
    },
    [notify, t]
  )

  const { tasks, activeCount, cancellingIds, retryingIds, cancel, retry, clear, clearCompleted } =
    useTransferTasks(isOpen || isHovered, handleTransferError)

  const handleOpenChange = useCallback((open: boolean): void => {
    setIsOpen(open)
    if (!open) setIsHovered(false)
  }, [])

  const hasCompleted = tasks.some(
    (task) => task.state === 'succeeded' || task.state === 'failed' || task.state === 'cancelled'
  )

  return (
    <PopoverRoot open={isOpen} onOpenChange={handleOpenChange}>
      <div className={classes('transfer-center-anchor')}>
        <PopoverTrigger
          className={classes(
            `session-tab-btn session-transfer-toggle${isOpen ? ' is-active' : ''}`
          )}
          aria-label={isOpen ? t('transfer.close') : t('transfer.open')}
          title={t('transfer.title')}
        >
          <FontAwesomeIcon
            icon={faRightLeft}
            className={classes('session-transfer-icon')}
            aria-hidden
          />
          <span className={classes('session-transfer-label')}>{t('transfer.toggle')}</span>
          {activeCount > 0 && (
            <span
              className={classes('session-transfer-badge')}
              aria-label={t('transfer.activeCount', { count: activeCount })}
            >
              {activeCount > 99 ? '99+' : activeCount}
            </span>
          )}
        </PopoverTrigger>
      </div>

      <PopoverSurface
        className={classes('transfer-center-popover glass')}
        side="bottom"
        align="end"
        sideOffset={6}
        positionMethod="fixed"
        collisionPadding={12}
        popupProps={{
          role: 'region',
          'aria-label': t('transfer.title'),
          onMouseEnter: () => setIsHovered(true),
          onMouseLeave: () => setIsHovered(false),
          onFocus: () => setIsHovered(true),
          onBlur: (event) => {
            if (!event.currentTarget.contains(event.relatedTarget as Node | null)) {
              setIsHovered(false)
            }
          }
        }}
      >
        <div className={classes('transfer-center-header')}>
          <div className={classes('transfer-center-title-row')}>
            <span className={classes('transfer-center-title')}>{t('transfer.title')}</span>
            {activeCount > 0 && (
              <span className={classes('transfer-center-active-tag')}>
                {t('transfer.activeCount', { count: activeCount })}
              </span>
            )}
          </div>
          <div className={classes('transfer-center-header-actions')}>
            {hasCompleted && (
              <button
                type="button"
                className={classes('transfer-btn-text')}
                onClick={() => void clearCompleted()}
                title={t('transfer.clearCompleted')}
              >
                <FontAwesomeIcon icon={faTrashCan} aria-hidden />
                <span>{t('transfer.clearCompleted')}</span>
              </button>
            )}
            <PopoverClose
              className={classes('transfer-btn-close')}
              aria-label={t('transfer.close')}
            >
              <FontAwesomeIcon icon={faXmark} aria-hidden />
            </PopoverClose>
          </div>
        </div>

        <div className={classes('transfer-center-body')}>
          {tasks.length === 0 ? (
            <div className={classes('transfer-center-empty')}>
              <FontAwesomeIcon
                icon={faRightLeft}
                className={classes('transfer-empty-icon')}
                aria-hidden
              />
              <p>{t('transfer.empty')}</p>
            </div>
          ) : (
            <ul className={classes('transfer-task-list')}>
              {tasks.map((task) => (
                <TransferTaskCard
                  key={task.taskId}
                  task={task}
                  isCancelling={cancellingIds.has(task.taskId)}
                  isRetrying={retryingIds.has(task.taskId)}
                  onCancel={() => void cancel(task.taskId)}
                  onRetry={() => void retry(task.taskId)}
                  onClear={() => void clear(task.taskId)}
                />
              ))}
            </ul>
          )}
        </div>
      </PopoverSurface>
    </PopoverRoot>
  )
}

function TransferTaskCard({
  task,
  isCancelling,
  isRetrying,
  onCancel,
  onRetry,
  onClear
}: {
  task: TransferTaskWithMetrics
  isCancelling: boolean
  isRetrying: boolean
  onCancel: () => void
  onRetry: () => void
  onClear: () => void
}): React.JSX.Element {
  const { t } = useTranslation()

  const isUpload = task.direction === 'upload'
  const isQueued = task.state === 'queued'
  const isRunning = task.state === 'running'
  const isFinalizing = task.state === 'finalizing'
  const isSucceeded = task.state === 'succeeded'
  const isFailed = task.state === 'failed'
  const isCancelled = task.state === 'cancelled'

  const percent =
    task.total > 0
      ? Math.min(100, Math.max(0, Math.round((task.transferred / task.total) * 100)))
      : isSucceeded
        ? 100
        : 0

  let etaDisplay = ''
  if (isRunning) {
    const rawEta = formatEta(task.eta, false)
    if (rawEta === 'calculating') {
      etaDisplay = t('transfer.calculating')
    } else if (rawEta === 'almostDone') {
      etaDisplay = t('transfer.almostDone')
    } else {
      etaDisplay = t('transfer.eta', { eta: rawEta })
    }
  } else if (isFinalizing) {
    etaDisplay = t('transfer.finalizing')
  }

  return (
    <li className={classes(`transfer-task-card transfer-task-state-${task.state}`)}>
      <div className={classes('transfer-card-header')}>
        <div className={classes('transfer-card-identity')}>
          <span
            className={classes(`transfer-direction-icon transfer-dir-${task.direction}`)}
            title={isUpload ? t('transfer.upload') : t('transfer.download')}
          >
            <FontAwesomeIcon icon={isUpload ? faArrowUp : faArrowDown} aria-hidden />
          </span>
          <span className={classes('transfer-file-name')} title={task.name}>
            {task.name}
          </span>
        </div>

        <div className={classes('transfer-card-meta')}>
          {task.sessionTitle && (
            <span className={classes('transfer-session-badge')} title={task.sessionTitle}>
              {task.sessionTitle}
            </span>
          )}
          <span className={classes(`transfer-state-badge transfer-badge-${task.state}`)}>
            {isQueued && t('transfer.queued')}
            {isRunning && t('transfer.running')}
            {isFinalizing && t('transfer.finalizing')}
            {isSucceeded && (
              <>
                <FontAwesomeIcon
                  icon={faCheck}
                  aria-hidden
                  className={classes('transfer-state-icon')}
                />
                {t('transfer.succeeded')}
              </>
            )}
            {isFailed && t('transfer.failed')}
            {isCancelled && (
              <>
                <FontAwesomeIcon
                  icon={faBan}
                  aria-hidden
                  className={classes('transfer-state-icon')}
                />
                {t('transfer.cancelled')}
              </>
            )}
          </span>
        </div>
      </div>

      <div className={classes('transfer-progress-wrapper')}>
        <div
          className={classes(
            `transfer-progress-bar-bg${isRunning || isFinalizing ? ' is-animating' : ''}`
          )}
          role="progressbar"
          aria-label={task.name}
          aria-valuenow={percent}
          aria-valuemin={0}
          aria-valuemax={100}
        >
          <div
            className={classes(`transfer-progress-bar-fill transfer-fill-${task.state}`)}
            style={{ width: `${percent}%` }}
          />
        </div>
      </div>

      <div className={classes('transfer-card-details')}>
        <div className={classes('transfer-metrics')}>
          <span className={classes('transfer-bytes')}>
            {formatBytes(task.transferred)}
            {task.total > 0 && ` / ${formatBytes(task.total)}`}
            {percent > 0 && ` (${percent}%)`}
          </span>
          {isRunning && task.speed > 0 && (
            <span className={classes('transfer-speed')}>{formatSpeed(task.speed)}</span>
          )}
          {etaDisplay && <span className={classes('transfer-eta')}>{etaDisplay}</span>}
        </div>

        <div className={classes('transfer-actions')}>
          {(isQueued || isRunning) && (
            <button
              type="button"
              className={classes('transfer-action-btn btn-cancel')}
              onClick={onCancel}
              disabled={isCancelling}
              title={t('transfer.cancel')}
            >
              {isCancelling ? (
                <>
                  <FontAwesomeIcon icon={faSpinner} spin aria-hidden />
                  <span>{t('transfer.cancelling')}</span>
                </>
              ) : (
                <span>{t('transfer.cancel')}</span>
              )}
            </button>
          )}

          {(isFailed || isCancelled) && (
            <button
              type="button"
              className={classes('transfer-action-btn btn-retry')}
              onClick={onRetry}
              disabled={isRetrying}
              aria-busy={isRetrying || undefined}
              title={t('transfer.retry')}
            >
              {isRetrying ? (
                <>
                  <FontAwesomeIcon icon={faSpinner} spin aria-hidden />
                  <span>{t('transfer.retrying')}</span>
                </>
              ) : (
                <>
                  <FontAwesomeIcon icon={faRotateRight} aria-hidden />
                  <span>{t('transfer.retry')}</span>
                </>
              )}
            </button>
          )}

          {(isSucceeded || isFailed || isCancelled) && (
            <button
              type="button"
              className={classes('transfer-action-btn btn-clear')}
              onClick={onClear}
              title={t('transfer.clear')}
              aria-label={t('transfer.clear')}
            >
              <FontAwesomeIcon icon={faXmark} aria-hidden />
            </button>
          )}
        </div>
      </div>

      {isFailed && task.error && (
        <div className={classes('transfer-error-box')} title={task.error}>
          {task.error}
        </div>
      )}
    </li>
  )
}
