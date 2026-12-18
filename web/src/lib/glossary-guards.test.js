import { describe, expect, it } from 'vitest'
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join, relative } from 'node:path'

// Glossary guards (#902). GLOSSARY.md names the term Backup Passphrase and
// lists "backup password" under Avoid, so the docs, user-facing web source
// and the daemon's and CLI's Go messages must not bring the old wording back. Test files are excluded, as are
// released CHANGELOG entries (CHANGELOG.md is not scanned).

const ROOT = new URL('../../../', import.meta.url).pathname
const SRC = join(ROOT, 'web/src')
const DOCS = join(ROOT, 'docs')

/** Every file under `dir` that `keep` accepts. */
function walk(dir, keep) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) return walk(path, keep)
    return keep(name) ? [path] : []
  })
}

const isTest = (name) => /\.test\.[cm]?[jt]s$/.test(name)
const DOC_FILES = walk(DOCS, (name) => name.endsWith('.md'))
const WEB_FILES = walk(SRC, (name) => /\.(svelte|[cm]?[jt]s)$/.test(name) && !isTest(name))
// Error and log text from the daemon and CLI reaches operators as is.
const GO_FILES = ['internal', 'cmd'].flatMap((dir) => walk(join(ROOT, dir), (name) => name.endsWith('.go') && !name.endsWith('_test.go')))

// "backup password", "Backup-Password", across a line break, any case; and a
// Settings → Encryption path, bold or plain, that skips the Security tab.
const AVOIDED = [
  { term: 'backup password', re: /backup[\s-]+password/gi },
  { term: 'Settings → Encryption', re: /settings(?:\*\*)?\s*(?:→|->|>)\s*(?:\*\*)?encryption/gi },
]

/** [line, term] for every avoided term in `text`. */
export function avoidedTerms(text) {
  const hits = []
  for (const { term, re } of AVOIDED) {
    for (const m of text.matchAll(re)) {
      hits.push(`${text.slice(0, m.index).split('\n').length}: ${term} ("${m[0].replace(/\s+/g, ' ')}")`)
    }
  }
  return hits
}

function scan(files) {
  return files.flatMap((path) => avoidedTerms(readFileSync(path, 'utf8')).map((hit) => `${relative(ROOT, path)}:${hit}`))
}

describe('avoidedTerms', () => {
  it('flags "backup password" in any case, hyphenated or wrapped', () => {
    expect(avoidedTerms('Enter the backup password.')).toHaveLength(1)
    expect(avoidedTerms('### Step 2 — Backup Password')).toHaveLength(1)
    expect(avoidedTerms('the backup-password escrow')).toHaveLength(1)
    expect(avoidedTerms('without a backup\npassword')).toEqual(['1: backup password ("backup password")'])
  })

  it('flags a Settings → Encryption path that skips Security', () => {
    expect(avoidedTerms('Re-check Settings → Encryption')).toHaveLength(1)
    expect(avoidedTerms('**Settings** → **Encryption**')).toHaveLength(1)
    expect(avoidedTerms('**Settings**->Encryption')).toHaveLength(1)
    expect(avoidedTerms('Settings > Encryption')).toHaveLength(1)
  })

  it('accepts the glossary wording', () => {
    expect(avoidedTerms('Enter the Backup Passphrase under Settings → Security → Encryption.')).toEqual([])
    expect(avoidedTerms('Open **Settings** → **Security** → **Encryption**.')).toEqual([])
    expect(avoidedTerms('`passphrase` and VAULT_BACKUP_PASSPHRASE, storage passwords')).toEqual([])
  })
})

describe('glossary source guards (#902)', () => {
  it('scans the docs and the web source', () => {
    expect(DOC_FILES.length).toBeGreaterThan(5)
    expect(WEB_FILES.length).toBeGreaterThan(50)
  })

  it('says Backup Passphrase, never "backup password", in the docs', () => {
    expect(scan(DOC_FILES)).toEqual([])
  })

  it('says Backup Passphrase, never "backup password", in user-facing web source', () => {
    expect(scan(WEB_FILES)).toEqual([])
  })

  it('says Backup Passphrase, never "backup password", in Go messages', () => {
    expect(GO_FILES.length).toBeGreaterThan(100)
    expect(scan(GO_FILES)).toEqual([])
  })
})
