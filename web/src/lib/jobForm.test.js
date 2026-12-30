import { describe, it, expect } from 'vitest'
import { MAX_STOP_TIMEOUT_SECONDS, numberErrors, classifyJobDestinations, configuredSections, sectionSummaries, readFormMode, writeFormMode, nameFieldError, editLinkFor, parseEditLink, restorePointsLinkFor, parseRestorePointsLink, retentionLimit, retentionSummary } from './jobForm.js'

const defaults = {
  retention_count: 5, retention_days: 30, keep_latest: 0, keep_daily: 0, keep_weekly: 0, keep_monthly: 0, keep_yearly: 0,
  verify_schedule: '', full_backup_schedule: '', pre_script: '', post_script: '', notify_on: 'failure', verify_backup: true,
  retry_max_override: '', retry_delays_override: '', anomaly_sensitivity: '', max_parallel_uploads: 3,
  adaptive_enabled: false, auto_include_containers: false, items: [],
}

describe('configuredSections', () => {
  it('marks nothing for a default job', () => {
    expect(Object.values(configuredSections(defaults)).some(Boolean)).toBe(false)
  })

  it('marks each section that differs from its default', () => {
    const got = configuredSections({
      ...defaults,
      retention_days: 14, keep_weekly: 4, verify_schedule: '0 4 * * 0', drill_schedule: '0 5 * * 0', full_backup_schedule: '0 4 1 * *',
      post_script: '/boot/x.sh', notify_on: 'always', verify_backup: false, retry_max_override: '2',
      anomaly_sensitivity: 'strict', max_parallel_uploads: 1, adaptive_enabled: true,
      auto_include_containers: true, vm_shutdown_failure_policy: 'abort',
      items: [
        { item_type: 'vm', settings: '{"restore_verify_mode":"tcp"}' },
        { item_type: 'container', settings: { excluded_mounts: ['/data'] } },
        { item_type: 'folder', settings: '{"exclude_paths":["*.log"]}' },
      ],
    })
    expect(Object.entries(got).filter(([, v]) => !v)).toEqual([])
  })

  it('marks container and folder settings configured for a SQLite Online Backup override (#791)', () => {
    expect(configuredSections({ ...defaults, items: [{ item_type: 'container', settings: '{"sqlite_online_backup":false}' }] }).containers).toBe(true)
    expect(configuredSections({ ...defaults, items: [{ item_type: 'folder', settings: { sqlite_online_backup: true } }] }).folders).toBe(true)
    expect(configuredSections({ ...defaults, items: [{ item_type: 'folder', settings: {} }] }).folders).toBe(false)
  })

  it('marks scheduled Restore Drills configured only when a drill schedule is set (#795)', () => {
    expect(configuredSections({ ...defaults, drill_schedule: '' }).drillSchedule).toBe(false)
    expect(configuredSections({ ...defaults, drill_schedule: '  ' }).drillSchedule).toBe(false)
    expect(configuredSections({ ...defaults, drill_schedule: '0 5 * * 0' }).drillSchedule).toBe(true)
  })

  it('marks notifications when the job picks its own channels (#783)', () => {
    expect(configuredSections({ ...defaults, notification_channel_ids: [] }).notifications).toBe(false)
    expect(configuredSections({ ...defaults, notification_channel_ids: [3] }).notifications).toBe(true)
  })

  it('marks container settings configured for a per-container stop override (#798)', () => {
    expect(configuredSections({ ...defaults, items: [{ item_type: 'container', settings: '{"no_stop":true}' }] }).containers).toBe(true)
    expect(configuredSections({ ...defaults, items: [{ item_type: 'container', settings: { stop_timeout_seconds: 90 } }] }).containers).toBe(true)
  })

  it('marks cold VM shutdown configured when it differs from 300 s and force (#836)', () => {
    expect(configuredSections({ ...defaults }).vmShutdown).toBe(false)
    expect(configuredSections({ ...defaults, vm_shutdown_timeout_seconds: 300, vm_shutdown_failure_policy: 'force' }).vmShutdown).toBe(false)
    expect(configuredSections({ ...defaults, vm_shutdown_timeout_seconds: 600 }).vmShutdown).toBe(true)
    expect(configuredSections({ ...defaults, vm_shutdown_failure_policy: 'abort' }).vmShutdown).toBe(true)
  })

  it('tolerates malformed item settings', () => {
    const got = configuredSections({ ...defaults, items: [{ item_type: 'container', settings: '{bad' }, { item_type: 'vm' }] })
    expect(got.containers).toBe(false)
    expect(got.vmVerify).toBe(false)
  })
})

