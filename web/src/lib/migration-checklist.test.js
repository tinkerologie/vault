import { describe, it, expect } from 'vitest'
import {
  buildChecklistItems,
  defaultCheckedMap,
  destinationOverlapsRoots,
  getSelectedItemKeys,
  pathsOverlap,
  sessionHasConfig,
  validateDestPathAgainstRoots,
} from './migration-checklist.js'

describe('pathsOverlap', () => {
  it('detects root path overlapping any absolute child path', () => {
    expect(pathsOverlap('/', '/mnt/user/x')).toBe(true)
    expect(pathsOverlap('/mnt/user/x', '/')).toBe(true)
    expect(pathsOverlap('///', '/mnt/user/x')).toBe(true)
    expect(pathsOverlap('/', '/')).toBe(true)
  })

  it('handles trailing slashes, exact matches, and nested paths', () => {
    expect(pathsOverlap('/mnt/user/backups/', '/mnt/user/backups')).toBe(true)
    expect(pathsOverlap('/mnt/user/backups', '/mnt/user/backups')).toBe(true)
    expect(pathsOverlap('/mnt/user/backups/sub/dir', '/mnt/user/backups')).toBe(true)
    expect(pathsOverlap('/mnt/user/backups', '/mnt/user/backups/sub')).toBe(true)
  })

  it('does not treat sibling prefixes or empty inputs as overlapping', () => {
    expect(pathsOverlap('/mnt/user/backups2', '/mnt/user/backups')).toBe(false)
    expect(pathsOverlap('/mnt/user/backups', '/mnt/user/backups2')).toBe(false)
    expect(pathsOverlap('', '/mnt/user/backups')).toBe(false)
    expect(pathsOverlap('/mnt/user/backups', '   ')).toBe(false)
    expect(pathsOverlap('/', 'relative/path')).toBe(false)
  })
})

describe('validateDestPathAgainstRoots & destinationOverlapsRoots', () => {
  it('rejects overlapping local paths and allows disjoint or non-local destinations', () => {
    const roots = ['/mnt/user/appdatabackups']
    expect(validateDestPathAgainstRoots('/mnt/user/appdatabackups/sub', roots)).toMatch(/must not overlap/i)
    expect(validateDestPathAgainstRoots('/', roots)).toMatch(/must not overlap/i)
    expect(validateDestPathAgainstRoots('/mnt/user/vault-backups', roots)).toBe('')

    expect(
      destinationOverlapsRoots({ type: 'local', config: '{"path":"/mnt/user/appdatabackups"}' }, roots),
    ).toBe(true)
    expect(
      destinationOverlapsRoots({ type: 'local', config: '{"path":"/mnt/user/vault-backups"}' }, roots),
    ).toBe(false)
    expect(
      destinationOverlapsRoots({ type: 's3', config: '{"bucket":"bkp"}' }, roots),
    ).toBe(false)
  })
})

describe('sessionHasConfig', () => {
  it('detects config_path or settings_version > 0', () => {
    expect(sessionHasConfig({ config_path: '/boot/config/plugins/appdata.backup/config.json' })).toBe(true)
    expect(sessionHasConfig({ config_path: '', schedules: [{ settings_summary: { settings_version: 3 } }] })).toBe(true)
    expect(sessionHasConfig({ config_path: '', schedules: [{ settings_summary: { settings_version: 0 } }] })).toBe(false)
    expect(sessionHasConfig(null)).toBe(false)
  })
})

describe('buildChecklistItems', () => {
  it('returns preview_items verbatim when provided (including an explicit empty array)', () => {
    const preview = [
      { key: 'container:plex', item_type: 'container', item_name: 'plex', group: 'Media', stale: false, pre_checked: true },
      { key: 'flash:/boot', item_type: 'folder', item_name: 'Flash Drive', path: '/boot', preset: 'flash', pre_checked: true },
    ]
    const sc = { preview_items: preview, preview_containers: ['ignored'] }
    expect(buildChecklistItems(sc)).toEqual(preview)

    const emptyServerPreview = {
      preview_items: [],
      preview_containers: ['ignored'],
      settings_summary: {
        flash_backup: true,
        include_files: ['/mnt/user/appdata/custom'],
        container_order: ['plex'],
      },
    }
    expect(buildChecklistItems(emptyServerPreview)).toEqual([])
    expect(getSelectedItemKeys(emptyServerPreview, {})).toBeNull()
  })

  it('builds fallback checklist from config summary with groups, stale items, flash, and non-overlapping extra folders', () => {
    const sc = {
      schedule_key: 'main',
      source_root: '/mnt/user/appdatabackups',
      missing_containers: ['old-app'],
      settings_summary: {
        container_order: ['__grp__Media', 'plex', 'skipped-app', 'sonarr'],
        container_overrides: {
          plex: { group: 'Media' },
          'skipped-app': { skip: 'yes' },
          sonarr: { group: 'Media' },
          radarr: { group: 'Media' },
        },
        flash_backup: true,
        include_files: [
          '/mnt/user/appdata/custom/',
          '/mnt/user/appdatabackups/nested',
          'relative/ignored',
        ],
      },
    }

    const items = buildChecklistItems(sc)
    expect(items.map((it) => it.key)).toEqual([
      'container:plex',
      'container:sonarr',
      'container:radarr',
      'container:old-app',
      'flash:/boot',
      'folder:/mnt/user/appdata/custom',
    ])
    expect(items.find((it) => it.key === 'container:plex')).toMatchObject({
      group: 'Media',
      stale: false,
      pre_checked: true,
    })
    expect(items.find((it) => it.key === 'container:old-app')).toMatchObject({
      stale: true,
      pre_checked: false,
    })
    expect(items.find((it) => it.key === 'flash:/boot')).toMatchObject({
      preset: 'flash',
      path: '/boot',
      pre_checked: true,
    })
    expect(items.find((it) => it.key === 'folder:/mnt/user/appdata/custom')).toMatchObject({
      item_type: 'folder',
      item_name: 'custom',
      path: '/mnt/user/appdata/custom',
      pre_checked: true,
    })

    const defaults = defaultCheckedMap(sc)
    expect(defaults['container:plex']).toBe(true)
    expect(defaults['container:old-app']).toBe(false)
    expect(getSelectedItemKeys(sc, defaults)).toEqual([
      'container:plex',
      'container:sonarr',
      'container:radarr',
      'flash:/boot',
      'folder:/mnt/user/appdata/custom',
    ])
  })

  it('handles extra schedule ordering and returns empty list + null selected keys when no items exist', () => {
    const extra = {
      schedule_key: 'extra',
      settings_summary: {
        container_order: ['plex', 'sonarr'],
        extra_containers: ['sonarr', 'bazarr'],
      },
    }
    expect(buildChecklistItems(extra).map((it) => it.key)).toEqual([
      'container:sonarr',
      'container:bazarr',
    ])

    const empty = { schedule_key: 'main', settings_summary: {} }
    expect(buildChecklistItems(empty)).toEqual([])
    expect(getSelectedItemKeys(empty, {})).toBeNull()
  })
})
