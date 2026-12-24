import { describe, expect, it } from 'vitest'
import { formatBytes } from '../../src/shared/format-bytes'

const KIB = 1024

describe('formatBytes (standard / transfer style)', () => {
  it('normalizes zero, negative and non-finite values', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(-1)).toBe('0 B')
    expect(formatBytes(Number.NaN)).toBe('0 B')
    expect(formatBytes(Number.POSITIVE_INFINITY)).toBe('0 B')
  })

  it('formats bytes, KB, MB, GB and TB with the original rounding rules', () => {
    expect(formatBytes(1)).toBe('1 B')
    expect(formatBytes(512)).toBe('512 B')
    expect(formatBytes(KIB - 1)).toBe('1023 B')
    expect(formatBytes(KIB)).toBe('1.0 KB')
    expect(formatBytes(1.5 * KIB)).toBe('1.5 KB')
    expect(formatBytes(10 * KIB)).toBe('10 KB')
    expect(formatBytes(KIB ** 2)).toBe('1.0 MB')
    expect(formatBytes(10 * KIB ** 2)).toBe('10 MB')
    expect(formatBytes(KIB ** 3)).toBe('1.0 GB')
    expect(formatBytes(1.5 * KIB ** 3)).toBe('1.5 GB')
    expect(formatBytes(KIB ** 4)).toBe('1.0 TB')
    // Values beyond TB keep the largest unit, as before.
    expect(formatBytes(KIB ** 5)).toBe('1024 TB')
  })

  it('honors a custom empty value', () => {
    expect(formatBytes(Number.NaN, { emptyValue: '—' })).toBe('—')
  })
})

describe('formatBytes (compact / monitor style)', () => {
  it('normalizes zero, negative and non-finite values', () => {
    expect(formatBytes(0, { compact: true })).toBe('0B')
    expect(formatBytes(-5, { compact: true })).toBe('0B')
    expect(formatBytes(Number.NaN, { compact: true })).toBe('0B')
  })

  it('keeps the exact monitor output across units', () => {
    expect(formatBytes(1, { compact: true })).toBe('1B')
    expect(formatBytes(512, { compact: true })).toBe('512B')
    expect(formatBytes(KIB, { compact: true })).toBe('1.0K')
    expect(formatBytes(2 * KIB, { compact: true })).toBe('2.0K')
    expect(formatBytes(100 * KIB, { compact: true })).toBe('100K')
    expect(formatBytes(KIB ** 2, { compact: true })).toBe('1.0M')
    expect(formatBytes(100 * KIB ** 2, { compact: true })).toBe('100M')
    expect(formatBytes(KIB ** 3, { compact: true })).toBe('1.0G')
    expect(formatBytes(1.5 * KIB ** 3, { compact: true })).toBe('1.5G')
  })

  it('honors a custom empty value', () => {
    expect(formatBytes(0, { compact: true, emptyValue: 'n/a' })).toBe('n/a')
  })
})

describe('formatBytes (fixed precision / SFTP listing style)', () => {
  it('keeps one decimal for scaled values and stops at GB', () => {
    expect(formatBytes(0, { fixedPrecision: true })).toBe('0 B')
    expect(formatBytes(512, { fixedPrecision: true })).toBe('512 B')
    expect(formatBytes(KIB, { fixedPrecision: true })).toBe('1.0 KB')
    expect(formatBytes(10 * KIB, { fixedPrecision: true })).toBe('10.0 KB')
    expect(formatBytes(KIB ** 2, { fixedPrecision: true })).toBe('1.0 MB')
    expect(formatBytes(KIB ** 3, { fixedPrecision: true })).toBe('1.0 GB')
    expect(formatBytes(2 * KIB ** 3, { fixedPrecision: true })).toBe('2.0 GB')
    expect(formatBytes(KIB ** 4, { fixedPrecision: true })).toBe('1024.0 GB')
  })

  it('normalizes invalid values', () => {
    expect(formatBytes(-1, { fixedPrecision: true })).toBe('0 B')
    expect(formatBytes(Number.NaN, { fixedPrecision: true })).toBe('0 B')
  })
})
