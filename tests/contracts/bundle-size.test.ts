import { spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, truncateSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { afterEach, describe, expect, it } from 'vitest'

const scriptPath = fileURLToPath(new URL('../../scripts/check-bundle.mjs', import.meta.url))
const BUDGET_BYTES = 1_350_000
const TOTAL_BUDGET_BYTES = 2_650_000

const tempDirs: string[] = []

interface ManifestChunk {
  file: string
  isEntry?: boolean
  imports?: string[]
  dynamicImports?: string[]
  css?: string[]
  assets?: string[]
}

interface Fixture {
  manifest: Record<string, ManifestChunk>
  files: Record<string, number>
}

function createDist(fixture: Fixture): string {
  const distDir = mkdtempSync(join(tmpdir(), 'nodeshell-bundle-'))
  tempDirs.push(distDir)
  for (const [relativePath, size] of Object.entries(fixture.files)) {
    const absolutePath = join(distDir, relativePath)
    mkdirSync(dirname(absolutePath), { recursive: true })
    writeFileSync(absolutePath, '')
    truncateSync(absolutePath, size)
  }
  const manifestPath = join(distDir, '.vite', 'manifest.json')
  mkdirSync(dirname(manifestPath), { recursive: true })
  writeFileSync(manifestPath, JSON.stringify(fixture.manifest))
  return distDir
}

function runCheck(distDir: string): { status: number | null; stdout: string; stderr: string } {
  const result = spawnSync(process.execPath, [scriptPath, '--dist', distDir], {
    encoding: 'utf8'
  })
  return {
    status: result.status,
    stdout: result.stdout ?? '',
    stderr: result.stderr ?? ''
  }
}

afterEach(() => {
  for (const dir of tempDirs.splice(0)) {
    rmSync(dir, { recursive: true, force: true })
  }
})

describe('production JS bundle budgets', () => {
  const entryManifest = (): Record<string, ManifestChunk> => ({
    'index.html': {
      file: 'assets/index.js',
      isEntry: true
    }
  })

  it('passes at the exact 1.35 MB initial boundary', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: { 'assets/index.js': BUDGET_BYTES }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`Initial production JS: ${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain(`Total production JS: ${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain(`Total budget: ${TOTAL_BUDGET_BYTES} bytes`)
    expect(result.stderr).toBe('')
  })

  it('fails one byte over the initial boundary', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: { 'assets/index.js': BUDGET_BYTES + 1 }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('initial production JS exceeds budget by 1 bytes')
  })

  it('passes one byte under the initial boundary', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: { 'assets/index.js': BUDGET_BYTES - 1 }
    })
    expect(runCheck(distDir).status).toBe(0)
  })

  it('counts transitive static imports', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_shared.js']
        },
        '_shared.js': {
          file: 'assets/shared.js',
          imports: ['_vendor.js']
        },
        '_vendor.js': {
          file: 'assets/vendor.js'
        }
      },
      files: {
        'assets/index.js': 500_000,
        'assets/shared.js': 350_000,
        'assets/vendor.js': 500_000
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain('assets/vendor.js (500000 bytes)')
  })

  it('excludes dynamic imports from initial load but includes them in the total graph', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_shared.js'],
          dynamicImports: ['src/editor.ts'],
          css: ['assets/style.css'],
          assets: ['assets/font.woff']
        },
        '_shared.js': {
          file: 'assets/shared.js',
          dynamicImports: ['src/editor-worker.ts']
        },
        'src/editor.ts': {
          file: 'assets/editor.js'
        },
        'src/editor-worker.ts': {
          file: 'assets/editor-worker.js',
          isEntry: true
        }
      },
      files: {
        'assets/index.js': 100_000,
        'assets/shared.js': 50_000,
        'assets/editor.js': 1_300_000,
        'assets/editor-worker.js': 1_200_000,
        'assets/style.css': 50_000_000,
        'assets/font.woff': 50_000_000
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain('150000 bytes')
    expect(result.stdout).not.toContain('editor.js')
    expect(result.stdout).not.toContain('editor-worker.js')
    expect(result.stdout).toContain(`Total production JS: ${TOTAL_BUDGET_BYTES} bytes`)
  })

  it('fails when the dynamic graph overflows the total budget', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_shared.js'],
          dynamicImports: ['src/editor.ts']
        },
        '_shared.js': {
          file: 'assets/shared.js'
        },
        'src/editor.ts': {
          file: 'assets/editor.js'
        }
      },
      files: {
        'assets/index.js': 600_000,
        'assets/shared.js': 400_000,
        'assets/editor.js': 1_650_001
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stdout).toContain(`Initial production JS: 1000000 bytes`)
    expect(result.stderr).toContain('total production JS exceeds budget by 1 bytes')
  })

  it('counts aliases of the same bundle file once', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_shared-a.js', '_shared-b.js'],
          dynamicImports: ['_lazy-a.js', '_lazy-b.js']
        },
        '_shared-a.js': {
          file: 'assets/shared.js'
        },
        '_shared-b.js': {
          file: 'assets/shared.js'
        },
        '_lazy-a.js': {
          file: 'assets/lazy.js'
        },
        '_lazy-b.js': {
          file: 'assets/lazy.js'
        }
      },
      files: {
        'assets/index.js': 500_000,
        'assets/shared.js': 850_000,
        'assets/lazy.js': 1_300_000
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`Initial production JS: ${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain(`Total production JS: ${TOTAL_BUDGET_BYTES} bytes`)
    expect(result.stdout.match(/assets\/shared\.js/g)).toHaveLength(1)
    expect(result.stdout).not.toContain('assets/lazy.js')
  })

  it('deduplicates nested shared imports and cycles across both budgets', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_a.js']
        },
        '_a.js': {
          file: 'assets/a.js',
          imports: ['_shared.js'],
          dynamicImports: ['_b.js']
        },
        '_shared.js': {
          file: 'assets/shared.js',
          imports: ['_a.js']
        },
        '_b.js': {
          file: 'assets/b.js',
          imports: ['_shared.js', '_c.js'],
          dynamicImports: ['_d.js']
        },
        '_c.js': {
          file: 'assets/c.js',
          imports: ['_b.js']
        },
        '_d.js': {
          file: 'assets/d.js',
          imports: ['_shared.js']
        }
      },
      files: {
        'assets/index.js': 500_000,
        'assets/a.js': 500_000,
        'assets/shared.js': 350_000,
        'assets/b.js': 600_000,
        'assets/c.js': 400_000,
        'assets/d.js': 300_000
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`Initial production JS: ${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain(`Total production JS: ${TOTAL_BUDGET_BYTES} bytes`)
  })

  it('fails when the manifest is missing', () => {
    const distDir = mkdtempSync(join(tmpdir(), 'nodeshell-bundle-'))
    tempDirs.push(distDir)
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('missing Vite manifest')
  })

  it('fails when the manifest has no entry chunk', () => {
    const distDir = createDist({
      manifest: { 'assets/only.js': { file: 'assets/only.js' } },
      files: { 'assets/only.js': 1 }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('no entry chunk')
  })

  it('fails when a static import is absent from the manifest', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_missing.js']
        }
      },
      files: { 'assets/index.js': 1 }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('missing chunk "_missing.js"')
  })

  it('fails when a dynamic import is absent from the manifest', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          dynamicImports: ['_missing.js']
        }
      },
      files: { 'assets/index.js': 1 }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('missing chunk "_missing.js"')
    expect(result.stderr).toContain('dynamic import from "index.html"')
  })

  it('fails when a referenced bundle file is missing', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: {}
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('missing bundle file')
  })
})
