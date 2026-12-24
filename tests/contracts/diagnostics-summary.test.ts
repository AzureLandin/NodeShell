import { spawnSync } from 'node:child_process'
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, expect, it } from 'vitest'

const scriptPath = fileURLToPath(new URL('../../scripts/diagnostics-summary.mjs', import.meta.url))
const MAX_LINE_BYTES = 16 * 1024

interface OperationSummary {
  count: number
  outcomes: { ok: number; error: number; cancelled: number }
  errors: number
  cancellations: number
  duration_ms: { max: number; p95_upper_bucket_ms: number }
  queue_ms_max?: number
  run_ms_max?: number
  queue_peak_max?: number
  queue_waits_max?: number
  wait_ms_max?: number
  sink_ms_max?: number
}

interface Summary {
  skipped: number
  operations: Record<string, OperationSummary>
}

function run(input: string): { status: number | null; stdout: string; stderr: string } {
  const result = spawnSync(process.execPath, [scriptPath], {
    input,
    encoding: 'utf8',
    timeout: 10_000
  })
  return {
    status: result.status,
    stdout: result.stdout ?? '',
    stderr: result.stderr ?? ''
  }
}

function parse(stdout: string): Summary {
  return JSON.parse(stdout) as Summary
}

function diagnostic(fields: Record<string, unknown>): string {
  return JSON.stringify({
    time: '2026-01-01T00:00:00Z',
    level: 'INFO',
    msg: 'nodeshell diagnostic',
    ...fields
  })
}

