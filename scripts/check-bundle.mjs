#!/usr/bin/env node
/* eslint-disable @typescript-eslint/explicit-function-return-type -- plain dependency-free Node script */
import { readFileSync, statSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

// 1.5 MB, using the same decimal unit Vite prints for build output.
export const BUNDLE_BUDGET_BYTES = 1_500_000
export const DEFAULT_DIST_DIR = resolve(
  dirname(fileURLToPath(import.meta.url)),
  '..',
  'frontend/dist'
)

function parseArgs(argv) {
  let distDir = DEFAULT_DIST_DIR
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i]
    if (arg === '--dist') {
      const value = argv[i + 1]
      if (!value) throw new Error('--dist requires a directory')
      distDir = resolve(value)
      i += 1
    } else if (arg === '--help' || arg === '-h') {
      console.log('Usage: node scripts/check-bundle.mjs [--dist <frontend/dist>]')
      process.exit(0)
    } else {
      throw new Error(`unknown argument: ${arg}`)
    }
  }
  return { distDir }
}

function readManifest(manifestPath) {
  let raw
  try {
    raw = readFileSync(manifestPath, 'utf8')
  } catch (error) {
    throw new Error(`missing Vite manifest: ${manifestPath} (${error.message})`)
  }
  let manifest
  try {
    manifest = JSON.parse(raw)
  } catch (error) {
    throw new Error(`invalid Vite manifest JSON: ${manifestPath} (${error.message})`)
  }
  if (!manifest || typeof manifest !== 'object' || Array.isArray(manifest)) {
    throw new Error(`invalid Vite manifest structure: ${manifestPath}`)
  }
  return manifest
}

function collectInitialFiles(manifest, distDir) {
  const entryKeys = Object.keys(manifest).filter((key) => manifest[key]?.isEntry === true)
  if (entryKeys.length === 0) {
    throw new Error('Vite manifest has no entry chunk')
  }
  // This is a single-page app: index.html is the only HTML entry. If a build
  // emits additional isEntry chunks (for example a worker), they are not part
  // of the initial document load.
  const rootKeys = manifest['index.html']?.isEntry === true ? ['index.html'] : entryKeys
  const visited = new Set()
  const files = []

  function visit(key, referrer) {
    if (visited.has(key)) return
    const chunk = manifest[key]
    if (!chunk || typeof chunk !== 'object') {
      throw new Error(`Vite manifest missing chunk "${key}" referenced by ${referrer}`)
    }
    if (typeof chunk.file !== 'string' || chunk.file.length === 0) {
      throw new Error(`Vite manifest chunk "${key}" has no file`)
    }
    visited.add(key)

    files.push({ key, file: chunk.file })
    // Only `imports` are loaded before the entry executes. `dynamicImports`
    // (such as the lazy editor chunk) are intentionally excluded.
    if (Array.isArray(chunk.imports)) {
      for (const imported of chunk.imports) {
        visit(imported, `static import from "${key}"`)
      }
    }
  }

  for (const key of rootKeys) visit(key, 'entry')

  return files.map(({ key, file }) => {
    const absolutePath = resolve(distDir, file)
    let size
    try {
      const stat = statSync(absolutePath)
      if (!stat.isFile()) throw new Error('not a regular file')
      size = stat.size
    } catch (error) {
      throw new Error(`missing bundle file for "${key}": ${file} (${error.message})`)
    }
    return { key, file, bytes: size }
  })
}

export function checkBundle(distDir, budgetBytes = BUNDLE_BUDGET_BYTES) {
  const manifestPath = resolve(distDir, '.vite', 'manifest.json')
  const manifest = readManifest(manifestPath)
  const files = collectInitialFiles(manifest, distDir)
  const totalBytes = files.reduce((sum, item) => sum + item.bytes, 0)
  return { manifestPath, files, totalBytes, budgetBytes }
}

function formatMb(bytes) {
  return `${(bytes / 1_000_000).toFixed(2)} MB`
}

function main() {
  let options
  try {
    options = parseArgs(process.argv.slice(2))
    const result = checkBundle(options.distDir)
    console.log(
      `Initial production JS: ${result.totalBytes} bytes (${formatMb(result.totalBytes)}) across ${result.files.length} chunk(s)`
    )
    for (const item of result.files) {
      console.log(`  ${item.key} -> ${item.file} (${item.bytes} bytes)`)
    }
    console.log(`Budget: ${result.budgetBytes} bytes (${formatMb(result.budgetBytes)})`)
    if (result.totalBytes > result.budgetBytes) {
      throw new Error(
        `initial production JS exceeds budget by ${result.totalBytes - result.budgetBytes} bytes`
      )
    }
    console.log('Bundle size check passed.')
  } catch (error) {
    console.error(`Bundle size check failed: ${error.message}`)
    process.exitCode = 1
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main()
}
