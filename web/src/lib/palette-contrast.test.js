import { describe, expect, it } from 'vitest'
import { readFileSync, readdirSync, statSync } from 'node:fs'
import { join } from 'node:path'

// Colour-only styles (#590 Dracula, #591 Catppuccin): reads the palette blocks
// from app.css and checks every text/surface pair the components use against
// WCAG 2.2 AA – 4.5:1 for text, 3:1 for UI parts. axe in tests/contrast.spec.ts
// measures rendered text; this covers the pairs axe cannot see (borders, dots,
// fills, focus rings) and fails at the token, before any page renders.

const SRC = new URL('..', import.meta.url).pathname
const CSS = readFileSync(join(SRC, 'app.css'), 'utf8')

/** @returns {Map<string, string>} custom properties declared in one top-level block */
function block(selector) {
  const head = selector === '@theme' ? '@theme' : selector.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
  const match = CSS.match(new RegExp(`^${head} \\{([^}]*)\\}`, 'm'))
  if (!match) throw new Error(`app.css has no ${selector} block`)
  const vars = new Map()
  for (const [, name, value] of match[1].replace(/\/\*[\s\S]*?\*\//g, '').matchAll(/(--[\w-]+)\s*:\s*([^;]+);/g)) {
    vars.set(name, value.trim())
  }
  return vars
}

// The cascade each style sees on <html>, lowest precedence first. The last
// block is the style's own and must define every token by itself.
const THEMES = {
  dracula: ['@theme', '.dark', '.theme-dracula'],
  'catppuccin latte': ['@theme', '.theme-catppuccin'],
  'catppuccin mocha': ['@theme', '.dark', '.theme-catppuccin', '.theme-catppuccin.dark'],
}

// Styles that build on the Default tokens (#684). They lean on Tailwind's own
// palette for hues, so only the UI parts below are checked here; axe in
// tests/contrast.spec.ts measures their text.
const BASE_THEMES = {
  'default light': ['@theme'],
  'default dark': ['@theme', '.dark'],
  '1-bit light': ['@theme', '.theme-1bit'],
  '1-bit dark': ['@theme', '.dark', '.theme-1bit', '.theme-1bit.dark'],
  'retro light': ['@theme', '.theme-retro'],
  'retro dark': ['@theme', '.dark', '.theme-retro', '.theme-retro.dark'],
}

function palette(chain) {
  const merged = new Map()
  for (const sel of chain) for (const [k, v] of block(sel)) merged.set(k, v)
  const resolve = (name, seen = []) => {
    if (seen.includes(name)) throw new Error(`cycle: ${[...seen, name].join(' -> ')}`)
    const value = merged.get(name)
    if (value === undefined) throw new Error(`${name} is not defined`)
    const ref = value.match(/^var\((--[\w-]+)\)$/)
    if (ref) return resolve(ref[1], [...seen, name])
    if (!/^#[0-9a-f]{6}$/i.test(value)) throw new Error(`${name} is ${value}, expected a #rrggbb hex`)
    return value.toLowerCase()
  }
  return (name) => resolve(`--color-${name}`)
}

const rgb = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16))
const luminance = (hex) => {
  const [r, g, b] = rgb(hex).map((v) => {
    const c = v / 255
    return c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
  })
  return 0.2126 * r + 0.7152 * g + 0.0722 * b
}
const ratio = (a, b) => {
  const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x)
  return (hi + 0.05) / (lo + 0.05)
}
/** `fg` at `alpha` over an opaque `bg`, as bg-x/15 paints it. */
const over = (fg, alpha, bg) =>
  '#' + rgb(fg).map((v, i) => Math.round(v * alpha + rgb(bg)[i] * (1 - alpha)).toString(16).padStart(2, '0')).join('')

