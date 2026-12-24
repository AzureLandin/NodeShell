import styles from './sftp.module.css'
import { bindStyles } from '../../ui/class-names'
import { lazy, Suspense, useEffect, useId, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faFolder } from '@fortawesome/free-solid-svg-icons'
import { isEditableTextFile } from '../../../../shared/editable-text'
import { ConfirmModal } from '../../ui/ConfirmModal'
import { useSessionLifetime } from '../../ui/use-session-lifetime'
import type { SftpEntry } from './sftp-format'
import { SftpContextMenu } from './SftpContextMenu'
import { SftpEntryRow } from './SftpEntryRow'
import { useSftpCommands } from './useSftpCommands'
import { useSftpDirectory } from './useSftpDirectory'
import { useSftpDragDrop } from './useSftpDragDrop'

const classes = bindStyles(styles)

// Keep the CodeMirror editor out of the initial SFTP chunk; it is requested
// only when the user actually opens a text file for editing.
const SftpTextEditorModal = lazy(() =>
  import('./SftpTextEditorModal').then((module) => ({ default: module.SftpTextEditorModal }))
)

interface SftpPanelProps {
  sessionId: string | null
  connected: boolean
  expanded: boolean
  onToggle: () => void
}

export function SftpPanel({
  sessionId,
  connected,
  expanded,
  onToggle
}: SftpPanelProps): React.JSX.Element {
  const { t } = useTranslation()
  const panelBodyId = useId()
  const [menu, setMenu] = useState<{ x: number; y: number; entry: SftpEntry } | null>(null)
  const menuFocusRef = useRef<HTMLElement | null>(null)
  const { isCurrent, currentGeneration } = useSessionLifetime(sessionId, connected)

  const {
    cwd,
    pathDraft,
    entries,
    loading,
    error,
    selectedPath,
    setPathDraft,
    setSelectedPath,
    setError,
    refresh,
    openDir,
    commitPath
  } = useSftpDirectory({
    sessionId,
    connected,
    expanded,
    isCurrent,
    currentGeneration
  })

  const {
    deleteTarget,
    editTarget,
    setDeleteTarget,
    setEditTarget,
    createDirectory,
    renameEntry,
    requestDelete,
    confirmDelete,
    chooseUpload,
    downloadEntry,
    openEditor,
    activateEntry
  } = useSftpCommands({
    sessionId,
    connected,
    cwd,
    selectedPath,
    refresh,
    openDir,
    setError,
    setSelectedPath,
    isCurrent,
    currentGeneration
  })

  const { dragOver, handleDragEnter, handleDragLeave, handleDragOver, handleDrop } =
    useSftpDragDrop({
      sessionId,
      connected,
      cwd,
      setError,
      isCurrent,
      currentGeneration
    })

  useEffect(() => {
    // A menu target belongs to the listing's session and visibility lifetime.
    setMenu(null)
  }, [expanded, connected, sessionId])

  const openEntryMenu = (entry: SftpEntry, e: React.MouseEvent): void => {
    e.preventDefault()
    e.stopPropagation()
    setSelectedPath(entry.path)
    menuFocusRef.current =
      e.currentTarget instanceof HTMLButtonElement
        ? e.currentTarget
        : e.currentTarget.querySelector('button')
    setMenu({ x: e.clientX, y: e.clientY, entry })
  }

  return (
    <div className={classes(`sftp-panel glass${expanded ? ' sftp-panel-expanded' : ''}`)}>
      <button
        type="button"
        className={classes('sftp-panel-toggle')}
        onClick={onToggle}
        aria-expanded={expanded}
        aria-controls={panelBodyId}
      >
        <span className={classes('sftp-panel-chevron')} aria-hidden>
          {expanded ? '▾' : '▴'}
        </span>
        <span className={classes('sftp-panel-title')}>{t('sftp.title')}</span>
        {connected && (
          <span className={classes('sftp-status-dot')} title={t('sftp.connected')} aria-hidden />
        )}
      </button>

      <div
        id={panelBodyId}
        className={classes('sftp-panel-collapse')}
        aria-hidden={!expanded}
        inert={!expanded ? true : undefined}
      >
        <div className={classes('sftp-panel-collapse-inner')}>
          <div
            className={classes(`sftp-panel-body${dragOver ? ' sftp-panel-body-dragover' : ''}`)}
            onDragEnter={handleDragEnter}
            onDragLeave={handleDragLeave}
            onDragOver={handleDragOver}
            onDrop={(e) => void handleDrop(e)}
          >
            {dragOver && connected && sessionId && (
              <div className={classes('sftp-drop-overlay')} aria-hidden>
                <p>{t('sftp.dropToUpload')}</p>
              </div>
            )}
            {!connected || !sessionId ? (
              <div className={classes('sftp-placeholder')}>
                <FontAwesomeIcon
                  icon={faFolder}
                  className={classes('sftp-placeholder-icon')}
                  aria-hidden
                />
                <p className={classes('sftp-empty')}>{t('sftp.needSession')}</p>
              </div>
            ) : (
              <>
                <div className={classes('sftp-path-bar')}>
                  <input
                    type="text"
                    className={classes('sftp-path-input')}
                    value={pathDraft}
                    spellCheck={false}
                    autoComplete="off"
                    aria-label={t('sftp.path')}
                    onChange={(e) => setPathDraft(e.target.value)}
                    onBlur={() => void commitPath()}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault()
                        void commitPath()
                      } else if (e.key === 'Escape') {
                        e.preventDefault()
                        setPathDraft(cwd)
                      }
                    }}
                  />
                </div>
                <div className={classes('sftp-toolbar')}>
                  <div className={classes('sftp-toolbar-group')}>
                    <button
                      type="button"
                      className={classes('btn-secondary btn-sm')}
                      onClick={() => void openDir('..')}
                      title={t('sftp.up')}
                    >
                      {t('sftp.up')}
                    </button>
                    <button
                      type="button"
                      className={classes('btn-secondary btn-sm')}
                      onClick={() => void refresh()}
                      disabled={loading}
                    >
                      {t('sftp.refresh')}
                    </button>
                  </div>
                  <div className={classes('sftp-toolbar-group')}>
                    <button
                      type="button"
                      className={classes('btn-primary btn-sm')}
                      onClick={() => void chooseUpload()}
                    >
                      {t('sftp.upload')}
                    </button>
                    <button
                      type="button"
                      className={classes('btn-secondary btn-sm')}
                      onClick={() => void createDirectory()}
                    >
                      {t('sftp.mkdir')}
                    </button>
                  </div>
                </div>

                {error && (
                  <p className={classes('sftp-error')} role="alert">
                    {error}
                  </p>
                )}

                <div className={classes('sftp-browser')}>
                  <div className={classes('sftp-list-header')} aria-hidden>
                    <span className={classes('sftp-col-name')}>{t('sftp.colName')}</span>
                    <span className={classes('sftp-col-size')}>{t('sftp.colSize')}</span>
                    <span className={classes('sftp-col-mtime')}>{t('sftp.colModified')}</span>
                  </div>

                  {loading && entries.length === 0 ? (
                    <div className={classes('sftp-placeholder sftp-placeholder-inline')}>
                      <p className={classes('sftp-empty')}>{t('sftp.loading')}</p>
                    </div>
                  ) : entries.length === 0 ? (
                    <div className={classes('sftp-placeholder sftp-placeholder-inline')}>
                      <p className={classes('sftp-empty')}>{t('sftp.emptyDir')}</p>
                    </div>
                  ) : (
                    <ul className={classes(`sftp-list${loading ? ' sftp-list-loading' : ''}`)}>
                      {entries.map((entry) => (
                        <SftpEntryRow
                          key={entry.path}
                          entry={entry}
                          selected={selectedPath === entry.path}
                          onSelect={setSelectedPath}
                          onActivate={activateEntry}
                          onContextMenu={openEntryMenu}
                        />
                      ))}
                    </ul>
                  )}
                </div>
              </>
            )}
          </div>
        </div>
      </div>

      <SftpContextMenu
        open={menu !== null}
        x={menu?.x ?? 0}
        y={menu?.y ?? 0}
        canEdit={Boolean(menu && !menu.entry.isDirectory && isEditableTextFile(menu.entry.name))}
        canDownload={Boolean(menu && !menu.entry.isDirectory)}
        onEdit={() => {
          if (menu) openEditor(menu.entry)
        }}
        onDownload={() => {
          if (menu) void downloadEntry(menu.entry)
        }}
        onRename={() => {
          if (menu) void renameEntry(menu.entry)
        }}
        onDelete={() => {
          if (menu) requestDelete(menu.entry)
        }}
        onClose={() => setMenu(null)}
        finalFocus={
          editTarget || deleteTarget
            ? false
            : () => (menuFocusRef.current?.isConnected ? menuFocusRef.current : false)
        }
      />

      {deleteTarget && (
        <ConfirmModal
          title={t('sftp.delete')}
          message={t('sftp.deleteConfirm', { name: deleteTarget.name })}
          confirmLabel={t('sftp.delete')}
          onConfirm={() => void confirmDelete()}
          onCancel={() => setDeleteTarget(null)}
        />
      )}

      {editTarget && sessionId && connected && editTarget.sessionId === sessionId && (
        <Suspense fallback={null}>
          <SftpTextEditorModal
            sessionId={sessionId}
            target={editTarget}
            onClose={() => setEditTarget(null)}
          />
        </Suspense>
      )}
    </div>
  )
}
