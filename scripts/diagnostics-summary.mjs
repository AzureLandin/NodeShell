#!/usr/bin/env node
/* eslint-disable @typescript-eslint/explicit-function-return-type -- plain dependency-free Node script */
import { Buffer } from 'node:buffer'
import process from 'node:process'

// Summarize opt-in NodeShell diagnostics from stdin without retaining rows.
// Every accepted record contributes only fixed counters, maxima and bounded
// duration histogram buckets. Input text is never echoed.

const MAX_LINE_BYTES = 16 * 1024
const MAX_SAFE = Number.MAX_SAFE_INTEGER
const MAX_HISTOGRAM_BUCKET = 53

const ACTIVE_OPERATIONS = [
  'gui.startup',
  'gui.shutdown',
  'sessions.connect',
  'sessions.disconnect',
  'transfer.enqueue_upload',
  'transfer.enqueue_download',
  'transfer.choose_upload_files',
  'transfer.choose_download_target',
  'transfer.retry',
  'transfer.cancel',
  'transfer.clear',
  'transfer.clear_completed',
  'transfer.list',
  'transfer.task',
  'terminal.output'
]
const ALLOWED_OPERATIONS = new Set(ACTIVE_OPERATIONS)

// Outcomes are normalized to ok/error/cancelled. Unknown outcomes skip the row.
const OUTCOMES = new Map([
  ['ok', 'ok'],
  ['success', 'ok'],
  ['error', 'error'],
  ['failure', 'error'],
  ['cancelled', 'cancelled'],
  ['cancel', 'cancelled']
])

// Per-operation metrics are fixed: each entry maps a record field to its
// summary maximum key. Validation, accumulation and output iterate this map.
const OPERATION_METRICS = new Map([
  [
    'transfer.task',
    [
      ['queue_ms', 'queue_ms_max'],
      ['run_ms', 'run_ms_max']
    ]
  ],
  [
    'terminal.output',
    [
      ['queue_peak', 'queue_peak_max'],
      ['queue_waits', 'queue_waits_max'],
      ['wait_ms', 'wait_ms_max'],
      ['sink_ms', 'sink_ms_max']
    ]
  ]
])

