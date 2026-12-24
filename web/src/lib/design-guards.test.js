import { describe, expect, it } from 'vitest'
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join, relative } from 'node:path'

// Source guards for the design system (#698, #692). Each scans every .svelte
// file, so a new component can't quietly bring back what the sweep removed.
// The Token-Only rule (raw palette classes) lives in palette-contrast.test.js.

const SRC = new URL('..', import.meta.url).pathname

function svelteFiles(dir) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) return svelteFiles(path)
    return name.endsWith('.svelte') ? [path] : []
  })
}

const FILES = svelteFiles(SRC).map((path) => ({ name: relative(SRC, path), text: readFileSync(path, 'utf8') }))

function scriptFiles(dir) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) return scriptFiles(path)
    return name.endsWith('.js') && !name.endsWith('.test.js') ? [path] : []
  })
}

/** Every colour token app.css defines (`--color-<name>:` in any theme). */
export function definedColorTokens(css) {
  return new Set([...css.matchAll(/--color-([a-z0-9-]+)\s*:/g)].map((m) => m[1]))
}

// A colour utility built on a token-like name: any name in one of the theme's
// token families (vault, surface, text, border, on, hue, status colours, …), or
// a name other design systems use (primary, secondary, accent). Tailwind
// generates nothing for an undefined token, so the class silently does nothing
// (#881, #1019).
const TOKEN_UTILITY = /(?<![\w-])(?:bg|text|border(?:-[trblxy])?|ring|divide|outline|fill|stroke|from|via|to|accent|caret|decoration|placeholder|shadow)-((?:primary|secondary|accent|vault|surface|text|border|placeholder|on|hue|switch|focus|success|warning|danger|info)(?:-[a-z0-9]+)*)(?:\/\d+)?(?![\w-])/g

/** Token-like colour utilities in `text` whose token `defined` lacks. */
export function undefinedColorTokens(text, defined) {
  return [...text.matchAll(TOKEN_UTILITY)].filter((m) => !defined.has(m[1])).map((m) => m[0])
}

/** [file:line, snippet] for every match of `re` in the sources. */
function findAll(re, keep = () => true) {
  const hits = []
  for (const { name, text } of FILES) {
    for (const m of text.matchAll(re)) {
      if (!keep(m[0], name)) continue
      const line = text.slice(0, m.index).split('\n').length
      hits.push(`${name}:${line} ${m[0].slice(0, 100).replace(/\s+/g, ' ')}`)
    }
  }
  return hits
}

/** True when an <svg> start tag names itself or is hidden from assistive tech. */
export function svgIsNamedOrHidden(tag) {
  return /\saria-hidden=("true"|\{true\})/.test(tag) || /\saria-label(ledby)?=/.test(tag) || /\srole="img"/.test(tag)
}

describe('svgIsNamedOrHidden', () => {
  it('accepts hidden and named icons and rejects bare ones', () => {
    expect(svgIsNamedOrHidden('<svg aria-hidden="true" class="w-4 h-4">')).toBe(true)
    expect(svgIsNamedOrHidden('<svg role="img" aria-label="Size over time">')).toBe(true)
    expect(svgIsNamedOrHidden('<svg aria-labelledby="t1">')).toBe(true)
    expect(svgIsNamedOrHidden('<svg class="w-4 h-4" fill="none">')).toBe(false)
    expect(svgIsNamedOrHidden('<svg aria-hidden="false">')).toBe(false)
  })
})

describe('undefinedColorTokens', () => {
  const defined = new Set(['vault', 'on-vault', 'surface', 'surface-2', 'surface-3'])
  it('flags utilities on tokens the theme does not define (#881)', () => {
    expect(undefinedColorTokens('class="bg-primary/15 border-primary/40 text-on-primary bg-surface-1 ring-surface-9"', defined))
      .toEqual(['bg-primary/15', 'border-primary/40', 'text-on-primary', 'bg-surface-1', 'ring-surface-9'])
  })
  it('flags an undefined name in any token family (#1019)', () => {
    expect(undefinedColorTokens('class="hover:text-vault-hover text-accent bg-danger-soft border-success-text focus:ring-vault-ring/50"', defined))
      .toEqual(['text-vault-hover', 'text-accent', 'bg-danger-soft', 'border-success-text', 'ring-vault-ring/50'])
  })
  it('accepts defined tokens and unrelated classes', () => {
    expect(undefinedColorTokens('class="bg-surface-2 text-on-vault bg-vault/10 btn-primary primaryActionLabel text-sm border-2"', defined)).toEqual([])
  })
  it('reads every theme\'s colour tokens from CSS', () => {
    expect([...definedColorTokens(':root { --color-vault: #000; } .dark { --color-on-vault:#fff; --spacing: 1px }')]).toEqual(['vault', 'on-vault'])
  })
})

