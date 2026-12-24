/**
 * Pure byte formatter shared by the monitor, transfer center and SFTP browser.
 *
 * The three consumers intentionally display different shapes:
 *  - compact (monitor): `0B`, `1.0K`, `100M`, `1.5G`
 *  - standard (transfers, default): `0 B`, `1.0 KB`, `10 MB`, `1.5 GB`, `1.0 TB`
 *  - fixed precision (SFTP listing): `1.0 KB`, `10.0 KB`, `2.0 GB` (capped at GB)
 */
export interface FormatBytesOptions {
  /** Use abbreviated units with no space between value and unit. */
  compact?: boolean
  /** Keep exactly one decimal for scaled values and stop at GB (listing style). */
  fixedPrecision?: boolean
  /** Value returned for zero, negative or non-finite input. */
  emptyValue?: string
}

const KIB = 1024
const UNITS = ['B', 'KB', 'MB', 'GB', 'TB'] as const

function formatCompact(bytes: number): string {
  if (bytes < KIB) return `${Math.round(bytes)}B`
  if (bytes < KIB * KIB) return `${(bytes / KIB).toFixed(bytes >= 100 * KIB ? 0 : 1)}K`
  if (bytes < KIB * KIB * KIB) {
    const mb = bytes / (KIB * KIB)
    return `${mb >= 100 ? mb.toFixed(0) : mb.toFixed(1)}M`
  }
  return `${(bytes / (KIB * KIB * KIB)).toFixed(1)}G`
}

function formatFixedPrecision(bytes: number): string {
  if (bytes < KIB) return `${bytes} B`
  if (bytes < KIB * KIB) return `${(bytes / KIB).toFixed(1)} KB`
  if (bytes < KIB * KIB * KIB) return `${(bytes / (KIB * KIB)).toFixed(1)} MB`
  return `${(bytes / (KIB * KIB * KIB)).toFixed(1)} GB`
}

function formatStandard(bytes: number): string {
  const i = Math.max(0, Math.min(Math.floor(Math.log(bytes) / Math.log(KIB)), UNITS.length - 1))
  const value = bytes / KIB ** i
  return `${value >= 10 || i === 0 ? value.toFixed(0) : value.toFixed(1)} ${UNITS[i]}`
}

export function formatBytes(bytes: number, options: FormatBytesOptions = {}): string {
  const { compact = false, fixedPrecision = false, emptyValue } = options
  const value = Number(bytes)
  if (!Number.isFinite(value) || value <= 0) return emptyValue ?? (compact ? '0B' : '0 B')
  if (compact) return formatCompact(value)
  if (fixedPrecision) return formatFixedPrecision(value)
  return formatStandard(value)
}
