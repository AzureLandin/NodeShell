import styles from './agent.module.css'
import { bindStyles } from '../../ui/class-names'
import { useTranslation } from 'react-i18next'
import { FontAwesomeIcon } from '@fortawesome/react-fontawesome'
import { faArrowUp, faStop } from '@fortawesome/free-solid-svg-icons'
import { Select, type SelectGroup } from '../../ui/select'

const classes = bindStyles(styles)

interface AgentComposerProps {
  input: string
  usable: boolean
  running: boolean
  inputRef: React.RefObject<HTMLTextAreaElement | null>
  onInputChange: (value: string) => void
  onSend: () => void
  onStop: () => void
  groups: SelectGroup[]
  modelValue: string | null
  onModelChange: (value: string) => void
}

/** Auto-resizing prompt input with send/stop and the per-session model picker. */
export function AgentComposer({
  input,
  usable,
  running,
  inputRef,
  onInputChange,
  onSend,
  onStop,
  groups,
  modelValue,
  onModelChange
}: AgentComposerProps): React.JSX.Element {
  const { t } = useTranslation()
  return (
    <div className={classes('agent-composer')}>
      <div className={classes('agent-composer-pill')}>
        <textarea
          ref={inputRef}
          className={classes('agent-input')}
          rows={1}
          value={input}
          placeholder={t('agent.placeholder')}
          aria-label={t('agent.title')}
          disabled={!usable}
          onChange={(e) => onInputChange(e.target.value)}
          onKeyDown={(e) => {
            // Enter sends, Shift+Enter inserts a newline (chat convention).
            if (e.key === 'Enter' && !e.shiftKey && !e.nativeEvent.isComposing) {
              e.preventDefault()
              onSend()
            }
          }}
        />
        {running ? (
          <button
            type="button"
            className={classes('agent-send is-stop')}
            aria-label={t('agent.stop')}
            onClick={onStop}
          >
            <FontAwesomeIcon icon={faStop} />
          </button>
        ) : (
          <button
            type="button"
            className={classes('agent-send')}
            aria-label={t('agent.send')}
            disabled={!usable || input.trim() === ''}
            onClick={onSend}
          >
            <FontAwesomeIcon icon={faArrowUp} />
          </button>
        )}
      </div>
      {groups.length > 0 && modelValue ? (
        <Select
          className={classes('agent-model-select')}
          aria-label={t('agent.model')}
          value={modelValue}
          groups={groups}
          disabled={!usable || running}
          onChange={onModelChange}
        />
      ) : null}
    </div>
  )
}