const SEMANTIC = [
  'vault', 'vault-dark', 'vault-text', 'vault-light', 'on-vault', 'on-status', 'placeholder', 'focus-ring', 'switch-off', 'switch-edge',
  'surface', 'surface-2', 'surface-3', 'surface-4', 'surface-5', 'border', 'border-hover',
  'text', 'text-muted', 'text-dim', 'success', 'danger', 'warning', 'info',
  ...['blue', 'purple', 'emerald', 'cyan', 'amber', 'rose', 'orange'].flatMap((h) => [`hue-${h}`, `hue-${h}-bg`]),
  'switch-thumb',
]

const FAMILIES = 'slate|gray|zinc|neutral|stone|red|orange|amber|yellow|lime|green|emerald|teal|cyan|sky|blue|indigo|violet|purple|fuchsia|pink|rose'
const UTILITY = new RegExp(`(?<![\\w-])(?:[\\w-]+:)*(?:bg|text|border|ring|outline|fill|stroke|from|via|to|accent|divide|decoration|shadow)-(${FAMILIES})-(\\d{2,3})\\b`, 'g')

function sources(dir) {
  return readdirSync(dir).flatMap((name) => {
    const path = join(dir, name)
    if (statSync(path).isDirectory()) return sources(path)
    return /\.(svelte|js)$/.test(name) && !/\.test\.js$/.test(name) ? [path] : []
  })
}

/** Every raw Tailwind palette colour a component paints with, e.g. bg-amber-500/15 -> amber-500. */
function paletteShadesInUse() {
  const shades = new Set()
  for (const file of sources(SRC)) {
    const text = readFileSync(file, 'utf8')
    for (const [, family, shade] of text.matchAll(UTILITY)) shades.add(`${family}-${shade}`)
    if (/(?<![\w-])(?:[\w-]+:)*bg-white\b/.test(text)) shades.add('white')
  }
  return [...shades].sort()
}

/**
 * Focus rings and switches (#684, #749), for every style. The off track
 * (switch-off) and on track (vault) meet 3:1 directly against card surfaces
 * and their thumbs (switch-thumb when off, on-vault when on), with no harsh
 * outline rings needed.
 */
function controlPairs(c) {
  const list = []
  const add = (label, fg, bg, min) => list.push([label, fg, bg, min])
  for (const s of ['surface', 'surface-2', 'surface-3']) add(`focus ring on ${s}`, c('focus-ring'), c(s), 3)
  for (const s of ['surface', 'surface-2']) {
    add(`off switch track on ${s}`, c('switch-off'), c(s), 3)
    add(`on switch track on ${s}`, c('vault'), c(s), 3)
  }
  add('off switch thumb on its track', c('switch-thumb'), c('switch-off'), 3)
  add('on switch thumb on its track', c('on-vault'), c('vault'), 3)
  return list
}