// Status colours on a chart's series, density bar or marker (#937). Amber
// means act or chosen, green means verified, so a fill that only tells one
// category or backup type from another uses a hue-* token. Checks the script
// (series and marker tables), aria-hidden decorative parts (swatches, bars,
// markers) and SVG shapes. A focus, selected or pressed variant may keep amber.
const STATUS_FILL = /(?<![\w-])((?:[\w[\]-]+:)*)(?:bg|border(?:-[trblxy])?|fill|stroke|ring|outline)-(?:vault|success|warning|danger|info)(?:\/\d+)?(?![\w-])|--color-(?:vault|success|warning|danger|info)(?![\w-])/g
const STATE_VARIANT = /focus|selected|pressed|checked/
const DECORATIVE_PART = /<(?:rect|circle|ellipse|path|line|polyline|polygon)\b(?:[^>{]|\{[^}]*\})*>|<\w+\b(?:[^>{]|\{[^}]*\})*\saria-hidden="true"(?:[^>{]|\{[^}]*\})*>/g

/** [line, token] for every status colour a chart source paints a series, bar or marker with. */
export function chartStatusFills(source) {
  const regions = []
  for (const m of source.matchAll(/<script\b[^>]*>[\s\S]*?<\/script\b[^>]*>/gi)) regions.push([m.index, m[0]])
  for (const m of source.matchAll(DECORATIVE_PART)) regions.push([m.index, m[0]])
  const hits = []
  for (const [start, text] of regions) {
    for (const m of text.matchAll(STATUS_FILL)) {
      if (m[1] && STATE_VARIANT.test(m[1])) continue
      hits.push(`${source.slice(0, start + m.index).split('\n').length}: ${m[0]}`)
    }
  }
  return hits
}

describe('chartStatusFills (#937)', () => {
  it('flags status colours in series tables, marker helpers, decorative parts and SVG fills', () => {
    const src = [
      '<script>',
      "  const CATEGORIES = [{ key: 'vms', color: 'var(--color-vault)' }]",
      "  function dotClass() { return 'bg-warning border-warning' }",
      '</script>',
      '<span aria-hidden="true" class="block {full ? \'bg-vault/70 group-hover:bg-vault\' : \'border-vault\'}"></span>',
      '<rect x="0" fill="var(--color-success)" />',
    ].join('\n')
    expect(chartStatusFills(src)).toEqual([
      '2: --color-vault', '3: bg-warning', '3: border-warning',
      '5: bg-vault/70', '5: group-hover:bg-vault', '5: border-vault', '6: --color-success',
    ])
  })
  it('accepts hue and neutral fills, labelled status chips and selected or focus states', () => {
    const src = [
      '<script>',
      "  const CATEGORIES = [{ key: 'vms', color: 'var(--color-hue-purple-bg)' }, { key: 'x', color: 'var(--color-text-dim)' }]",
      '</script>',
      '<span aria-hidden="true" class="bg-hue-blue-bg border-hue-blue-bg bg-text-dim focus-visible:ring-vault aria-pressed:bg-vault"></span>',
      '<li class="{selected ? \'border-vault ring-1 ring-vault\' : \'border-border\'}">',
      '<span class="bg-success/15 text-success">Verified</span>',
      '<svg aria-hidden="true" class="w-4 h-4 text-warning" stroke="currentColor"><path d="M0 0" /></svg>',
    ].join('\n')
    expect(chartStatusFills(src)).toEqual([])
  })
})

// A time of day formatted outside the shared formatter (#928). Every visible,
// tooltip and spoken time comes from formatTime/formatDateTime in utils.js, so
// they all follow Unraid's time format. Flags any toLocaleTimeString call and a
// bare toLocaleString() on a timestamp (a Date, or a name that reads as one);
// toLocaleString() on a count is number formatting and is fine.
const DATE_RECEIVER = /(?:\bnew Date\((?:[^()]|\([^()]*\))*\)|\b(?:d|dt|date|when|ts|timestamp|\w*(?:Time|_time|Date|_date|At|_at|Timestamp|_timestamp)))\)?$/