describe('diagnostics-summary developer tool', () => {
  it('handles empty input deterministically', () => {
    const result = run('')
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    expect(parse(result.stdout)).toEqual({ skipped: 0, operations: {} })
  })

  it('summarizes fixed operations, outcomes, known timings and maxima', () => {
    const lines = [
      diagnostic({ operation: 'sessions.connect', outcome: 'ok', duration_ms: 0 }),
      diagnostic({ operation: 'sessions.connect', outcome: 'error', duration_ms: 1 }),
      diagnostic({ operation: 'sessions.connect', outcome: 'cancelled', duration_ms: 2 }),
      diagnostic({
        operation: 'transfer.task',
        outcome: 'success',
        duration_ms: 300,
        queue_ms: 100,
        run_ms: 200
      }),
      diagnostic({
        operation: 'transfer.task',
        outcome: 'failure',
        duration_ms: 750,
        queue_ms: 350,
        run_ms: 400
      }),
      diagnostic({
        operation: 'transfer.task',
        outcome: 'cancel',
        duration_ms: 0,
        queue_ms: 0,
        run_ms: 0
      }),
      diagnostic({
        operation: 'terminal.output',
        outcome: 'ok',
        duration_ms: 40,
        queue_peak: 9,
        queue_waits: 12,
        wait_ms: 34,
        sink_ms: 5
      }),
      diagnostic({
        operation: 'terminal.output',
        outcome: 'ok',
        duration_ms: 2,
        queue_peak: 4,
        queue_waits: 100,
        wait_ms: 3,
        sink_ms: 8
      })
    ]

    const result = run(`${lines.join('\n')}\n`)
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout)
    expect(summary.skipped).toBe(0)
    expect(Object.keys(summary.operations)).toEqual([
      'sessions.connect',
      'terminal.output',
      'transfer.task'
    ])

    expect(summary.operations['sessions.connect']).toEqual({
      count: 3,
      outcomes: { ok: 1, error: 1, cancelled: 1 },
      errors: 1,
      cancellations: 1,
      duration_ms: { max: 2, p95_upper_bucket_ms: 2 }
    })
    expect(summary.operations['transfer.task']).toEqual({
      count: 3,
      outcomes: { ok: 1, error: 1, cancelled: 1 },
      errors: 1,
      cancellations: 1,
      duration_ms: { max: 750, p95_upper_bucket_ms: 1024 },
      queue_ms_max: 350,
      run_ms_max: 400
    })
    expect(summary.operations['terminal.output']).toEqual({
      count: 2,
      outcomes: { ok: 2, error: 0, cancelled: 0 },
      errors: 0,
      cancellations: 0,
      duration_ms: { max: 40, p95_upper_bucket_ms: 64 },
      queue_peak_max: 9,
      queue_waits_max: 100,
      wait_ms_max: 34,
      sink_ms_max: 8
    })
  })

  it('classifies legacy error records with a CANCELLED code as cancellations', () => {
    const lines = [
      diagnostic({
        operation: 'sessions.connect',
        outcome: 'error',
        code: 'CANCELLED',
        duration_ms: 5
      }),
      diagnostic({
        operation: 'sessions.connect',
        outcome: 'error',
        code: 'PRIVACY_SENTINEL_CODE',
        duration_ms: 7
      })
    ]

    const result = run(`${lines.join('\n')}\n`)
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout)
    expect(summary.skipped).toBe(0)
    expect(summary.operations['sessions.connect']).toEqual({
      count: 2,
      outcomes: { ok: 0, error: 1, cancelled: 1 },
      errors: 1,
      cancellations: 1,
      duration_ms: { max: 7, p95_upper_bucket_ms: 8 }
    })
    expect(result.stdout).not.toContain('PRIVACY_SENTINEL')
  })

  it('understands every typed diagnostic operation constant from the Go backend', () => {
    const appDir = fileURLToPath(new URL('../../internal/app/', import.meta.url))
    const operations = new Set<string>()
    for (const file of readdirSync(appDir).sort()) {
      if (!file.endsWith('.go') || file.endsWith('_test.go')) continue
      const source = readFileSync(join(appDir, file), 'utf8')
      for (const match of source.matchAll(/\b\w+\s+diagnosticOperation\s*=\s*"([^"]+)"/g)) {
        operations.add(match[1])
      }
    }
    expect(operations).toContain('sessions.connect')
    expect(operations).toContain('transfer.task')
    // terminal.output is declared in its own Go file; CLI support must exist
    // independently of which file currently owns the constant.
    const expected = [...new Set([...operations, 'terminal.output'])].sort()
    const lines = expected.map((operation) =>
      diagnostic({ operation, outcome: 'ok', duration_ms: 1 })
    )
    const result = run(`${lines.join('\n')}\n`)
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout)
    expect(summary.skipped).toBe(0)
    expect(Object.keys(summary.operations)).toEqual(expected)
  })

  it('computes an approximate p95 upper bucket independently of the maximum', () => {
    const lines: string[] = []
    for (let i = 0; i < 19; i += 1) {
      lines.push(diagnostic({ operation: 'sessions.disconnect', outcome: 'ok', duration_ms: 50 }))
    }
    lines.push(diagnostic({ operation: 'sessions.disconnect', outcome: 'ok', duration_ms: 10_000 }))

    const summary = parse(run(`${lines.join('\n')}\n`).stdout)
    expect(summary.operations['sessions.disconnect']).toEqual({
      count: 20,
      outcomes: { ok: 20, error: 0, cancelled: 0 },
      errors: 0,
      cancellations: 0,
      duration_ms: { max: 10_000, p95_upper_bucket_ms: 64 }
    })
  })

  it('skips malformed, mixed stderr, unknown and invalid-metric lines without echoing input', () => {
    const lines = [
      'plain stderr PRIVACY_SENTINEL_STDERR',
      '',
      '{not json PRIVACY_SENTINEL_MALFORMED',
      diagnostic({
        operation: 'sessions.connect',
        outcome: 'ok',
        duration_ms: 5,
        code: 'PRIVACY_SENTINEL_CODE',
        task_id: 'PRIVACY_SENTINEL_TASK',
        host: 'PRIVACY_SENTINEL_HOST'
      }),
      diagnostic({ msg: 'other', operation: 'sessions.connect', outcome: 'ok', duration_ms: 1 }),
      diagnostic({
        operation: 'PRIVACY_SENTINEL_OPERATION',
        outcome: 'ok',
        duration_ms: 1
      }),
      diagnostic({
        operation: 'sessions.connect',
        outcome: 'PRIVACY_SENTINEL_OUTCOME',
        duration_ms: 1
      }),
      diagnostic({ operation: 'sessions.connect', outcome: 'ok', duration_ms: -1 }),
      diagnostic({ operation: 'sessions.connect', outcome: 'ok', duration_ms: 1.5 }),
      diagnostic({ operation: 'sessions.connect', outcome: 'ok', duration_ms: '7' }),
      diagnostic({
        operation: 'sessions.connect',
        outcome: 'ok',
        duration_ms: Number.MAX_SAFE_INTEGER + 1
      }),
      diagnostic({
        operation: 'transfer.task',
        outcome: 'success',
        duration_ms: 1,
        queue_ms: -1,
        run_ms: 1
      }),
      diagnostic({
        operation: 'terminal.output',
        outcome: 'ok',
        duration_ms: 1,
        queue_peak: 'PRIVACY_SENTINEL_METRIC'
      }),
      'nodeshell: terminal-batcher close recv_bytes=1 queue_peak=1',
      JSON.stringify({
        time: '2026-01-01T00:00:00Z',
        level: 'INFO',
        msg: 'something else',
        operation: 'sessions.connect'
      }),
      diagnostic({ operation: 'sessions.connect', outcome: 'ok', duration_ms: 7 })
    ]

    const result = run(lines.join('\n'))
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout)
    expect(summary.skipped).toBe(14)
    expect(summary.operations['sessions.connect']).toEqual({
      count: 2,
      outcomes: { ok: 2, error: 0, cancelled: 0 },
      errors: 0,
      cancellations: 0,
      duration_ms: { max: 7, p95_upper_bucket_ms: 8 }
    })
    expect(result.stdout).not.toContain('PRIVACY_SENTINEL')
    expect(result.stdout).not.toContain('not json')
    expect(result.stdout).not.toContain('terminal-batcher')
    expect(result.stdout).not.toContain('something else')
    expect(result.stdout).not.toContain('PRIVACY_SENTINEL_CODE')
  })

  it('reassembles records split across stdin chunks', () => {
    const lineA = diagnostic({
      operation: 'sessions.connect',
      outcome: 'ok',
      duration_ms: 3
    })
    const lineB = diagnostic({
      operation: 'terminal.output',
      outcome: 'ok',
      duration_ms: 11,
      queue_peak: 2,
      queue_waits: 1,
      wait_ms: 6,
      sink_ms: 4
    })
    const input = `${lineA}\n${lineB}\n`
    const split = 17
    const writer = `
      const { spawn } = require('node:child_process')
      const [script, first, second] = process.argv.slice(1)
      const child = spawn(process.execPath, [script], { stdio: ['pipe', 'pipe', 'inherit'] })
      let out = ''
      child.stdout.setEncoding('utf8')
      child.stdout.on('data', (chunk) => { out += chunk })
      child.on('close', (code) => {
        process.stdout.write(out)
        process.exitCode = code
      })
      child.stdin.write(first)
      setTimeout(() => child.stdin.end(second), 25)
    `
    const result = spawnSync(
      process.execPath,
      ['-e', writer, scriptPath, input.slice(0, split), input.slice(split)],
      { encoding: 'utf8', timeout: 10_000 }
    )
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout ?? '')
    expect(summary.skipped).toBe(0)
    expect(summary.operations['sessions.connect']?.count).toBe(1)
    expect(summary.operations['terminal.output']?.queue_peak_max).toBe(2)
  })

  it('rejects lines over 16 KiB while accepting the exact boundary and later lines', () => {
    const accepted = diagnostic({
      operation: 'sessions.connect',
      outcome: 'ok',
      duration_ms: 4
    })
    const acceptedBytes = Buffer.byteLength(accepted)
    const exactBoundary = accepted + ' '.repeat(MAX_LINE_BYTES - acceptedBytes)
    const oversizedBase = diagnostic({
      operation: 'sessions.connect',
      outcome: 'ok',
      duration_ms: 99,
      code: 'PRIVACY_SENTINEL_LONG'
    })
    const oversized =
      oversizedBase + ' '.repeat(MAX_LINE_BYTES + 1 - Buffer.byteLength(oversizedBase))

    const result = run(`${oversized}\n${exactBoundary}\n${accepted}\n`)
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    const summary = parse(result.stdout)
    expect(summary.skipped).toBe(1)
    expect(summary.operations['sessions.connect']).toEqual({
      count: 2,
      outcomes: { ok: 2, error: 0, cancelled: 0 },
      errors: 0,
      cancellations: 0,
      duration_ms: { max: 4, p95_upper_bucket_ms: 4 }
    })
    expect(result.stdout).not.toContain('PRIVACY_SENTINEL')
  })

  it('counts an overlong final line without a newline as skipped', () => {
    const oversized = 'x'.repeat(MAX_LINE_BYTES + 1)
    const result = run(oversized)
    expect(result.status).toBe(0)
    expect(result.stderr).toBe('')
    expect(parse(result.stdout)).toEqual({ skipped: 1, operations: {} })
  })
})
