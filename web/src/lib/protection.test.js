import { describe, expect, it } from 'vitest'
import { classifyProtection, ignoredCountLabel, ignoredNotFoundNote, protectedPercent, protectionState, splitIgnoredItems } from './protection.js'

const SUMMARY = {
  protected_keys: ['container:plex', 'container:grafana', 'folder:Flash Drive', 'folder:/mnt/user/docs'],
  out_of_date_keys: ['container:grafana'],
  pending_keys: ['vm:win11'],
  item_last_backup_at: { 'container:grafana': '2026-11-16T02:00:00Z' },
}
const DISCOVERED = {
  containers: [{ name: 'plex' }, { name: 'grafana' }, { name: 'telegraf' }],
  vms: [{ name: 'win11' }],
  folders: [{ name: 'Flash Drive', settings: { preset: 'flash' } }],
}
const ALL_AVAILABLE = { containers: true, vms: true, folders: true }

describe('protectionState', () => {
  it.each([
    ['container:plex', 'protected'],
    ['container:grafana', 'out_of_date'],
    ['vm:win11', 'pending'],
    ['container:telegraf', 'unprotected'],
  ])('%s is %s', (key, state) => {
    expect(protectionState(key, SUMMARY)).toBe(state)
  })

  it('is unknown, never protected, without a summary', () => {
    expect(protectionState('container:plex', null)).toBe('unknown')
  })
})

describe('classifyProtection', () => {
  it('counts every item once, in one state', () => {
    const result = classifyProtection({ summary: SUMMARY, discovered: DISCOVERED, available: ALL_AVAILABLE })
    expect(result.counts).toEqual({ total: 6, protected: 3, outOfDate: 1, pending: 1, unprotected: 1, ignored: 0 })
    expect(result.ignored).toEqual([])
    expect(result.known).toBe(true)
  })

  it('splits the Flash Drive from custom folders, which only jobs know about', () => {
    const { groups } = classifyProtection({ summary: SUMMARY, discovered: DISCOVERED, available: ALL_AVAILABLE })
    expect(groups.flash.map((it) => it.name)).toEqual(['Flash Drive'])
    expect(groups.folder.map((it) => it.name)).toEqual(['/mnt/user/docs'])
  })

  it('carries the last backup time for an out-of-date item', () => {
    const { groups } = classifyProtection({ summary: SUMMARY, discovered: DISCOVERED, available: ALL_AVAILABLE })
    const grafana = groups.container.find((it) => it.name === 'grafana')
    expect(grafana).toMatchObject({ state: 'out_of_date', lastBackupAt: '2026-11-16T02:00:00Z' })
  })

  it('falls back to job items when discovery is unavailable', () => {
    const result = classifyProtection({ summary: SUMMARY, discovered: {}, available: {} })
    expect(result.groups.container.map((it) => it.name)).toEqual(['plex', 'grafana'])
    expect(result.groups.vm.map((it) => it.name)).toEqual(['win11'])
    expect(result.groups.folder.map((it) => it.name)).toEqual(['Flash Drive', '/mnt/user/docs'])
    expect(result.counts.unprotected).toBe(0)
  })

  it('leaves out item types that are switched off', () => {
    const result = classifyProtection({
      summary: SUMMARY, discovered: DISCOVERED, available: ALL_AVAILABLE,
      enabled: { containers: false, vms: true, folders: false, flash: true },
    })
    expect(result.items.map((it) => it.key)).toEqual(['vm:win11', 'folder:Flash Drive'])
  })

  it('lists a discovered item only once', () => {
    const result = classifyProtection({ summary: SUMMARY, discovered: { containers: [{ name: 'plex' }, { name: 'plex' }] }, available: { containers: true } })
    expect(result.groups.container).toHaveLength(1)
  })

  it('knows nothing without a summary', () => {
    const result = classifyProtection({ summary: null, discovered: DISCOVERED, available: ALL_AVAILABLE })
    expect(result.known).toBe(false)
    expect(result.counts).toMatchObject({ total: 5, protected: 0, unprotected: 0 })
    expect(result.items.every((it) => it.state === 'unknown')).toBe(true)
  })
})