/** [line, call] for every time-of-day formatting call in `source`. */
export function localTimeCalls(source) {
  const hits = []
  for (const m of source.matchAll(/\.toLocaleTimeString\(|\.toLocaleString\(\s*\)/g)) {
    const before = source.slice(Math.max(0, m.index - 200), m.index)
    if (m[0].startsWith('.toLocaleString') && !DATE_RECEIVER.test(before)) continue
    const line = source.slice(0, m.index).split('\n').length
    hits.push(`${line}: ${source.slice(source.lastIndexOf('\n', m.index) + 1, m.index + m[0].length).trim()}`)
  }
  return hits
}

describe('localTimeCalls (#928)', () => {
  it('flags time-of-day formatting on a timestamp', () => {
    expect(localTimeCalls("d.toLocaleTimeString([], { hour: '2-digit' })")).toHaveLength(1)
    expect(localTimeCalls('{new Date(entry.mod_time).toLocaleString()}')).toHaveLength(1)
    expect(localTimeCalls('return `${d.toLocaleString()} (${rel})`')).toHaveLength(1)
    expect(localTimeCalls('created_at.toLocaleString()')).toHaveLength(1)
  })

  it('accepts counts and date-only formatting', () => {
    expect(localTimeCalls('{total.toLocaleString()} files')).toEqual([])
    expect(localTimeCalls('{(rt.num_gc ?? 0).toLocaleString()}')).toEqual([])
    expect(localTimeCalls('{model.leafCount(i).toLocaleString()}')).toEqual([])
    expect(localTimeCalls("d.toLocaleDateString(undefined, { month: 'short' })")).toEqual([])
  })
})

describe('design-system source guards', () => {
  it('uses only colour tokens app.css defines, in components and lib scripts (#881)', () => {
    const defined = definedColorTokens(readFileSync(join(SRC, 'app.css'), 'utf8'))
    expect(defined.has('vault') && defined.has('surface-2')).toBe(true)
    const sources = [...FILES, ...scriptFiles(SRC).map((path) => ({ name: relative(SRC, path), text: readFileSync(path, 'utf8') }))]
    const hits = []
    for (const { name, text } of sources) {
      for (const cls of undefinedColorTokens(text, defined)) hits.push(`${name}: ${cls}`)
    }
    expect(hits).toEqual([])
  })

  it('gives every <svg> aria-hidden="true" or an accessible name (#692)', () => {
    expect(findAll(/<svg\b[^>]*>/gs, (tag) => !svgIsNamedOrHidden(tag))).toEqual([])
  })

  it('sets no text size in pixels, so the 12px floor and browser zoom hold (#698)', () => {
    expect(findAll(/\btext-\[\d+(\.\d+)?px\]/g)).toEqual([])
    // CSS pixel sizes and SVG font-size attributes (user units scale with the chart).
    expect(findAll(/font-size:\s*\d+(\.\d+)?px|font-size=["']?\d/g)).toEqual([])
  })

  it('draws busy rings only in Spinner and InlineSpinner (#698)', () => {
    expect(findAll(/\banimate-spin\b/g, (_m, name) => !/(^|\/)(Inline)?Spinner\.svelte$/.test(name))).toEqual([])
  })

  it('renders every switch from the Switch component (#698)', () => {
    expect(findAll(/role="switch"/g, (_m, name) => !name.endsWith('Switch.svelte'))).toEqual([])
    expect(findAll(/class="sr-only peer"/g, (_m, name) => !name.endsWith('Switch.svelte'))).toEqual([])
  })

  it('colours chart series, density bars and markers with hues, not status tokens (#937)', () => {
    const charts = FILES.filter(({ name }) => /(^|\/)(\w*Chart|RestorePointTimeline)\.svelte$/.test(name))
    expect(charts.map(({ name }) => name)).toEqual(expect.arrayContaining(['components/SizeChart.svelte', 'components/RestorePointTimeline.svelte']))
    const hits = charts.flatMap(({ name, text }) => chartStatusFills(text).map((hit) => `${name}:${hit}`))
    expect(hits, 'use a hue-* token for a series or marker and a neutral token for a density bar').toEqual([])
  })

  it('formats times of day only in the shared formatter in utils.js (#928)', () => {
    const sources = [...FILES, ...scriptFiles(SRC).map((path) => ({ name: relative(SRC, path), text: readFileSync(path, 'utf8') }))]
    const hits = sources
      .filter(({ name }) => name !== 'lib/utils.js')
      .flatMap(({ name, text }) => localTimeCalls(text).map((hit) => `${name}:${hit}`))
    expect(hits, 'use formatTime or formatDateTime from lib/utils.js').toEqual([])
  })

  it('calls a Restore Point a Restore Point, not a backup snapshot (#917)', () => {
    expect(findAll(/backup snapshots?/gi), 'GLOSSARY.md: say Restore Point').toEqual([])
  })

  it('calls protection tracking by its name, not Backup Targets (#917)', () => {
    expect(findAll(/Backup Targets/g), 'GLOSSARY.md: "target" is avoided for Destinations').toEqual([])
  })

  it('keeps every busy ConfirmDialog worded with a busyLabel (#698)', () => {
    const missing = findAll(/<ConfirmDialog\b[\s\S]*?\/>|<ConfirmDialog\b[\s\S]*?<\/ConfirmDialog>/g, (block) => /\sbusy=/.test(block) && !/\sbusyLabel=/.test(block))
    expect(missing).toEqual([])
  })
})
