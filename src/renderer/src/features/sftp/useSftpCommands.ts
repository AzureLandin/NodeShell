import { useLayoutEffect, useState } from 'react'
import type { Dispatch, SetStateAction } from 'react'
import { useTranslation } from 'react-i18next'
import { isEditableTextFile, MAX_EDITABLE_TEXT_BYTES } from '../../../../shared/editable-text'
import type { SessionLifetime } from '../../ui/use-session-lifetime'
import { atDirectory, errorMessage, type SftpEntry } from './sftp-format'
import type { SftpTextEditorTarget } from './SftpTextEditorModal'

type SessionGuards = Pick<SessionLifetime, 'isCurrent' | 'currentGeneration'>

export type SftpEditTarget = SftpTextEditorTarget & { sessionId: string }

interface SftpCommandsOptions extends SessionGuards {
  sessionId: string | null
  connected: boolean
  cwd: string
  selectedPath: string | null
  refresh: () => Promise<void>
  openDir: (path: string) => Promise<void>
  setError: Dispatch<SetStateAction<string | null>>
  setSelectedPath: Dispatch<SetStateAction<string | null>>
}

export interface SftpCommandsState {
  deleteTarget: SftpEntry | null
  editTarget: SftpEditTarget | null
}

export interface SftpCommandsController extends SftpCommandsState {
  setDeleteTarget: Dispatch<SetStateAction<SftpEntry | null>>
  setEditTarget: Dispatch<SetStateAction<SftpEditTarget | null>>
  createDirectory: () => Promise<void>
  renameEntry: (entry: SftpEntry) => Promise<void>
  requestDelete: (entry: SftpEntry) => void
  confirmDelete: () => Promise<void>
  chooseUpload: () => Promise<void>
  downloadEntry: (entry: SftpEntry) => Promise<void>
  openEditor: (entry: SftpEntry) => void
  activateEntry: (entry: SftpEntry) => void
}

/** File commands and editor/delete targets for the current SFTP listing. */
export function useSftpCommands({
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
}: SftpCommandsOptions): SftpCommandsController {
  const { t } = useTranslation()
  const [deleteTarget, setDeleteTarget] = useState<SftpEntry | null>(null)
  const [editTarget, setEditTarget] = useState<SftpEditTarget | null>(null)

  useLayoutEffect(() => {
    setDeleteTarget(null)
    setEditTarget(null)
  }, [sessionId, connected])

  const createDirectory = async (): Promise<void> => {
    if (!sessionId) return
    const generation = currentGeneration()
    const name = window.prompt(t('sftp.mkdirPrompt'))
    if (!name?.trim()) return
    try {
      await window.api.sftp.mkdir(sessionId, atDirectory(cwd, name.trim()))
      if (!isCurrent(sessionId, generation)) return
      await refresh()
    } catch (e) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
    }
  }

  const renameEntry = async (entry: SftpEntry): Promise<void> => {
    if (!sessionId) return
    const generation = currentGeneration()
    const name = window.prompt(t('sftp.renamePrompt'), entry.name)
    if (!name?.trim() || name === entry.name) return
    try {
      await window.api.sftp.rename(sessionId, entry.path, atDirectory(cwd, name.trim()))
      if (!isCurrent(sessionId, generation)) return
      await refresh()
    } catch (e) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
    }
  }

  const requestDelete = (entry: SftpEntry): void => {
    if (!sessionId) return
    setDeleteTarget(entry)
  }

  const confirmDelete = async (): Promise<void> => {
    if (!sessionId || !deleteTarget) return
    const generation = currentGeneration()
    const entry = deleteTarget
    setDeleteTarget(null)
    try {
      await window.api.sftp.remove(sessionId, entry.path)
      if (!isCurrent(sessionId, generation)) return
      if (selectedPath === entry.path) setSelectedPath(null)
      await refresh()
    } catch (e) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
    }
  }

  const chooseUpload = async (): Promise<void> => {
    if (!sessionId) return
    const generation = currentGeneration()
    try {
      await window.api.transfer.chooseUploadFiles(sessionId, cwd)
    } catch (e) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
    }
  }

  const downloadEntry = async (entry: SftpEntry): Promise<void> => {
    if (!sessionId || entry.isDirectory) return
    const generation = currentGeneration()
    try {
      await window.api.transfer.chooseDownloadTarget(sessionId, entry.path, entry.name)
    } catch (e) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
    }
  }

  const openEditor = (entry: SftpEntry): void => {
    if (!sessionId || entry.isDirectory || !isEditableTextFile(entry.name)) return
    if (entry.size > MAX_EDITABLE_TEXT_BYTES) {
      setError(t('sftp.editTooLarge'))
      return
    }
    setError(null)
    setEditTarget({ name: entry.name, remotePath: entry.path, sessionId })
  }

  const activateEntry = (entry: SftpEntry): void => {
    if (entry.isDirectory) {
      void openDir(entry.path)
      return
    }
    if (isEditableTextFile(entry.name)) {
      openEditor(entry)
      return
    }
    void downloadEntry(entry)
  }

  return {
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
  }
}