describe('protectedPercent', () => {
  it('rounds the protected share', () => {
    expect(protectedPercent({ total: 3, protected: 2 })).toBe(67)
  })

  it('is 0 with no items', () => {
    expect(protectedPercent({ total: 0, protected: 0 })).toBe(0)
  })
})

describe('classifyProtection with flash tracking off', () => {
  it('does not count a saved Flash Drive job as a folder', () => {
    const summary = { protected_keys: ['folder:Flash Drive', 'folder:media'], pending_keys: [] }
    const result = classifyProtection({
      summary,
      discovered: { folders: [{ name: 'Flash Drive', settings: { preset: 'flash' } }] },
      available: { folders: true },
      enabled: { flash: false, folders: true },
    })
    expect(result.items.map((it) => it.name)).toEqual(['media'])
  })
})

describe('classifyProtection with ignored items (#834)', () => {
  it('classifies ignored non-job items as ignored and excludes them from total and unprotected', () => {
    const summary = {
      protected_keys: ['container:plex'],
      out_of_date_keys: [],
      pending_keys: [],
      ignored_keys: ['container:gluetun', 'vm:scratch'],
    }
    const result = classifyProtection({
      summary,
      discovered: {
        containers: [{ name: 'plex' }, { name: 'gluetun' }],
        vms: [{ name: 'scratch' }],
      },
      available: { containers: true, vms: true },
    })
    expect(result.counts).toEqual({
      total: 1,
      protected: 1,
      outOfDate: 0,
      pending: 0,
      unprotected: 0,
      ignored: 2,
    })
    expect(protectedPercent(result.counts)).toBe(100)
    expect(result.ignored.map((it) => it.key)).toEqual(['container:gluetun', 'vm:scratch'])
    expect(result.groups.container.map((it) => it.name)).toEqual(['plex'])
    expect(result.groups.vm).toEqual([])
    expect(result.items.find((it) => it.key === 'container:gluetun')?.state).toBe('ignored')
  })

  it('lets active protection states win over ignored if both coexist', () => {
    const summary = {
      protected_keys: ['container:plex', 'container:grafana'],
      out_of_date_keys: ['container:grafana'],
      pending_keys: ['vm:win11'],
      ignored_keys: ['container:plex', 'container:grafana', 'vm:win11'],
    }
    expect(protectionState('container:plex', summary)).toBe('protected')
    expect(protectionState('container:grafana', summary)).toBe('out_of_date')
    expect(protectionState('vm:win11', summary)).toBe('pending')

    const result = classifyProtection({
      summary,
      discovered: {
        containers: [{ name: 'plex' }, { name: 'grafana' }],
        vms: [{ name: 'win11' }],
      },
      available: { containers: true, vms: true },
    })
    expect(result.counts).toEqual({
      total: 3,
      protected: 1,
      outOfDate: 1,
      pending: 1,
      unprotected: 0,
      ignored: 0,
    })
    expect(result.ignored).toEqual([])
  })

  it('keeps protectedPercent at 0 when all discovered workloads are ignored', () => {
    const summary = {
      protected_keys: [],
      out_of_date_keys: [],
      pending_keys: [],
      ignored_keys: ['container:gluetun', 'container:sabnzbd'],
    }
    const result = classifyProtection({
      summary,
      discovered: { containers: [{ name: 'gluetun' }, { name: 'sabnzbd' }] },
      available: { containers: true },
    })
    expect(result.counts).toEqual({
      total: 0,
      protected: 0,
      outOfDate: 0,
      pending: 0,
      unprotected: 0,
      ignored: 2,
    })
    expect(protectedPercent(result.counts)).toBe(0)
    expect(result.ignored).toHaveLength(2)
  })

  it('accepts an explicit ignoredKeys override parameter', () => {
    const summary = { protected_keys: [], pending_keys: [] }
    const result = classifyProtection({
      summary,
      discovered: { containers: [{ name: 'gluetun' }] },
      available: { containers: true },
      ignoredKeys: ['container:gluetun'],
    })
    expect(result.counts.ignored).toBe(1)
    expect(result.counts.total).toBe(0)
  })
})