/** [label, foreground, background, minimum] for one palette. */
function pairs(c) {
  const list = []
  const add = (label, fg, bg, min) => list.push([label, fg, bg, min])
  const panels = ['surface', 'surface-2', 'surface-3']
  const textTokens = ['text', 'text-muted', 'text-dim', 'placeholder', 'vault-text', 'success', 'danger', 'warning', 'info',
    ...['blue', 'purple', 'emerald', 'cyan', 'amber', 'rose', 'orange'].map((h) => `hue-${h}`)]

  // Text on every panel it sits on; hover rows and secondary buttons use surface-4.
  for (const t of textTokens) for (const s of panels) add(`${t} on ${s}`, c(t), c(s), 4.5)
  for (const t of ['text', 'text-muted']) add(`${t} on surface-4`, c(t), c('surface-4'), 4.5)

  // Status and accent tints (alert panels at /5 and /10, badges at /15) carry
  // body text on any panel, and dim or coloured text on the page and on cards.
  const own = { success: 'success', danger: 'danger', warning: 'warning', info: 'info', vault: 'vault-text' }
  for (const [tint, fgOwn] of Object.entries(own)) {
    for (const a of [0.05, 0.1, 0.15]) {
      for (const s of panels) {
        for (const t of ['text', 'text-muted']) add(`${t} on ${tint}/${a * 100} over ${s}`, c(t), over(c(tint), a, c(s)), 4.5)
      }
      for (const s of ['surface', 'surface-2']) {
        for (const t of ['text-dim', fgOwn]) add(`${t} on ${tint}/${a * 100} over ${s}`, c(t), over(c(tint), a, c(s)), 4.5)
      }
    }
    // Logs: a level badge (/15) on its row's /7 tint.
    for (const s of ['surface', 'surface-2']) {
      add(`${fgOwn} badge on a ${tint} log row over ${s}`, c(fgOwn), over(c(tint), 0.15, over(c(tint), 0.07, c(s))), 4.5)
    }
  }
  // Selected tiles (bg-vault/10, /20) with their label.
  for (const a of [0.1, 0.2]) for (const s of ['surface', 'surface-2']) add(`vault-text on vault/${a * 100} tile over ${s}`, c('vault-text'), over(c('vault'), a, c(s)), 4.5)

  // Categorical chips: hue text on its tint base (#698).
  const chips = [
    ...['blue', 'purple', 'emerald', 'cyan', 'amber', 'orange'].map((h) => [`hue-${h}`, `hue-${h}-bg`, 0.15]),
    ['hue-purple', 'hue-purple-bg', 0.1], ['hue-rose', 'hue-rose-bg', 0.1], ['hue-amber', 'hue-amber-bg', 0.25],
    ['hue-amber', 'hue-amber-bg', 0.1], ['text', 'hue-amber-bg', 0.1], ['text-muted', 'hue-amber-bg', 0.1],
  ]
  for (const [t, tint, a] of chips) {
    for (const s of ['surface', 'surface-2']) add(`${t} on ${tint}/${a * 100} over ${s}`, c(t), over(c(tint), a, c(s)), 4.5)
  }
  // TypePicker (#710): the type's badge on the shared selected card (vault/10).
  for (const h of ['blue', 'purple', 'amber', 'emerald', 'cyan']) {
    add(`hue-${h} badge on a selected card`, c(`hue-${h}`), over(c(`hue-${h}-bg`), 0.15, over(c('vault'), 0.1, c('surface-2'))), 4.5)
  }

  // Labels on solid fills.
  add('on-vault on vault', c('on-vault'), c('vault'), 4.5)
  add('on-vault on vault-dark (hover)', c('on-vault'), c('vault-dark'), 4.5)
  for (const t of ['success', 'danger', 'warning', 'info']) add(`on-status on ${t}`, c('on-status'), c(t), 4.5)
  add('on-status on danger/90 (hover)', c('on-status'), over(c('danger'), 0.9, c('surface')), 4.5)

  // UI parts, 3:1 against what sits next to them.
  for (const s of ['surface', 'surface-2']) add(`border on ${s}`, c('border'), c(s), 3)
  list.push(...controlPairs(c))
  add('unprotected status dot', c('surface-5'), c('surface-3'), 3)
  add('protected status dot', c('success'), over(c('success'), 0.05, c('surface-2')), 3)
  add('pending status dot', c('hue-amber-bg'), over(c('hue-amber-bg'), 0.05, c('surface-2')), 3)
  for (const fill of ['vault', 'hue-amber-bg', 'hue-rose-bg']) add(`capacity fill ${fill} on its track`, c(fill), c('surface-3'), 3)
  add('dedup fill on its track', c('vault'), over(c('hue-emerald-bg'), 0.2, c('surface-2')), 3)
  add('selected card border', c('vault'), over(c('vault'), 0.1, c('surface-2')), 3)
  add('active-run dot', c('hue-orange-bg'), c('surface-2'), 3)
  // Chart series and Restore Point type markers on their card (#937); the
  // Folders series uses hue-cyan, already held to 4.5:1 as text above.
  for (const h of ['blue', 'purple', 'rose']) add(`hue-${h}-bg chart fill on surface-2`, c(`hue-${h}-bg`), c('surface-2'), 3)
  add('density bar on its card', c('text-dim'), c('surface-2'), 3)
  return list
}

