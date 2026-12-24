import { formatBytes } from '../../../../shared/format-bytes'

export interface SftpEntry {
  name: string
  path: string
  isDirectory: boolean
  size: number
  modifyTime: number
}

/** Listing size: spaced units, one decimal, capped at GB (directories use '—'). */
export function formatSize(bytes: number): string {
  return formatBytes(bytes, { fixedPrecision: true })
}

export function formatTime(ms: number): string {
  if (!ms) return '—'
  try {
    return new Date(ms).toLocaleString(undefined, {
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit'
    })
  } catch {
    return '—'
  }
}

export function atDirectory(directory: string, path: string): string {
  return path.startsWith('/') ? path : `${directory.replace(/\/$/, '')}/${path}`
}

/**
 * Whether an upload completion affects the directory currently listed.
 *
 * Upload tasks report the full remote file path (`remotePath` is joined with
 * the file name). Older/partial payloads may carry the directory itself or
 * omit `remotePath`, so those keep refreshing. Comparison is exact per path
 * segment to avoid matching siblings such as `/home/user2` for `/home/user`.
 */
export function uploadTouchesDirectory(remotePath: string | undefined, directory: string): boolean {
  if (!remotePath) return true
  const normalize = (path: string): string => {
    const trimmed = path.replace(/\/+$/, '')
    return trimmed === '' ? '/' : trimmed
  }
  const target = normalize(remotePath)
  const current = normalize(directory)
  if (target === current) return true
  if (!target.startsWith('/')) return false
  const slash = target.lastIndexOf('/')
  return (slash <= 0 ? '/' : target.slice(0, slash)) === current
}

/** IPC errors carry a human-readable message; unknown throws use the caller's fallback. */
export function errorMessage(error: unknown, fallback: string): string {
  return error instanceof Error ? error.message : fallback
}