describe('sectionSummaries (#886)', () => {
  it('summarises every section of a default job', () => {
    expect(sectionSummaries(defaults)).toEqual({
      retention: 'Last 5 · 30 days',
      ltr: 'Off',
      verifySchedule: 'Off',
      drillSchedule: 'Manual only',
      fullSchedule: 'Off',
      scripts: 'None',
      notifications: 'Failures only',
      verification: 'On',
      retry: 'Global default',
      anomaly: 'Global default',
      concurrency: '3 at once',
      adaptive: 'Off',
      autoInclude: 'Off',
      vmShutdown: '300 s · force off',
      vmVerify: 'Running state',
      containers: 'Defaults',
      folders: 'Defaults',
    })
  })

  // Jobs.svelte saves the form as-is: an emptied Keep Last or Keep For goes to
  // the daemon as 0, which the runner reads as "no limit"
  // (internal/retention), and both at 0 skip retention entirely.
  it.each([
    ['an emptied Keep Last', { retention_count: null }, 'No count limit · 30 days'],
    ['a Keep Last of 0', { retention_count: 0 }, 'No count limit · 30 days'],
    ['an emptied Keep For', { retention_days: null }, 'Last 5 · No age limit'],
    ['both emptied', { retention_count: null, retention_days: undefined }, 'Keeps every backup'],
  ])('says what saving %s keeps', (_name, change, want) => {
    expect(sectionSummaries({ ...defaults, ...change }).retention).toBe(want)
  })

  it('summarises the values a job overrides', () => {
    const got = sectionSummaries({
      ...defaults,
      retention_count: 7, retention_days: 14, keep_latest: 3, keep_weekly: 4, keep_yearly: 1,
      verify_schedule: '0 4 * * 0', verify_mode: 'deep', drill_schedule: '0 5 * * 0', full_backup_schedule: '0 4 1 * *',
      pre_script: '/boot/pre.sh', post_script: '/boot/post.sh', notify_on: 'always', notification_channel_ids: [1, 2],
      verify_backup: false, retry_max_override: '1', retry_delays_override: '[30,120]', anomaly_sensitivity: 'strict',
      max_parallel_uploads: 8, adaptive_enabled: true, auto_include_containers: true,
      vm_shutdown_timeout_seconds: 600, vm_shutdown_failure_policy: 'abort',
      items: [
        { item_type: 'vm', settings: '{"restore_verify_mode":"tcp"}' },
        { item_type: 'vm', settings: '{}' },
        { item_type: 'container', settings: { excluded_mounts: ['/data'] } },
        { item_type: 'container', settings: { no_stop: true } },
        { item_type: 'container', settings: {} },
        { item_type: 'folder', settings: '{"exclude_paths":["*.log"]}' },
      ],
    })
    expect(got).toMatchObject({
      retention: 'Replaced by LTR',
      ltr: '3 latest · 4 weekly · 1 yearly',
      verifySchedule: 'On · Deep',
      drillSchedule: 'Weekly',
      fullSchedule: 'On',
      scripts: 'Pre + post',
      notifications: 'All backups · 2 channels',
      verification: 'Off',
      retry: '1 retry · custom delays',
      anomaly: 'Strict',
      concurrency: '8 at once',
      adaptive: 'On',
      autoInclude: 'On',
      vmShutdown: '600 s · abort',
      vmVerify: '1 custom check',
      containers: '2 customised',
      folders: '1 customised',
    })
  })

  it('counts every container and Flash Drive override as customised (Greptile on #903)', () => {
    const job = (type, settings) => sectionSummaries({ ...defaults, items: [{ item_type: type, item_name: 'x', settings: JSON.stringify(settings) }] })
    expect(job('container', { auto_update: 'on' }).containers).toBe('1 customised')
    expect(job('container', { auto_update: 'off' }).containers).toBe('1 customised')
    expect(job('container', { skip_backup: true }).containers).toBe('1 customised')
    expect(job('container', { snapshot_resume: 'off' }).containers).toBe('1 customised')
    expect(job('container', { auto_update: null, snapshot_resume: null, skip_backup: false }).containers).toBe('Defaults')
    expect(job('folder', { preset: 'flash', flash_scope: 'config' }).folders).toBe('1 customised')
    expect(job('folder', { preset: 'flash', include_logs: true }).folders).toBe('1 customised')
    expect(job('folder', { preset: 'flash', flash_scope: 'full', include_logs: false }).folders).toBe('Defaults')
  })

  it('names one script, one channel, a custom drill schedule and a quick check', () => {
    const got = sectionSummaries({
      ...defaults, post_script: '/boot/post.sh', notify_on: 'never', notification_channel_ids: [4],
      drill_schedule: '0 2 * * 1', verify_schedule: '0 4 * * *', retry_max_override: '0',
    })
    expect(got.scripts).toBe('Post-backup')
    expect(got.notifications).toBe('Never · 1 channel')
    expect(got.drillSchedule).toBe('Custom schedule')
    expect(got.verifySchedule).toBe('On · Quick')
    expect(got.retry).toBe('0 retries')
    expect(sectionSummaries({ ...defaults, pre_script: '/x.sh' }).scripts).toBe('Pre-backup')
  })
})

