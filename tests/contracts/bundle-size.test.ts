import { spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, truncateSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { afterEach, describe, expect, it } from 'vitest'

const scriptPath = fileURLToPath(new URL('../../scripts/check-bundle.mjs', import.meta.url))
const BUDGET_BYTES = 1_500_000

const tempDirs: string[] = []

interface ManifestChunk {
  file: string
  isEntry?: boolean
  imports?: string[]
  dynamicImports?: string[]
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

describe('production initial JS bundle budget', () => {
  const entryManifest = (): Record<string, ManifestChunk> => ({
    'index.html': {
      file: 'assets/index.js',
      isEntry: true
    }
  })

  it('passes at the exact 1.5 MB boundary', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: { 'assets/index.js': BUDGET_BYTES }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`Initial production JS: ${BUDGET_BYTES} bytes`)
    expect(result.stderr).toBe('')
  })

  it('fails one byte over the boundary', () => {
    const distDir = createDist({
      manifest: entryManifest(),
      files: { 'assets/index.js': BUDGET_BYTES + 1 }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(1)
    expect(result.stderr).toContain('exceeds budget by 1 bytes')
  })

  it('passes one byte under the boundary', () => {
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
        'assets/index.js': 600_000,
        'assets/shared.js': 400_000,
        'assets/vendor.js': 500_000
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain(`${BUDGET_BYTES} bytes`)
    expect(result.stdout).toContain('assets/vendor.js (500000 bytes)')
  })

  it('excludes dynamic imports such as the lazy editor chunk', () => {
    const distDir = createDist({
      manifest: {
        'index.html': {
          file: 'assets/index.js',
          isEntry: true,
          imports: ['_shared.js'],
          dynamicImports: ['src/editor.ts']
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
        'assets/editor.js': BUDGET_BYTES,
        'assets/editor-worker.js': BUDGET_BYTES
      }
    })
    const result = runCheck(distDir)
    expect(result.status).toBe(0)
    expect(result.stdout).toContain('150000 bytes')
    expect(result.stdout).not.toContain('editor.js')
    expect(result.stdout).not.toContain('editor-worker.js')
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
