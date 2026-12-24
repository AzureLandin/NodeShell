import { useEffect, useLayoutEffect, useRef, useState } from 'react'
import type { Dispatch, SetStateAction } from 'react'
import { useTranslation } from 'react-i18next'
import type { SessionLifetime } from '../../ui/use-session-lifetime'
import { errorMessage } from './sftp-format'

type SessionGuards = Pick<SessionLifetime, 'isCurrent' | 'currentGeneration'>

interface SftpDragDropOptions extends SessionGuards {
  sessionId: string | null
  connected: boolean
  cwd: string
  setError: Dispatch<SetStateAction<string | null>>
}

export interface SftpDragDropController {
  dragOver: boolean
  handleDragEnter: (e: React.DragEvent) => void
  handleDragLeave: (e: React.DragEvent) => void
  handleDragOver: (e: React.DragEvent) => void
  handleDrop: (e: React.DragEvent) => Promise<void>
}

/**
 * File drop handling for the SFTP panel.
 *
 * Native Wails drops arrive as absolute-path events and upload through
 * `files.onDrop`; the Electron/DOM fallback resolves paths from File objects
 * only when native drops are unavailable.
 */
export function useSftpDragDrop({
  sessionId,
  connected,
  cwd,
  setError,
  isCurrent,
  currentGeneration
}: SftpDragDropOptions): SftpDragDropController {
  const { t } = useTranslation()
  const [dragOver, setDragOver] = useState(false)
  const dragDepthRef = useRef(0)
  const cwdRef = useRef(cwd)
  cwdRef.current = cwd

  useLayoutEffect(() => {
    setDragOver(false)
    dragDepthRef.current = 0
  }, [sessionId, connected])

  // Native file drops (Wails OnFileDrop) arrive as events with absolute
  // paths — the DOM File objects carry none. The upload targets the session
  // that is current when the drop lands.
  useEffect(() => {
    if (!window.api.files.onDrop) return
    return window.api.files.onDrop((paths) => {
      if (!sessionId || !connected || paths.length === 0) return
      const generation = currentGeneration()
      setError(null)
      void (async () => {
        try {
          await window.api.transfer.enqueueUpload(sessionId, cwdRef.current, paths)
        } catch (e) {
          if (isCurrent(sessionId, generation)) setError(errorMessage(e, t('sftp.error')))
        }
      })()
    })
  }, [sessionId, connected, t, setError, isCurrent, currentGeneration])

  const resetDrag = (): void => {
    dragDepthRef.current = 0
    setDragOver(false)
  }

  const handleDragEnter = (e: React.DragEvent): void => {
    if (!sessionId || !connected) return
    e.preventDefault()
    dragDepthRef.current += 1
    if (e.dataTransfer.types.includes('Files')) setDragOver(true)
  }

  const handleDragLeave = (e: React.DragEvent): void => {
    e.preventDefault()
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1)
    if (dragDepthRef.current === 0) setDragOver(false)
  }

  const handleDragOver = (e: React.DragEvent): void => {
    if (!sessionId || !connected) return
    e.preventDefault()
    e.dataTransfer.dropEffect = 'copy'
  }

  const handleDrop = async (e: React.DragEvent): Promise<void> => {
    e.preventDefault()
    resetDrag()
    if (!sessionId || !connected) return
    // With native drops (Wails) the paths arrive via files.onDrop; the DOM
    // drop carries pathless File objects, so only the Electron path resolves
    // them here.
    if (window.api.files.onDrop) return

    const files = Array.from(e.dataTransfer.files)
    const paths: string[] = []
    for (const file of files) {
      try {
        const path = window.api.files.getPathForFile(file)
        if (path) paths.push(path)
      } catch {
        /* skip unreadable entries (e.g. some folder drops) */
      }
    }
    if (paths.length === 0) {
      setError(t('sftp.dropFilesOnly'))
      return
    }

    setError(null)
    const generation = currentGeneration()
    try {
      await window.api.transfer.enqueueUpload(sessionId, cwd, paths)
    } catch (err) {
      if (isCurrent(sessionId, generation)) setError(errorMessage(err, t('sftp.error')))
    }
  }

  return { dragOver, handleDragEnter, handleDragLeave, handleDragOver, handleDrop }
}
