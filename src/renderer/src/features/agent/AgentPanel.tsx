import styles from './agent.module.css'
import { bindStyles } from '../../ui/class-names'
import { useEffect, useId, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faEllipsis } from '@fortawesome/free-solid-svg-icons'
import type { PermissionAskEvent, PermissionDecision } from '../../../../shared/types'
import { PermissionModal } from '../permissions'
import { AgentComposer } from './AgentComposer'
import { AgentLog } from './AgentLog'
import { scheduleFrame, type FrameHandle } from './agent-frame'
import { EMPTY_ENTRIES } from './agent-transcript'
import { useAgentRun } from './use-agent-run'
import { useAgentSession } from './use-agent-session'

const classes = bindStyles(styles)

interface AgentPanelProps {
  activeSessionId: string | null
  activeSessionTitle: string | null
  connected: boolean
  onOpenSettings: () => void
  onHide?: () => void
  permissionRequest?: PermissionAskEvent | null
  onPermissionDecide?: (decision: PermissionDecision) => void
}

/**
 * Right-hand assistant bound to the active SSH session. The transcript shown
 * here is the UI's own record: the conversation the model sees lives in the Go
 * service, which drops it when the session closes.
 */
export function AgentPanel({
  activeSessionId,
  activeSessionTitle,
  connected,
  onOpenSettings,
  onHide,
  permissionRequest,
  onPermissionDecide
}: AgentPanelProps): React.JSX.Element {
  const { t } = useTranslation()
  const session = useAgentSession()
  const run = useAgentRun({
    activeSessionId,
    activeSessionTitle,
    connected,
    session
  })
  const [menuOpen, setMenuOpen] = useState(false)
  const menuId = useId()
  const listRef = useRef<HTMLDivElement | null>(null)
  const menuRef = useRef<HTMLDivElement | null>(null)
  const menuTriggerRef = useRef<HTMLButtonElement | null>(null)
  const scrollFrameRef = useRef<FrameHandle | null>(null)

  useEffect(() => {
    if (!menuOpen) return
    const onDoc = (e: MouseEvent): void => {
      if (!menuRef.current?.contains(e.target as Node)) setMenuOpen(false)
    }
    const onKey = (e: KeyboardEvent): void => {
      if (e.key !== 'Escape') return
      setMenuOpen(false)
      menuTriggerRef.current?.focus()
    }
    document.addEventListener('mousedown', onDoc)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onDoc)
      document.removeEventListener('keydown', onKey)
    }
  }, [menuOpen])

  const entries = activeSessionId
    ? (session.transcripts[activeSessionId] ?? EMPTY_ENTRIES)
    : EMPTY_ENTRIES
  const isRunning = activeSessionId ? Boolean(session.running[activeSessionId]) : false

  // Coalesce scroll-to-bottom with streamed updates: at most one layout read
  // and write per frame, and no work at all after unmount.
  useEffect(() => {
    if (scrollFrameRef.current) return
    scrollFrameRef.current = scheduleFrame(() => {
      scrollFrameRef.current = null
      const el = listRef.current
      if (el) el.scrollTop = el.scrollHeight
    })
  }, [entries, isRunning])

  useEffect(
    () => () => {
      scrollFrameRef.current?.cancel()
      scrollFrameRef.current = null
    },
    []
  )

  const {
    input,
    inputRef,
    configured,
    usable,
    groups,
    modelValue,
    onInputChange,
    send,
    stop,
    clear,
    onModelChange
  } = run

  return (
    <div className={classes('agent-panel')}>
      <div className={classes('agent-head')}>
        <h2 className={classes('agent-head-title')}>{t('agent.title')}</h2>
        <div className={classes('agent-head-menu')} ref={menuRef}>
          <button
            type="button"
            ref={menuTriggerRef}
            className={classes('agent-head-action agent-head-more')}
            aria-label={t('agent.menu')}
            aria-haspopup="menu"
            aria-controls={menuId}
            aria-expanded={menuOpen}
            onClick={() => setMenuOpen((v) => !v)}
          >
            <FontAwesomeIcon icon={faEllipsis} aria-hidden />
          </button>
          {menuOpen ? (
            <div id={menuId} className={classes('agent-head-menu-pop')} role="menu">
              <button
                type="button"
                role="menuitem"
                disabled={!activeSessionId || entries.length === 0}
                onClick={() => {
                  clear()
                  setMenuOpen(false)
                }}
              >
                {t('agent.clear')}
              </button>
              {onHide ? (
                <button
                  type="button"
                  role="menuitem"
                  onClick={() => {
                    onHide()
                    setMenuOpen(false)
                  }}
                >
                  {t('agent.hide')}
                </button>
              ) : null}
            </div>
          ) : null}
        </div>
      </div>

      {configured === false && (
        <div className={classes('agent-notice')}>
          <p>{t('agent.notConfigured')}</p>
          <button
            type="button"
            className={classes('btn-secondary btn-sm')}
            onClick={onOpenSettings}
          >
            {t('settings.open')}
          </button>
        </div>
      )}

      <AgentLog entries={entries} running={isRunning} usable={usable} listRef={listRef} />

      {permissionRequest && onPermissionDecide ? (
        <PermissionModal
          variant="inline"
          request={permissionRequest}
          onDecide={onPermissionDecide}
        />
      ) : null}

      <AgentComposer
        input={input}
        usable={usable}
        running={isRunning}
        inputRef={inputRef}
        onInputChange={onInputChange}
        onSend={() => void send()}
        onStop={stop}
        groups={groups}
        modelValue={modelValue}
        onModelChange={onModelChange}
      />
    </div>
  )
}
