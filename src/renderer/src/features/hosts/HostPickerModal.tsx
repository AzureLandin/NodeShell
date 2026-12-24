import styles from './hosts.module.css'
import { bindStyles } from '../../ui/class-names'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faPlus, faServer } from '@fortawesome/free-solid-svg-icons'
import type { HostConfig } from '../../../../shared/types'
import { parseIpcThrownError } from '../../../../shared/ipc-error'
import { Button } from '../../ui/button'
import { ConfirmModal } from '../../ui/ConfirmModal'
import { ModalShell, useModalClose } from '../../ui/ModalShell'
import { HostForm, type HostFormSubmit } from './HostForm'
import { HostPickerHeader } from './HostPickerHeader'
import { HostPickerHostList } from './HostPickerHostList'

const classes = bindStyles(styles)

interface HostPickerModalProps {
  hosts: HostConfig[]
  loading?: boolean
  refreshing?: boolean
  loadError?: string | null
  hasData?: boolean
  onRefresh?: () => void
  connecting?: boolean
  connectingHost?: HostConfig | null
  onConnect: (host: HostConfig) => void
  onCreate: (result: HostFormSubmit) => Promise<void>
  onUpdate: (id: string, result: HostFormSubmit) => Promise<void>
  onRemove: (id: string) => Promise<void>
  onClose: () => void
}

type FormMode = { type: 'create' } | { type: 'edit'; host: HostConfig }

function HostPickerModalBody({
  hosts,
  connecting,
  connectingHost,
  onConnect,
  onCreate,
  onUpdate,
  onRemove,
  formMode,
  setFormMode,
  pendingDelete,
  setPendingDelete,
  submitting,
  setSubmitting,
  removing,
  setRemoving,
  loading,
  refreshing,
  loadError,
  hasData,
  onRefresh
}: {
  hosts: HostConfig[]
  connecting: boolean
  connectingHost: HostConfig | null
  onConnect: (host: HostConfig) => void
  onCreate: (result: HostFormSubmit) => Promise<void>
  onUpdate: (id: string, result: HostFormSubmit) => Promise<void>
  onRemove: (id: string) => Promise<void>
  formMode: FormMode | null
  setFormMode: React.Dispatch<React.SetStateAction<FormMode | null>>
  pendingDelete: HostConfig | null
  setPendingDelete: React.Dispatch<React.SetStateAction<HostConfig | null>>
  submitting: boolean
  setSubmitting: (submitting: boolean) => void
  removing: boolean
  setRemoving: (removing: boolean) => void
  loading: boolean
  refreshing: boolean
  loadError: string | null
  hasData: boolean
  onRefresh?: () => void
}): React.JSX.Element {
  const { t } = useTranslation()
  const requestClose = useModalClose()
  const [searchTerm, setSearchTerm] = useState('')
  const [commandError, setCommandError] = useState<string | null>(null)
  const removePending = useRef(false)
  const busy = connecting || submitting || removing

  const handleDelete = (host: HostConfig): void => {
    setCommandError(null)
    setPendingDelete(host)
  }

  const confirmDelete = async (): Promise<void> => {
    if (!pendingDelete || removePending.current) return
    const host = pendingDelete
    removePending.current = true
    setRemoving(true)
    setCommandError(null)
    setPendingDelete(null)
    try {
      await onRemove(host.id)
      setFormMode((current) =>
        current?.type === 'edit' && current.host.id === host.id ? null : current
      )
    } catch (error) {
      setCommandError(parseIpcThrownError(error).message || t('hostsPicker.deleteFailed'))
    } finally {
      removePending.current = false
      setRemoving(false)
    }
  }

  const handleFormSubmit = async (result: HostFormSubmit): Promise<void> => {
    const submittedMode = formMode
    if (formMode?.type === 'edit') {
      await onUpdate(formMode.host.id, result)
    } else {
      await onCreate(result)
    }
    setFormMode((current) => (current === submittedMode ? null : current))
  }

  // Both the empty state and the editor panel render the same form; keep a
  // single render path so props cannot drift between the two branches.
  const renderHostForm = (mode: FormMode): React.JSX.Element => (
    <HostForm
      initial={mode.type === 'edit' ? { ...mode.host, id: mode.host.id } : undefined}
      onSubmit={handleFormSubmit}
      onSubmittingChange={setSubmitting}
      onCancel={() => setFormMode(null)}
    />
  )

  const hasHosts = hosts.length > 0

  return (
    <>
      <HostPickerHeader
        busy={busy}
        loading={loading}
        refreshing={refreshing}
        loadError={loadError}
        hasData={hasData}
        commandError={commandError}
        onRefresh={onRefresh}
        onCreate={() => setFormMode({ type: 'create' })}
        onRequestClose={requestClose}
      />

      {!hasData && (loading || loadError) ? null : !hasHosts ? (
        formMode ? (
          <div className={classes('host-form-overlay host-form-overlay-full')}>
            {renderHostForm(formMode)}
          </div>
        ) : (
          <div className={classes('host-empty')}>
            <div className={classes('host-empty-icon-wrap')} aria-hidden="true">
              <FontAwesomeIcon icon={faServer} className={classes('host-empty-icon')} />
            </div>
            <p className={classes('host-empty-title')}>{t('hostsPicker.empty')}</p>
            <p className={classes('host-empty-description')}>{t('hostsPicker.emptyHint')}</p>
          </div>
        )
      ) : (
        <div className={classes('host-picker-body')}>
          <HostPickerHostList
            hosts={hosts}
            searchTerm={searchTerm}
            onSearchChange={setSearchTerm}
            selectedHostId={formMode?.type === 'edit' ? formMode.host.id : null}
            connecting={connecting}
            connectingHost={connectingHost}
            busy={busy}
            onConnect={onConnect}
            onEdit={(host) => setFormMode({ type: 'edit', host })}
            onDelete={handleDelete}
          />

          <main className={classes('host-editor')}>
            {formMode ? (
              renderHostForm(formMode)
            ) : (
              <div className={classes('host-editor-placeholder')}>
                <div className={classes('host-editor-placeholder-icon')} aria-hidden="true">
                  <FontAwesomeIcon icon={faServer} />
                </div>
                <h4 className={classes('host-editor-placeholder-title')}>
                  {t('hostsPicker.selectPromptTitle')}
                </h4>
                <p className={classes('host-editor-placeholder-hint')}>
                  {t('hostsPicker.selectPromptHint')}
                </p>
                <Button
                  type="button"
                  variant="primary"
                  size="small"
                  onClick={() => setFormMode({ type: 'create' })}
                  disabled={busy}
                  startIcon={<FontAwesomeIcon icon={faPlus} />}
                >
                  {t('hosts.new')}
                </Button>
              </div>
            )}
          </main>
        </div>
      )}

      {pendingDelete && (
        <ConfirmModal
          title={t('hosts.delete')}
          message={t('hosts.deleteConfirm', { name: pendingDelete.name })}
          confirmLabel={t('common.confirm')}
          cancelLabel={t('common.cancel')}
          onConfirm={() => void confirmDelete()}
          onCancel={() => setPendingDelete(null)}
        />
      )}
    </>
  )
}