describe('form mode preference', () => {
  it('round-trips through storage and ignores junk', () => {
    const data = {}
    const store = { getItem: (k) => data[k] ?? null, setItem: (k, v) => { data[k] = v } }
    expect(readFormMode(store)).toBe('')
    writeFormMode('full', store)
    expect(readFormMode(store)).toBe('full')
    data['vault.jobForm'] = 'weird'
    expect(readFormMode(store)).toBe('')
  })

  it('survives storage that throws', () => {
    const store = { getItem: () => { throw new Error('blocked') }, setItem: () => { throw new Error('blocked') } }
    expect(readFormMode(store)).toBe('')
    expect(() => writeFormMode('steps', store)).not.toThrow()
  })
})

describe('nameFieldError', () => {
  it('maps name errors to the field', () => {
    expect(nameFieldError('a job with this name already exists')).toMatch(/already exists/)
    expect(nameFieldError('name is required')).toBe('Enter a job name.')
    expect(nameFieldError('a storage destination with this name already exists', 'destination')).toMatch(/A destination/)
  })

  it('leaves other errors alone', () => {
    expect(nameFieldError('storage destination not found')).toBeNull()
    expect(nameFieldError('name must not contain slashes')).toBeNull()
    expect(nameFieldError('')).toBeNull()
    expect(nameFieldError(undefined)).toBeNull()
  })
})

describe('edit links to a job item (#711)', () => {
  it('round-trips a job and item through the hash', () => {
    const link = editLinkFor(12, 'plex media')
    expect(link).toBe('/jobs?edit=12&item=plex+media')
    expect(parseEditLink(link)).toEqual({ jobId: 12, item: 'plex media' })
  })

  it('works without an item', () => {
    expect(editLinkFor(3)).toBe('/jobs?edit=3')
    expect(parseEditLink('/jobs?edit=3')).toEqual({ jobId: 3, item: '' })
  })

  it('ignores links that are not a valid job edit', () => {
    for (const raw of ['/jobs', '/jobs?edit=', '/jobs?edit=abc', '/jobs?edit=-4', '/jobs?edit=1.5', '/history?edit=3', '', undefined]) {
      expect(parseEditLink(raw)).toBeNull()
    }
  })
})

describe("links to a Job's Restore Points (#936)", () => {
  it('round-trips a job through the hash', () => {
    expect(restorePointsLinkFor(7)).toBe('/jobs?restore-points=7')
    expect(parseRestorePointsLink('/jobs?restore-points=7')).toEqual({ jobId: 7 })
  })

  it('ignores links that are not a valid Restore Points link', () => {
    for (const raw of ['/jobs', '/jobs?restore-points=', '/jobs?restore-points=0', '/jobs?restore-points=x', '/jobs?edit=3', '/restore?restore-points=3', '', undefined]) {
      expect(parseRestorePointsLink(raw)).toBeNull()
    }
  })
})

describe('form mode with blocked storage', () => {
  it('reads and writes nothing, without throwing, when localStorage itself throws', () => {
    const desc = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
    Object.defineProperty(globalThis, 'localStorage', { configurable: true, get() { throw new DOMException('blocked', 'SecurityError') } })
    try {
      expect(readFormMode()).toBe('')
      expect(() => writeFormMode('full')).not.toThrow()
    } finally {
      if (desc) Object.defineProperty(globalThis, 'localStorage', desc)
      else delete globalThis.localStorage
    }
  })
})

describe('MAX_STOP_TIMEOUT_SECONDS', () => {
  // internal/engine.MaxStopTimeoutSeconds; a Go test keeps the two equal.
  it('matches the engine stop timeout cap', () => {
    expect(MAX_STOP_TIMEOUT_SECONDS).toBe(600)
  })
})