describe('splitIgnoredItems (#929)', () => {
  const discovered = { containers: [{ name: 'plex' }, { name: 'gluetun' }], vms: [{ name: 'win11' }] }

  it('splits Ignored Items into present on this server and not found', () => {
    const result = splitIgnoredItems(['container:gluetun', 'container:old-app', 'vm:win11', 'vm:scratch'], {
      discovered,
      available: { containers: true, vms: true },
    })
    expect(result).toEqual({
      present: ['container:gluetun', 'vm:win11'],
      notFound: ['container:old-app', 'vm:scratch'],
      unchecked: [],
    })
  })

  it('never calls an item not found when its discovery failed', () => {
    const result = splitIgnoredItems(['container:old-app', 'vm:scratch'], {
      discovered,
      available: { containers: false, vms: true },
    })
    expect(result).toEqual({ present: [], notFound: ['vm:scratch'], unchecked: ['container:old-app'] })
  })

  it('leaves a type whose tracking is off unchecked, as the protection counts do', () => {
    const result = splitIgnoredItems(['container:old-app', 'vm:scratch'], {
      discovered,
      available: { containers: true, vms: true },
      enabled: { containers: false },
    })
    expect(result).toEqual({ present: [], notFound: ['vm:scratch'], unchecked: ['container:old-app'] })
  })

  it('leaves item types without discovery unchecked and tolerates missing input', () => {
    expect(splitIgnoredItems(['folder:/mnt/user/x', 'nocolon'], { available: { folders: true } })).toEqual({
      present: [],
      notFound: [],
      unchecked: ['folder:/mnt/user/x', 'nocolon'],
    })
    expect(splitIgnoredItems(undefined)).toEqual({ present: [], notFound: [], unchecked: [] })
  })

  it('matches names exactly, including names with colons', () => {
    const result = splitIgnoredItems(['container:a:b', 'container:Plex'], {
      discovered: { containers: [{ name: 'a:b' }, { name: 'plex' }] },
      available: { containers: true },
    })
    expect(result.present).toEqual(['container:a:b'])
    expect(result.notFound).toEqual(['container:Plex'])
  })
})

describe('classifyProtection ignoredNotFound (#929)', () => {
  const summary = {
    protected_keys: ['container:plex'],
    pending_keys: [],
    out_of_date_keys: [],
    ignored_keys: ['container:gluetun', 'container:removed'],
  }
  const discovered = { containers: [{ name: 'plex' }, { name: 'gluetun' }], vms: [], folders: [] }

  it('counts only discovered Ignored Items and lists the rest as not found', () => {
    const result = classifyProtection({ summary, discovered, available: ALL_AVAILABLE })
    expect(result.counts.ignored).toBe(1)
    expect(result.ignoredNotFound).toEqual(['container:removed'])
  })

  it('lists none as not found while discovery is unavailable or the type is not tracked', () => {
    expect(classifyProtection({ summary, discovered, available: { containers: false } }).ignoredNotFound).toEqual([])
    expect(classifyProtection({ summary, discovered, available: ALL_AVAILABLE, enabled: { containers: false } }).ignoredNotFound).toEqual([])
    expect(classifyProtection({ summary: null, discovered, available: ALL_AVAILABLE }).ignoredNotFound).toEqual([])
  })

  it('still lists an ignored key that only a job knows about as not found', () => {
    const result = classifyProtection({
      summary: { ...summary, protected_keys: ['container:plex', 'container:removed'] },
      discovered,
      available: ALL_AVAILABLE,
    })
    expect(result.ignoredNotFound).toEqual(['container:removed'])
  })
})

describe('Ignored Item count wording (#929)', () => {
  it.each([
    [0, 0, ''],
    [2, 0, '2 ignored'],
    [1, 1, '1 ignored on this server · 1 more not found'],
    [0, 2, '2 ignored, not found on this server'],
    [1200, 3, '1,200 ignored on this server · 3 more not found'],
  ])('%i present and %i not found reads "%s"', (present, notFound, label) => {
    expect(ignoredCountLabel(present, notFound)).toBe(label)
  })

  it.each([
    [0, ''],
    [1, '1 more Ignored Item is not found on this server.'],
    [2, '2 more Ignored Items are not found on this server.'],
  ])('names %i not found', (notFound, note) => {
    expect(ignoredNotFoundNote(notFound)).toBe(note)
  })
})
