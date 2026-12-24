import styles from './agent.module.css'
import { bindStyles } from '../../ui/class-names'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faTerminal } from '@fortawesome/free-solid-svg-icons'
import { AgentToolCall } from './AgentToolCall'
import { LazyAgentMarkdown } from './LazyAgentMarkdown'
import type { AgentEntry } from './agent-transcript'

export type { AgentEntry } from './agent-transcript'

const classes = bindStyles(styles)

interface AgentLogProps {
  entries: AgentEntry[]
  running: boolean
  usable: boolean
  listRef: React.RefObject<HTMLDivElement | null>
}

/**
 * Consecutive tool calls become one Codex-style stack so a burst of bash/sftp
 * work reads as a single action list, not a row of separate pills.
 */
function renderEntries(entries: AgentEntry[]): React.ReactNode[] {
  const nodes: React.ReactNode[] = []
  let i = 0
  while (i < entries.length) {
    const entry = entries[i]
    if (entry.kind === 'tool') {
      const tools: Extract<AgentEntry, { kind: 'tool' }>[] = []
      while (i < entries.length && entries[i].kind === 'tool') {
        tools.push(entries[i] as Extract<AgentEntry, { kind: 'tool' }>)
        i += 1
      }
      nodes.push(
        <div key={tools[0].id} className={classes('agent-tool-stack')}>
          {tools.map((tool) => (
            <AgentToolCall
              key={tool.id}
              name={tool.name}
              summary={tool.summary}
              ok={tool.ok}
              detail={tool.detail}
            />
          ))}
        </div>
      )
      continue
    }
    if (entry.kind === 'notice') {
      nodes.push(
        <p key={entry.id} className={classes(`agent-notice-line is-${entry.tone}`)}>
          {entry.text}
        </p>
      )
    } else {
      nodes.push(
        <div key={entry.id} className={classes(`agent-msg is-${entry.kind}`)}>
          {entry.kind === 'user' ? (
            <p className={classes('agent-msg-text')}>{entry.text}</p>
          ) : (
            <LazyAgentMarkdown text={entry.text} />
          )}
        </div>
      )
    }
    i += 1
  }
  return nodes
}

/** Scrollable transcript: placeholder, streamed entries and the working hint. */
export function AgentLog({ entries, running, usable, listRef }: AgentLogProps): React.JSX.Element {
  const { t } = useTranslation()
  return (
    <div className={classes('agent-log')} ref={listRef}>
      {entries.length === 0 && (
        <div className={classes('agent-empty')}>
          <div className={classes('agent-empty-icon')} aria-hidden>
            <FontAwesomeIcon icon={faTerminal} />
          </div>
          <p>{!usable ? t('agent.needSession') : t('agent.empty')}</p>
        </div>
      )}
      {renderEntries(entries)}
      {running && (
        <div className={classes('agent-typing')} aria-live="polite">
          <span className={classes('agent-typing-dots')} aria-hidden>
            <i />
            <i />
            <i />
          </span>
          <span>{t('agent.working')}</span>
        </div>
      )}
    </div>
  )
}
