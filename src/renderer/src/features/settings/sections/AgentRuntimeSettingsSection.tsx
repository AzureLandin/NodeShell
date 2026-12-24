import styles from '../settings.module.css'
import { bindStyles } from '../../../ui/class-names'
import { useEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type {
  AgentContextCompression,
  AgentThinkingStrength,
  AppSettings
} from '../../../../../shared/types'
import { FormField } from '../../../ui/field'
import { FormFieldset } from '../../../ui/fieldset'
import { FormNumberField } from '../../../ui/number-field'
import { Select } from '../../../ui/select'

const classes = bindStyles(styles)

/** Lower bound of the agent context budget in tokens (0 = unlimited). */
const AGENT_CONTEXT_WINDOW_MIN = 4096
/** Upper bound of the agent context budget in tokens. */
const AGENT_CONTEXT_WINDOW_MAX = 1048576

/**
 * Clamp the estimated context budget the same way the settings store does:
 * 0 stays "unlimited", everything else is clamped into
 * [AGENT_CONTEXT_WINDOW_MIN, AGENT_CONTEXT_WINDOW_MAX].
 */
function clampAgentContextWindow(value: number): number {
  if (!Number.isFinite(value)) return 0
  const rounded = Math.round(value)
  if (rounded === 0) return 0
  return Math.min(AGENT_CONTEXT_WINDOW_MAX, Math.max(AGENT_CONTEXT_WINDOW_MIN, rounded))
}

function normalizeThinkingStrength(value: string | undefined): AgentThinkingStrength {
  if (value === 'low' || value === 'medium' || value === 'high') return value
  return 'auto'
}

function normalizeContextCompression(value: string | undefined): AgentContextCompression {
  return value === 'auto' ? 'auto' : 'off'
}

/**
 * Agent runtime settings. These are global (not per provider), so they live
 * in settings.json and are read and written through the existing settings
 * API — the provider CRUD stays untouched.
 */
export function AgentRuntimeSettingsSection(): React.JSX.Element {
  const { t } = useTranslation()
  const [contextWindow, setContextWindow] = useState<number | null>(0)
  const [thinkingStrength, setThinkingStrength] = useState<AgentThinkingStrength>('auto')
  const [compression, setCompression] = useState<AgentContextCompression>('off')
  const [ready, setReady] = useState(false)
  const [busy, setBusy] = useState(false)
  const [message, setMessage] = useState<string | null>(null)

  const mountedRef = useRef(true)
  // Last values the backend actually accepted. A rejected write rolls the
  // control back to these instead of leaving an unsaved value on screen.
  const confirmedRef = useRef<{
    contextWindow: number
    thinkingStrength: AgentThinkingStrength
    compression: AgentContextCompression
  }>({ contextWindow: 0, thinkingStrength: 'auto', compression: 'off' })
  // Enter followed immediately by blur can commit twice before React paints
  // the busy state; remember the in-flight value to skip the duplicate.
  const contextCommitRef = useRef<number | null>(null)
  // Monotonic sequence so a late reply from an older write cannot update the
  // shared message / busy state out of order.
  const writeSeqRef = useRef(0)

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])

  useEffect(() => {
    void (async () => {
      try {
        const settings = await window.api.settings.get()
        if (!mountedRef.current) return
        const tokens = settings?.agentContextWindow ?? 0
        confirmedRef.current.contextWindow = tokens
        setContextWindow(tokens)
        const strength = normalizeThinkingStrength(settings?.agentThinkingStrength)
        confirmedRef.current.thinkingStrength = strength
        setThinkingStrength(strength)
        const mode = normalizeContextCompression(settings?.agentContextCompression)
        confirmedRef.current.compression = mode
        setCompression(mode)
      } catch (err) {
        if (!mountedRef.current) return
        setMessage(err instanceof Error ? err.message : String(err))
      } finally {
        if (mountedRef.current) setReady(true)
      }
    })()
  }, [])

  /** Persist one field; returns false when the backend rejected the write. */
  const persist = async (patch: Partial<AppSettings>): Promise<boolean> => {
    const seq = ++writeSeqRef.current
    setBusy(true)
    setMessage(null)
    try {
      await window.api.settings.set(patch)
      if (mountedRef.current && seq === writeSeqRef.current)
        setMessage(t('settings.agentRuntimeSaved'))
      return true
    } catch (err) {
      if (mountedRef.current && seq === writeSeqRef.current)
        setMessage(err instanceof Error ? err.message : String(err))
      return false
    } finally {
      if (mountedRef.current && seq === writeSeqRef.current) setBusy(false)
    }
  }

  const commitContextWindow = async (): Promise<void> => {
    if (contextWindow === null || !Number.isFinite(contextWindow)) {
      setContextWindow(confirmedRef.current.contextWindow)
      return
    }
    const next = clampAgentContextWindow(contextWindow)
    if (next === confirmedRef.current.contextWindow) {
      setContextWindow(next)
      return
    }
    if (contextCommitRef.current === next) return
    contextCommitRef.current = next
    const saved = await persist({ agentContextWindow: next })
    if (!mountedRef.current) return
    if (saved) {
      confirmedRef.current.contextWindow = next
      setContextWindow(next)
    } else {
      // A newer edit may have replaced this value while the write was away —
      // only roll back when the rejected value is still what's displayed.
      setContextWindow((current) =>
        current === next ? confirmedRef.current.contextWindow : current
      )
    }
  }

  return (
    <FormFieldset legend={t('settings.agentRuntime')} className={classes('settings-section')}>
      <p className={classes('settings-hint')}>{t('settings.agentRuntimeHint')}</p>

      <FormField label={t('settings.agentContextWindow')}>
        <FormNumberField
          value={contextWindow}
          onValueChange={(next) => {
            contextCommitRef.current = null
            setContextWindow(next)
          }}
          min={0}
          max={AGENT_CONTEXT_WINDOW_MAX}
          allowOutOfRange
          format={{ useGrouping: false }}
          disabled={!ready || busy}
          inputProps={{
            'aria-label': t('settings.agentContextWindow'),
            onBlur: () => void commitContextWindow(),
            onKeyDown: (e) => {
              if (e.key === 'Enter') void commitContextWindow()
            }
          }}
        />
      </FormField>
      <p className={classes('settings-hint')}>{t('settings.agentContextWindowHint')}</p>

      <FormField label={t('settings.agentThinkingStrength')}>
        <Select
          value={thinkingStrength}
          aria-label={t('settings.agentThinkingStrength')}
          disabled={!ready || busy}
          onChange={(v) => {
            const next = normalizeThinkingStrength(v)
            setThinkingStrength(next)
            void (async () => {
              const saved = await persist({ agentThinkingStrength: next })
              if (!mountedRef.current) return
              if (saved) {
                confirmedRef.current.thinkingStrength = next
              } else {
                setThinkingStrength((current) =>
                  current === next ? confirmedRef.current.thinkingStrength : current
                )
              }
            })()
          }}
          options={[
            { value: 'auto', label: t('settings.agentThinkingAuto') },
            { value: 'low', label: t('settings.agentThinkingLow') },
            { value: 'medium', label: t('settings.agentThinkingMedium') },
            { value: 'high', label: t('settings.agentThinkingHigh') }
          ]}
        />
      </FormField>

      <FormField label={t('settings.agentContextCompression')}>
        <Select
          value={compression}
          aria-label={t('settings.agentContextCompression')}
          disabled={!ready || busy}
          onChange={(v) => {
            const next = normalizeContextCompression(v)
            setCompression(next)
            void (async () => {
              const saved = await persist({ agentContextCompression: next })
              if (!mountedRef.current) return
              if (saved) {
                confirmedRef.current.compression = next
              } else {
                setCompression((current) =>
                  current === next ? confirmedRef.current.compression : current
                )
              }
            })()
          }}
          options={[
            { value: 'off', label: t('settings.agentCompressionOff') },
            { value: 'auto', label: t('settings.agentCompressionAuto') }
          ]}
        />
      </FormField>

      {message && <p className={classes('mcp-register-message')}>{message}</p>}
    </FormFieldset>
  )
}