describe.each(Object.entries(THEMES))('%s palette', (name, chain) => {
  const own = block(chain.at(-1))
  const c = palette(chain)

  it('defines every semantic token itself, so no Default value leaks through', () => {
    expect(SEMANTIC.filter((t) => !own.has(`--color-${t}`))).toEqual([])
  })

  it('resolves every token to a hard-coded hex value', () => {
    for (const t of SEMANTIC) expect(() => c(t), t).not.toThrow()
  })

  it('meets WCAG AA for every text, fill and UI-part pair', () => {
    const failures = pairs(c)
      .map(([label, fg, bg, min]) => ({ label, fg, bg, ratio: +ratio(fg, bg).toFixed(2), min }))
      .filter((p) => p.ratio < p.min)
    expect(failures).toEqual([])
  })
})

describe.each(Object.entries(BASE_THEMES))('%s palette', (name, chain) => {
  const c = palette(chain)

  it('meets 3:1 for focus rings and switch boundaries', () => {
    const failures = controlPairs(c)
      .map(([label, fg, bg, min]) => ({ label, fg, bg, ratio: +ratio(fg, bg).toFixed(2), min }))
      .filter((p) => p.ratio < p.min)
    expect(failures).toEqual([])
  })
})

describe('focus ring and switch rules', () => {
  const rule = (selector) => {
    const at = CSS.indexOf(selector)
    expect(at, `app.css has a rule for ${selector}`).toBeGreaterThan(-1)
    return CSS.slice(at, CSS.indexOf('}', at))
  }

  it('draws the global focus ring in the focus-ring token', () => {
    expect(rule('*:focus-visible {')).toMatch(/outline: 2px solid var\(--color-focus-ring\)/)
  })

  it('uses high-contrast track and thumb tokens in the one Switch', () => {
    const sw = readFileSync(join(SRC, 'components/Switch.svelte'), 'utf8')
    expect(sw).toContain("'bg-switch-off'")
    expect(sw).toContain("'bg-vault'")
    expect(sw).toContain('bg-on-vault')
    expect(sw).toContain('bg-switch-thumb')
    // The visually hidden checkbox's focus shows on its track.
    expect(rule('input.peer:focus-visible + .switch-track')).toMatch(/outline: 2px solid var\(--color-focus-ring\)/)
  })
})

describe('Token-Only rule (#698)', () => {
  it('leaves no raw Tailwind palette class in any component', () => {
    expect(paletteShadesInUse(), 'use a semantic token (surface-*, text*, status, hue-*, hue-*-bg) instead').toEqual([])
  })
})

describe.each([['dracula'], ['catppuccin mocha']])('%s switch thumbs', (name) => {
  it('stand out from the off track at 3:1', () => {
    const c = palette(THEMES[name])
    expect(ratio(c('switch-thumb'), c('surface-4'))).toBeGreaterThanOrEqual(3)
  })
})

describe('contrast helpers', () => {
  it('match the WCAG reference values', () => {
    expect(ratio('#000000', '#ffffff')).toBeCloseTo(21, 5)
    expect(ratio('#ffffff', '#ffffff')).toBe(1)
    // From #590: Dracula comment on background.
    expect(ratio('#6272a4', '#282a36')).toBeCloseTo(3.03, 2)
    expect(over('#ffffff', 0.5, '#000000')).toBe('#808080')
  })

  it('fail a pair below the threshold', () => {
    // Official Latte green on base is 2.96:1, which is why success is derived.
    expect(ratio('#40a02b', '#eff1f5')).toBeLessThan(4.5)
  })
})
