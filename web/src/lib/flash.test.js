import { describe, expect, it } from 'vitest'
import { flashOptions, flashScopeOfPoint, flashUnencrypted, isFlashItem, withFlashOptions } from './flash.js'

const flash = { item_type: 'folder', item_name: 'Flash Drive', settings: '{"path":"/boot","preset":"flash"}' }
const custom = { item_type: 'folder', item_name: 'boot', settings: '{"path":"/boot"}' }

describe('isFlashItem', () => {
  it('recognises the flash preset on folder items only', () => {
    expect(isFlashItem(flash)).toBe(true)
    expect(isFlashItem({ ...flash, settings: { preset: ' Flash ' } })).toBe(true)
    expect(isFlashItem(custom)).toBe(false)
    expect(isFlashItem({ ...flash, item_type: 'container' })).toBe(false)
    expect(isFlashItem({ item_type: 'folder', settings: 'not json' })).toBe(false)
    expect(isFlashItem(null)).toBe(false)
  })
})

describe('flashOptions', () => {
  it('defaults items saved before scopes to the whole drive without logs', () => {
    expect(flashOptions(flash)).toEqual({ scope: 'full', includeLogs: false })
  })
  it('reads explicit settings and ignores invalid ones', () => {
    expect(flashOptions({ settings: { flash_scope: 'config', include_logs: true } })).toEqual({ scope: 'config', includeLogs: true })
    expect(flashOptions({ settings: { flash_scope: 'all', include_logs: 'yes' } })).toEqual({ scope: 'full', includeLogs: false })
  })
})

describe('withFlashOptions', () => {
  it('writes the settings as JSON and keeps other keys', () => {
    const next = withFlashOptions({ ...flash, settings: '{"preset":"flash","exclude_paths":["x"]}' }, { scope: 'config' })
    expect(JSON.parse(next.settings)).toEqual({ preset: 'flash', exclude_paths: ['x'], flash_scope: 'config' })
    const logs = withFlashOptions(next, { includeLogs: true })
    expect(JSON.parse(logs.settings)).toMatchObject({ flash_scope: 'config', include_logs: true })
  })
})

describe('flashUnencrypted', () => {
  const plain = { id: 1, dedup_enabled: false }
  const dedup = { id: 2, dedup_enabled: true }
  it('warns for a Flash Drive item, no encryption and a plain Destination', () => {
    expect(flashUnencrypted({ encryption: 'none', items: [flash] }, plain)).toBe(true)
    expect(flashUnencrypted({ encryption: 'none', items: [flash] }, { supports: { keyfile_encryption: true }, config: { encryption_key: 'x' } })).toBe(false)
    expect(flashUnencrypted({ encryption: '', items: [flash] }, plain)).toBe(true)
    expect(flashUnencrypted({ encryption: 'none', items: [flash] }, { id: 3, type: 'pbs', dedup_enabled: false, config: '{}' })).toBe(true)
  })
  it('stays quiet when encrypted, deduplicated, unknown or not flash', () => {
    expect(flashUnencrypted({ encryption: 'age', items: [flash] }, plain)).toBe(false)
    expect(flashUnencrypted({ encryption: 'none', items: [flash] }, dedup)).toBe(false)
    expect(flashUnencrypted({ encryption: 'none', items: [flash] }, undefined)).toBe(false)
    expect(flashUnencrypted({ encryption: 'none', items: [custom] }, plain)).toBe(false)
    expect(flashUnencrypted({ encryption: 'none' }, plain)).toBe(false)
  })
})

describe('flashScopeOfPoint', () => {
  it('reads the recorded scope and treats older points as whole-drive', () => {
    const scoped = { metadata: JSON.stringify({ flash_items: { 'Flash Drive': { flash_scope: 'config' } } }) }
    expect(flashScopeOfPoint(scoped, 'Flash Drive')).toBe('config')
    expect(flashScopeOfPoint({ metadata: { flash_items: { 'Flash Drive': { flash_scope: 'full' } } } }, 'Flash Drive')).toBe('full')
    expect(flashScopeOfPoint(scoped, 'Other')).toBe('full')
    expect(flashScopeOfPoint({ metadata: '{not json' }, 'Flash Drive')).toBe('full')
    expect(flashScopeOfPoint(null, 'Flash Drive')).toBe('full')
  })
})