describe('classifyJobDestinations (#878)', () => {
  const storage = [
    { id: 1, name: 'Classic Local', dedup_enabled: false },
    { id: 2, name: 'Dedup S3', dedup_enabled: true },
    { id: 3, name: 'Classic WebDAV', dedup_enabled: false },
    { id: 4, name: 'Dedup NAS', dedup_enabled: true },
  ]

  it('reports none selected when primary is unset and secondaries are empty', () => {
    expect(classifyJobDestinations(0, [], storage)).toEqual({ hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false })
    expect(classifyJobDestinations(null, null, storage)).toEqual({ hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false })
    expect(classifyJobDestinations(999, [], storage)).toEqual({ hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false })
  })

  it('identifies classic-only destinations', () => {
    expect(classifyJobDestinations(1, [], storage)).toEqual({ hasSelected: true, hasClassic: true, allDedup: false, hasPBS: false })
    expect(classifyJobDestinations(1, [{ storage_dest_id: 3 }], storage)).toEqual({ hasSelected: true, hasClassic: true, allDedup: false, hasPBS: false })
  })

  it('identifies deduplicated-only destinations', () => {
    expect(classifyJobDestinations(2, [], storage)).toEqual({ hasSelected: true, hasClassic: false, allDedup: true, hasPBS: false })
    expect(classifyJobDestinations(2, [{ storage_dest_id: 4 }], storage)).toEqual({ hasSelected: true, hasClassic: false, allDedup: true, hasPBS: false })
  })

  it('keeps PBS apart from Classic Destinations (#1124)', () => {
    const withPBS = [...storage, { id: 5, name: 'Backup Server', type: 'pbs', dedup_enabled: false }]
    expect(classifyJobDestinations(5, [], withPBS)).toEqual({ hasSelected: true, hasClassic: false, allDedup: false, hasPBS: true })
    expect(classifyJobDestinations(5, [{ storage_dest_id: 1 }], withPBS)).toEqual({ hasSelected: true, hasClassic: true, allDedup: false, hasPBS: true })
  })

  it('identifies mixed classic and deduplicated destinations regardless of primary role', () => {
    expect(classifyJobDestinations(1, [{ storage_dest_id: 2 }], storage)).toEqual({ hasSelected: true, hasClassic: true, allDedup: false, hasPBS: false })
    expect(classifyJobDestinations(2, [{ storage_dest_id: 3 }], storage)).toEqual({ hasSelected: true, hasClassic: true, allDedup: false, hasPBS: false })
  })

  it('tolerates string IDs, duplicate entries, and missing storage lists', () => {
    expect(classifyJobDestinations('2', [{ storage_dest_id: '2' }, { storage_dest_id: 0 }], storage)).toEqual({
      hasSelected: true,
      hasClassic: false,
      allDedup: true,
      hasPBS: false,
    })
    expect(classifyJobDestinations(1, [], null)).toEqual({ hasSelected: false, hasClassic: false, allDedup: false, hasPBS: false })
  })
})

describe('retentionLimit (#899)', () => {
  it.each([
    [0, 0], [null, 0], [undefined, 0], ['', 0], ['abc', 0], [-3, 0], [7, 7], ['14', 14], [2.9, 2],
  ])('reads %j as %j', (value, want) => {
    expect(retentionLimit(value)).toBe(want)
  })

  it('backs the review line wording', () => {
    expect(retentionSummary({ retention_count: 0, retention_days: 0 })).toBe('Keeps every backup')
    expect(retentionSummary({ retention_count: 3, retention_days: null })).toBe('Last 3 · No age limit')
  })
})

describe('numberErrors (#1048)', () => {
  it('accepts the defaults and emptied limits', () => {
    expect(numberErrors(defaults)).toEqual({})
    expect(numberErrors({ ...defaults, retention_count: null, keep_daily: '' })).toEqual({})
  })

  it('names each number that cannot be saved as typed', () => {
    const errors = numberErrors({
      ...defaults,
      retention_count: -1,
      retention_days: 1.5,
      keep_latest: 99999999999,
      max_parallel_uploads: 17,
      retry_max_override: '11',
      secondary_destinations: [
        { storage_dest_id: 4, storage_dest_name: 'NAS', inherit_retention: false, keep_daily: -3 },
        { storage_dest_id: 5, inherit_retention: true, keep_daily: -3 },
      ],
    })
    expect(Object.keys(errors).sort()).toEqual(['keep_latest', 'max_parallel_uploads', 'retention_count', 'retention_days', 'retry_max_override', 'secondary-4-keep_daily'])
    expect(errors.max_parallel_uploads).toBe('Max parallel uploads must be a whole number from 1 to 16')
    expect(errors['secondary-4-keep_daily']).toContain('Daily for NAS')
  })
})
