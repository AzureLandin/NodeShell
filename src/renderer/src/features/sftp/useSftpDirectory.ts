import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import type { Dispatch, SetStateAction } from 'react'
import type { SessionLifetime } from '../../ui/use-session-lifetime'
import { atDirectory, errorMessage, uploadTouchesDirectory, type SftpEntry } from './sftp-format'

type SessionGuards = Pick<SessionLifetime, 'isCurrent' | 'currentGeneration'>

interface SftpDirectoryOptions extends SessionGuards {
  sessionId: string | null
  connected: boolean
  expanded: boolean
}

export interface SftpDirectoryState {
  cwd: string
  pathDraft: string
  entries: SftpEntry[]
  loading: boolean
  error: string | null
  selectedPath: string | null
}

export interface SftpDirectoryController extends SftpDirectoryState {
  setPathDraft: Dispatch<SetStateAction<string>>
  setSelectedPath: Dispatch<SetStateAction<string | null>>
  setError: Dispatch<SetStateAction<string | null>>
  refresh: () => Promise<void>
  openDir: (path: string) => Promise<void>
  commitPath: () => Promise<void>
}

/**
 * Owns the SFTP listing and directory navigation.
 *
 * Backend `chdir` mutates session cwd, so directory work is serialized and
 * stale results are ignored using both the session lifetime and a request
 * generation. Upload completion refreshes are coalesced to one immediate and
 * at most one trailing listing per burst.
 */
export function useSftpDirectory({
  sessionId,
  connected,
  expanded,
  isCurrent,
  currentGeneration
}: SftpDirectoryOptions): SftpDirectoryController {
  const { t } = useTranslation()
  const [cwd, setCwd] = useState('/')
  const [pathDraft, setPathDraft] = useState('/')
  const [entries, setEntries] = useState<SftpEntry[]>([])
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [selectedPath, setSelectedPath] = useState<string | null>(null)
  /** Session id whose listing is currently cached in UI state. */
  const loadedForSessionRef = useRef<string | null>(null)
  const requestGenRef = useRef(0)
  const directoryWork = useRef<Promise<void>>(Promise.resolve())
  // A burst of upload completions in the current directory should not queue
  // one listing per task. One refresh cycle runs at a time; completions landing
  // while either the leading or trailing refresh is in flight coalesce into one
  // more trailing listing.
  const uploadRefreshActive = useRef(false)
  const uploadRefreshQueued = useRef(false)
  const cwdRef = useRef(cwd)
  cwdRef.current = cwd

  useLayoutEffect(() => {
    directoryWork.current = Promise.resolve()
    loadedForSessionRef.current = null
    setEntries([])
    setCwd('/')
    setPathDraft('/')
    setSelectedPath(null)
    setLoading(false)
    setError(null)
    uploadRefreshActive.current = false
    uploadRefreshQueued.current = false
    return () => {
      requestGenRef.current += 1
    }
  }, [sessionId, connected])

  // chdir mutates backend cwd. Serialize directory work within this session;
  // an IPC already sent cannot be cancelled here.
  const enqueueDirectory = useCallback((work: () => Promise<void>): Promise<void> => {
    const next = directoryWork.current.then(work, work)
    directoryWork.current = next
    return next
  }, [])

  const refresh = useCallback(async (): Promise<void> => {
    const generation = currentGeneration()
    if (!sessionId || !connected || !isCurrent(sessionId, generation)) return
    const gen = ++requestGenRef.current
    const forSession = sessionId
    setLoading(true)
    setError(null)
    return enqueueDirectory(async () => {
      if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
      try {
        const [path, list] = await Promise.all([
          window.api.sftp.cwd(forSession),
          window.api.sftp.list(forSession)
        ])
        if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
        setCwd(path)
        setPathDraft(path)
        setEntries(list)
        loadedForSessionRef.current = forSession
      } catch (e) {
        if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
        setError(errorMessage(e, t('sftp.error')))
      } finally {
        if (isCurrent(forSession, generation) && gen === requestGenRef.current) setLoading(false)
      }
    })
  }, [sessionId, connected, t, enqueueDirectory, isCurrent, currentGeneration])

  // Load once per session when panel is shown; keep cache across collapse/expand.
  useEffect(() => {
    if (!connected || !sessionId) return
    if (expanded && loadedForSessionRef.current !== sessionId) {
      void refresh()
    }
  }, [expanded, connected, sessionId, refresh])

  const openDir = async (name: string): Promise<void> => {
    const generation = currentGeneration()
    if (!sessionId || !isCurrent(sessionId, generation)) return
    const gen = ++requestGenRef.current
    const forSession = sessionId
    const target = atDirectory(cwd, name)
    setLoading(true)
    setError(null)
    setSelectedPath(null)
    return enqueueDirectory(async () => {
      // A later refresh must observe this requested cwd, rather than discard
      // a navigation that has not reached IPC yet.
      if (!isCurrent(forSession, generation)) return
      try {
        const path = await window.api.sftp.chdir(forSession, target)
        if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
        const list = await window.api.sftp.list(forSession)
        if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
        setCwd(path)
        setPathDraft(path)
        setEntries(list)
        loadedForSessionRef.current = forSession
      } catch (e) {
        if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
        setError(errorMessage(e, t('sftp.error')))
        setPathDraft(cwd)
        // An earlier queued navigation may already have changed backend cwd.
        // Reconcile it after a failed later navigation instead of showing the
        // old listing under a directory that backend commands no longer use.
        try {
          const [path, list] = await Promise.all([
            window.api.sftp.cwd(forSession),
            window.api.sftp.list(forSession)
          ])
          if (!isCurrent(forSession, generation) || gen !== requestGenRef.current) return
          setCwd(path)
          setPathDraft(path)
          setEntries(list)
          loadedForSessionRef.current = forSession
        } catch {
          // Keep the original navigation error and the last displayed snapshot.
        }
      } finally {
        if (isCurrent(forSession, generation) && gen === requestGenRef.current) setLoading(false)
      }
    })
  }

  const commitPath = async (): Promise<void> => {
    const next = pathDraft.trim()
    if (!next || next === cwd) {
      setPathDraft(cwd)
      return
    }
    await openDir(next)
  }

  // Listen for completed transfer tasks for the current session to refresh file listing.
  useEffect(() => {
    if (!window.api.transfer?.onTask) return
    return window.api.transfer.onTask((task) => {
      if (
        connected &&
        task.state === 'succeeded' &&
        task.sessionId === sessionId &&
        task.direction === 'upload' &&
        uploadTouchesDirectory(task.remotePath, cwdRef.current)
      ) {
        if (uploadRefreshActive.current) {
          uploadRefreshQueued.current = true
          return
        }
        const generation = currentGeneration()
        uploadRefreshActive.current = true
        uploadRefreshQueued.current = false
        void (async () => {
          try {
            do {
              uploadRefreshQueued.current = false
              await refresh()
              if (!isCurrent(sessionId, generation)) return
            } while (uploadRefreshQueued.current)
          } finally {
            if (isCurrent(sessionId, generation)) {
              uploadRefreshActive.current = false
              uploadRefreshQueued.current = false
            }
          }
        })()
      }
    })
  }, [sessionId, connected, refresh, isCurrent, currentGeneration])

  return {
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
  }
}