function isNonNegativeSafeInteger(value) {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

// Bucket 0 holds zero; bucket k+1 holds (2^(k-1), 2^k] using the smallest
// power-of-two upper bound, clamped to MAX_SAFE for the highest bucket.
function durationBucketIndex(value) {
  if (value === 0) return 0
  let k = Math.ceil(Math.log2(value))
  if (2 ** Math.max(0, k - 1) >= value) k -= 1
  if (2 ** k < value) k += 1
  if (k < 0) k = 0
  if (k > MAX_HISTOGRAM_BUCKET) k = MAX_HISTOGRAM_BUCKET
  return k + 1
}

function bucketUpperBound(index) {
  if (index === 0) return 0
  const k = index - 1
  if (k >= MAX_HISTOGRAM_BUCKET) return MAX_SAFE
  return 2 ** k
}

function createOperationStats(operation) {
  const metricMax = {}
  for (const [field] of OPERATION_METRICS.get(operation) ?? []) metricMax[field] = 0
  return {
    count: 0,
    outcomes: { ok: 0, error: 0, cancelled: 0 },
    durationCount: 0,
    durationMax: 0,
    histogram: new Array(MAX_HISTOGRAM_BUCKET + 2).fill(0),
    metricMax
  }
}

function p95UpperBucket(stats) {
  if (stats.durationCount === 0) return 0
  const rank = Math.ceil(stats.durationCount * 0.95)
  let seen = 0
  for (let i = 0; i < stats.histogram.length; i += 1) {
    seen += stats.histogram[i]
    if (seen >= rank) return bucketUpperBound(i)
  }
  return 0
}

function validateMetrics(record, operation) {
  if (record.duration_ms !== undefined && !isNonNegativeSafeInteger(record.duration_ms)) {
    return false
  }
  for (const [field] of OPERATION_METRICS.get(operation) ?? []) {
    if (record[field] !== undefined && !isNonNegativeSafeInteger(record[field])) {
      return false
    }
  }
  return true
}

function consumeRecord(operations, record) {
  if (record === null || typeof record !== 'object' || Array.isArray(record)) return false
  if (record.msg !== 'nodeshell diagnostic') return false
  if (typeof record.operation !== 'string' || !ALLOWED_OPERATIONS.has(record.operation)) {
    return false
  }
  if (typeof record.outcome !== 'string') return false
  let outcome = OUTCOMES.get(record.outcome)
  if (!outcome) return false
  // Legacy backend records report a cancelled operation as outcome "error"
  // with the CANCELLED code. Classify it as cancellation, never failure.
  if (outcome === 'error' && record.code === 'CANCELLED') outcome = 'cancelled'
  if (!validateMetrics(record, record.operation)) return false

  const operation = record.operation
  let stats = operations.get(operation)
  if (!stats) {
    stats = createOperationStats(operation)
    operations.set(operation, stats)
  }
  stats.count += 1
  stats.outcomes[outcome] += 1

  if (record.duration_ms !== undefined) {
    const duration = record.duration_ms
    stats.durationCount += 1
    if (duration > stats.durationMax) stats.durationMax = duration
    stats.histogram[durationBucketIndex(duration)] += 1
  }
  for (const [field] of OPERATION_METRICS.get(operation) ?? []) {
    const value = record[field]
    if (value !== undefined && value > stats.metricMax[field]) stats.metricMax[field] = value
  }
  return true
}

function buildSummary(operations, skipped) {
  const summary = { skipped, operations: {} }
  const names = [...operations.keys()].sort()
  for (const name of names) {
    const stats = operations.get(name)
    const entry = {
      count: stats.count,
      outcomes: {
        ok: stats.outcomes.ok,
        error: stats.outcomes.error,
        cancelled: stats.outcomes.cancelled
      },
      errors: stats.outcomes.error,
      cancellations: stats.outcomes.cancelled,
      duration_ms: {
        max: stats.durationMax,
        p95_upper_bucket_ms: p95UpperBucket(stats)
      }
    }
    for (const [field, summaryKey] of OPERATION_METRICS.get(name) ?? []) {
      entry[summaryKey] = stats.metricMax[field]
    }
    summary.operations[name] = entry
  }
  return summary
}

const operations = new Map()
let skipped = 0
let lineChunks = []
let lineBytes = 0
let lineOverflow = false

function finishLine() {
  if (lineOverflow) {
    skipped += 1
    lineChunks = []
    lineBytes = 0
    lineOverflow = false
    return
  }
  if (lineBytes === 0) {
    skipped += 1
    return
  }
  const line = Buffer.concat(lineChunks).toString('utf8')
  lineChunks = []
  lineBytes = 0
  let parsed
  try {
    parsed = JSON.parse(line)
  } catch {
    skipped += 1
    return
  }
  if (!consumeRecord(operations, parsed)) skipped += 1
}

process.stdin.on('data', (chunk) => {
  let offset = 0
  while (offset < chunk.length) {
    const newline = chunk.indexOf(0x0a, offset)
    const end = newline === -1 ? chunk.length : newline
    const segment = chunk.subarray(offset, end)
    if (!lineOverflow && segment.length > 0) {
      if (lineBytes + segment.length > MAX_LINE_BYTES) {
        lineOverflow = true
        lineChunks = []
        lineBytes = 0
      } else {
        lineChunks.push(segment)
        lineBytes += segment.length
      }
    }
    if (newline === -1) break
    finishLine()
    offset = newline + 1
  }
})

process.stdin.on('error', () => {
  process.stderr.write('diagnostics summary failed to read stdin\n')
  process.exitCode = 1
})

process.stdin.on('end', () => {
  if (lineOverflow || lineBytes > 0) finishLine()
  process.stdout.write(`${JSON.stringify(buildSummary(operations, skipped))}\n`)
})
