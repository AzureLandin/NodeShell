import { readdirSync, readFileSync } from 'node:fs'
import { basename, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'
import ts from 'typescript'
import { describe, expect, it } from 'vitest'

const srcRoot = fileURLToPath(new URL('../../src/', import.meta.url))
const localeDir = resolve(srcRoot, 'renderer/src/i18n/locales')

type LeafMap = Record<string, string>

function readLocale(name: 'en' | 'zh'): LeafMap {
  const parsed: unknown = JSON.parse(readFileSync(resolve(localeDir, `${name}.json`), 'utf8'))
  const leaves: LeafMap = {}
  const visit = (value: unknown, prefix: string): void => {
    if (value !== null && typeof value === 'object' && !Array.isArray(value)) {
      for (const [key, child] of Object.entries(value)) {
        visit(child, prefix ? `${prefix}.${key}` : key)
      }
      return
    }
    leaves[prefix] = String(value)
  }
  visit(parsed, '')
  return leaves
}

const en = readLocale('en')
const zh = readLocale('zh')

function placeholders(value: string): string[] {
  return [...value.matchAll(/{{\s*([\w.]+)\s*}}/g)].map((match) => match[1]).sort()
}

function sourceFiles(directory = srcRoot): string[] {
  return readdirSync(directory, { withFileTypes: true }).flatMap((entry) => {
    const path = resolve(directory, entry.name)
    if (entry.isDirectory()) return sourceFiles(path)
    return /\.tsx?$/.test(entry.name) ? [path] : []
  })
}

interface SourceTokens {
  /** Every string literal, including validation keys and helper-returned t() keys. */
  literals: Set<string>
  /** Literal heads of dynamic keys such as `settings.mcpFormat.${format}`. */
  templatePrefixes: string[]
}

function collectSourceTokens(): SourceTokens {
  const literals = new Set<string>()
  const templatePrefixes: string[] = []
  for (const filePath of sourceFiles()) {
    const kind = filePath.endsWith('.tsx') ? ts.ScriptKind.TSX : ts.ScriptKind.TS
    const source = ts.createSourceFile(
      basename(filePath),
      readFileSync(filePath, 'utf8'),
      ts.ScriptTarget.Latest,
      true,
      kind
    )
    const visit = (node: ts.Node): void => {
      if (ts.isStringLiteral(node) || ts.isNoSubstitutionTemplateLiteral(node)) {
        literals.add(node.text)
      }
      if (ts.isTemplateExpression(node) && /^[A-Za-z][\w.]*\.$/.test(node.head.text)) {
        templatePrefixes.push(node.head.text)
      }
      ts.forEachChild(node, visit)
    }
    visit(source)
  }
  return { literals, templatePrefixes }
}

const tokens = collectSourceTokens()

/** Only en ships CLDR _one suffixes; both locales share the base key. */
function isEnglishOnlyPlural(key: string): boolean {
  if (!key.endsWith('_one')) return false
  const base = key.slice(0, -'_one'.length)
  return base in en && base in zh && en[key] !== en[base]
}

describe('i18n locale integrity', () => {
  it('recognises direct, dynamic and helper-based translation keys in source', () => {
    expect(tokens.literals.has('settings.open')).toBe(true)
    expect(tokens.literals.has('form.nameRequired')).toBe(true)
    expect(tokens.literals.has('agent.toolRan')).toBe(true)
    expect(tokens.literals.has('permission.toolRunCommand')).toBe(true)
    expect(tokens.templatePrefixes).toContain('settings.mcpFormat.')
  })

  it('keeps en and zh key sets aligned apart from distinct CLDR _one plurals', () => {
    const missingInZh = Object.keys(en).filter((key) => !(key in zh) && !isEnglishOnlyPlural(key))
    const missingInEn = Object.keys(zh).filter(
      (key) =>
        !(key in en) &&
        !(
          key.endsWith('_one') &&
          key.slice(0, -4) in en &&
          key.slice(0, -4) in zh &&
          zh[key] !== zh[key.slice(0, -4)]
        )
    )

    expect({ missingInZh, missingInEn }).toEqual({ missingInZh: [], missingInEn: [] })
  })

  it('uses the same interpolation variables in both locales', () => {
    const mismatches = Object.keys(en)
      .filter((key) => key in zh)
      .filter((key) => placeholders(en[key]).join(',') !== placeholders(zh[key]).join(','))
      .map((key) => `${key}: en=[${placeholders(en[key])}] zh=[${placeholders(zh[key])}]`)

    expect(mismatches).toEqual([])
  })

  it('references every leaf key from application source', () => {
    const isReferenced = (key: string): boolean => {
      if (tokens.literals.has(key)) return true
      if (tokens.templatePrefixes.some((prefix) => key.startsWith(prefix))) return true
      if (key.endsWith('_one') && tokens.literals.has(key.slice(0, -'_one'.length))) return true
      return false
    }
    const unreferenced = [...new Set([...Object.keys(en), ...Object.keys(zh)])].filter(
      (key) => !isReferenced(key)
    )

    expect(unreferenced).toEqual([])
  })
})
