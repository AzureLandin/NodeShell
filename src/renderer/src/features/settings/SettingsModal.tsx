import styles from './settings.module.css'
import { bindStyles } from '../../ui/class-names'
import { useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { AppSettings } from '../../../../shared/types'
import { IconButton } from '../../ui/icon-button'
import { ModalShell, useModalClose } from '../../ui/ModalShell'
import { AgentRuntimeSettingsSection } from './sections/AgentRuntimeSettingsSection'
import { AgentSettingsSection } from './sections/AgentSettingsSection'
import { GeneralSettingsSection } from './sections/GeneralSettingsSection'
import { McpSettingsSection } from './sections/McpSettingsSection'

const classes = bindStyles(styles)

/** Non-sensitive preferences owned by useAppSettings; grouped to avoid prop drilling. */
type SettingsValues = Required<
  Pick<
    AppSettings,
    | 'language'
    | 'themePreference'
    | 'terminalFontFamily'
    | 'terminalFontSize'
    | 'mcpIdleTimeoutMinutes'
    | 'mcpMaxSessions'
    | 'mcpPermissionMode'
    | 'permissionPolicy'
  >
>

type SettingKey = keyof SettingsValues

interface SettingsModalProps {
  values: SettingsValues
  onChange: <K extends SettingKey>(key: K, value: SettingsValues[K]) => void
  onClose: () => void
}

type SettingsPage = 'index' | 'general' | 'agent' | 'mcp'

function SettingsModalBody({
  values,
  onChange
}: Omit<SettingsModalProps, 'onClose'>): React.JSX.Element {
  const { t } = useTranslation()
  const requestClose = useModalClose()
  const [page, setPage] = useState<SettingsPage>('index')

  const title =
    page === 'general'
      ? t('settings.navGeneral')
      : page === 'agent'
        ? t('settings.navAgent')
        : page === 'mcp'
          ? t('settings.navMcp')
          : t('settings.title')

  return (
    <div className={classes('settings-shell')}>
      <div className={classes('settings-modal-header')}>
        {page !== 'index' ? (
          <button
            type="button"
            className={classes('settings-modal-back')}
            aria-label={t('settings.back')}
            onClick={() => setPage('index')}
          >
            <svg
              className={classes('settings-modal-back-icon')}
              viewBox="0 0 8 12"
              aria-hidden="true"
            >
              <path
                d="M6.25 1.5L1.75 6L6.25 10.5"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.75"
                strokeLinecap="round"
                strokeLinejoin="round"
              />
            </svg>
          </button>
        ) : null}
        <h3 id="settings-modal-title" className={classes('modal-title')}>
          {title}
        </h3>
        <IconButton
          type="button"
          className={classes('settings-modal-close')}
          aria-label={t('common.dismiss')}
          onClick={requestClose}
        >
          ×
        </IconButton>
      </div>

      {page === 'index' ? (
        <nav className={classes('settings-nav')} aria-label={t('settings.title')}>
          <button
            type="button"
            className={classes('settings-nav-row')}
            aria-label={t('settings.navGeneral')}
            onClick={() => setPage('general')}
          >
            <span className={classes('settings-nav-copy')}>
              <span className={classes('settings-nav-title')}>{t('settings.navGeneral')}</span>
              <span className={classes('settings-nav-hint')}>{t('settings.navGeneralHint')}</span>
            </span>
            <span className={classes('settings-nav-chevron')} aria-hidden="true" />
          </button>
          <button
            type="button"
            className={classes('settings-nav-row')}
            aria-label={t('settings.navAgent')}
            onClick={() => setPage('agent')}
          >
            <span className={classes('settings-nav-copy')}>
              <span className={classes('settings-nav-title')}>{t('settings.navAgent')}</span>
              <span className={classes('settings-nav-hint')}>{t('settings.navAgentHint')}</span>
            </span>
            <span className={classes('settings-nav-chevron')} aria-hidden="true" />
          </button>
          <button
            type="button"
            className={classes('settings-nav-row')}
            aria-label={t('settings.navMcp')}
            onClick={() => setPage('mcp')}
          >
            <span className={classes('settings-nav-copy')}>
              <span className={classes('settings-nav-title')}>{t('settings.navMcp')}</span>
              <span className={classes('settings-nav-hint')}>{t('settings.navMcpHint')}</span>
            </span>
            <span className={classes('settings-nav-chevron')} aria-hidden="true" />
          </button>
        </nav>
      ) : page === 'general' ? (
        <GeneralSettingsSection
          language={values.language}
          themePreference={values.themePreference}
          terminalFontFamily={values.terminalFontFamily}
          terminalFontSize={values.terminalFontSize}
          permissionPolicy={values.permissionPolicy}
          onLanguageChange={(language) => onChange('language', language)}
          onThemePreferenceChange={(theme) => onChange('themePreference', theme)}
          onTerminalFontFamilyChange={(family) => onChange('terminalFontFamily', family)}
          onTerminalFontSizeChange={(size) => onChange('terminalFontSize', size)}
          onPermissionPolicyChange={(policy) => onChange('permissionPolicy', policy)}
        />
      ) : page === 'agent' ? (
        <div className={classes('settings-page')}>
          <AgentSettingsSection />
          <AgentRuntimeSettingsSection />
        </div>
      ) : (
        <McpSettingsSection
          mcpIdleTimeoutMinutes={values.mcpIdleTimeoutMinutes}
          mcpMaxSessions={values.mcpMaxSessions}
          mcpPermissionMode={values.mcpPermissionMode}
          onMcpIdleTimeoutMinutesChange={(minutes) => onChange('mcpIdleTimeoutMinutes', minutes)}
          onMcpMaxSessionsChange={(max) => onChange('mcpMaxSessions', max)}
          onMcpPermissionModeChange={(mode) => onChange('mcpPermissionMode', mode)}
        />
      )}
    </div>
  )
}

export function SettingsModal(props: SettingsModalProps): React.JSX.Element {
  const { onClose, ...bodyProps } = props

  return (
    <ModalShell
      onClose={onClose}
      dialogClassName={classes('settings-modal')}
      labelledBy="settings-modal-title"
      motion="simple"
    >
      <SettingsModalBody {...bodyProps} />
    </ModalShell>
  )
}