export function HostPickerModal({
  hosts,
  loading = false,
  refreshing = false,
  loadError = null,
  hasData = true,
  onRefresh,
  connecting = false,
  connectingHost = null,
  onConnect,
  onCreate,
  onUpdate,
  onRemove,
  onClose
}: HostPickerModalProps): React.JSX.Element {
  const [formMode, setFormMode] = useState<FormMode | null>(null)
  const [pendingDelete, setPendingDelete] = useState<HostConfig | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const [removing, setRemoving] = useState(false)

  useEffect(() => {
    const onKey = (e: KeyboardEvent): void => {
      // A nested confirmation owns Escape while it is open, and an in-flight
      // save/removal must keep its editing draft.
      if (
        e.key === 'Escape' &&
        formMode &&
        !pendingDelete &&
        !connecting &&
        !submitting &&
        !removing
      )
        setFormMode(null)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [formMode, pendingDelete, connecting, submitting, removing])

  return (
    <ModalShell
      onClose={onClose}
      dialogClassName={classes('host-picker-modal')}
      labelledBy="host-picker-title"
      closeOnEscape={!formMode && !pendingDelete && !connecting && !submitting && !removing}
      closeOnOverlayClick={!connecting && !submitting && !removing}
    >
      <HostPickerModalBody
        hosts={hosts}
        connecting={connecting}
        connectingHost={connectingHost}
        onConnect={onConnect}
        onCreate={onCreate}
        onUpdate={onUpdate}
        onRemove={onRemove}
        formMode={formMode}
        setFormMode={setFormMode}
        pendingDelete={pendingDelete}
        setPendingDelete={setPendingDelete}
        submitting={submitting}
        setSubmitting={setSubmitting}
        removing={removing}
        setRemoving={setRemoving}
        loading={loading}
        refreshing={refreshing}
        loadError={loadError}
        hasData={hasData}
        onRefresh={onRefresh}
      />
    </ModalShell>
  )
}
