import { describe, expect, it, vi } from 'vitest'
import { PURGE_HISTORY_SUMMARY, purgeLogsSummary, countActivityEntries, replaceDatabaseSummary, restoreAnywaySummary, recoverReplaceSummary, recoverReplacesExisting } from './risky-actions.js'

const fail = { ok: false, checks: [{ label: 'Storage reachable', status: 'ok' }, { label: 'Space', status: 'fail', detail: 'disk full' }, { label: 'Archive', status: 'fail' }] }
const pass = { ok: true, checks: [{ label: 'Storage reachable', status: 'ok' }] }
const unit = (over) => ({ jobName: 'Docker', pointDate: 'Oct 1', destination: 'Original location', cleanDestination: false, preflight: fail, ...over })

describe('recoverReplaceSummary', () => {
  const BACKUP = { storageName: 'NAS', path: '_vault/vault.db.gz', modified: 'Oct 1' }

  it('names what is replaced', () => {
    const { source, consequences } = recoverReplaceSummary(BACKUP, { jobs: 3, storage: 1 })
    expect(source.map((s) => s.value)).toEqual(['NAS', '_vault/vault.db.gz', 'Oct 1'])
    expect(consequences[0]).toBe('This Vault currently has 3 jobs and 1 storage destination, and they are replaced.')
    expect(consequences).toContain('Your backed-up files on storage are not touched.')
  })

  it('says so when it could not check', () => {
    expect(recoverReplaceSummary(BACKUP, null).consequences[0]).toMatch(/couldn't check/)
  })
})

describe('recoverReplacesExisting', () => {
  it.each([
    [{ jobs: 0, storage: 0 }, false],
    [{ jobs: 1, storage: 0 }, true],
    [{ jobs: 0, storage: 1 }, true],
    [null, true],
  ])('%j is %s', (current, expected) => {
    expect(recoverReplacesExisting(current)).toBe(expected)
  })
})

describe('replaceDatabaseSummary', () => {
  it('names the storage, the file and the date', () => {
    const { source } = replaceDatabaseSummary({ storageName: 'Array', path: '_vault/vault.db', modified: 'Oct 1' })
    expect(source.map((s) => s.value)).toEqual(['Array', '_vault/vault.db', 'Oct 1'])
  })

  it('omits an unknown date', () => {
    const { source } = replaceDatabaseSummary({ storageName: 'Array', path: '_vault/vault.db' })
    expect(source.map((s) => s.label)).toEqual(['Storage', 'Backup file'])
  })

  it('states the loss without claiming a restart is always needed', () => {
    const text = replaceDatabaseSummary({ storageName: 'A', path: 'p' }).consequences.join(' ')
    expect(text).toContain('Changes made after this backup was taken are lost')
    expect(text).toContain('If reopening fails, restart Vault')
    expect(text).not.toMatch(/will need to be restarted/)
  })
})

describe('restoreAnywaySummary', () => {
  it('lists every failing check with its detail, and only the failing ones', () => {
    const { source } = restoreAnywaySummary([unit()])
    expect(source[0]).toEqual({ label: 'Failed checks: Docker', value: 'Space: disk full; Archive' })
  })

  it('has a fallback when a failed result names no failing check', () => {
    expect(restoreAnywaySummary([unit({ preflight: { ok: false, checks: [] } })]).source[0].value).toBe('Pre-flight did not pass')
    expect(restoreAnywaySummary([unit({ preflight: null })]).source[0].value).toBe('Pre-flight did not pass')
  })

  it('names the restore point and destination of every unit, but only failed jobs as failed', () => {
    const { source } = restoreAnywaySummary([unit(), unit({ jobName: 'VMs', preflight: pass, pointDate: 'Oct 2', destination: '/mnt/x' })])
    expect(source.map((s) => s.label)).toEqual(['Failed checks: Docker', 'Restoring: Docker', 'Restoring: VMs'])
    expect(source[2].value).toBe('Oct 2 to /mnt/x')
  })

  it('counts jobs in the consequence', () => {
    expect(restoreAnywaySummary([unit()]).consequences[0]).toMatch(/^The selected job/)
    expect(restoreAnywaySummary([unit(), unit({ jobName: 'VMs', preflight: pass })]).consequences[0]).toBe('All 2 selected jobs are submitted, including 1 that failed pre-flight checks.')
  })

  it('warns about clearing only when a unit clears its destination', () => {
    expect(restoreAnywaySummary([unit()]).consequences.join(' ')).not.toMatch(/removed/)
    expect(restoreAnywaySummary([unit({ cleanDestination: true }), unit({ jobName: 'VMs' })]).consequences.join(' ')).toContain('not in the backup are removed for: Docker.')
  })
})

describe('PURGE_HISTORY_SUMMARY', () => {
  it('states that the scope is everything and that restore points go too', () => {
    expect(PURGE_HISTORY_SUMMARY.source[0].value).toContain('not only the filtered rows')
    expect(PURGE_HISTORY_SUMMARY.consequences.join(' ')).toContain('All restore points are deleted')
  })
})

describe('purgeLogsSummary', () => {
  it('states how many entries are deleted, across every category', () => {
    const { source, consequences } = purgeLogsSummary({ count: 1234 })
    expect(source).toEqual([
      { label: 'Scope', value: 'All categories: the entire activity log, not only the filtered rows' },
      { label: 'Log entries', value: '1,234' },
    ])
    expect(consequences[0]).toBe('All 1,234 activity log entries are permanently deleted.')
    expect(consequences).toContain('This cannot be undone.')
  })

  it('uses the singular for one entry', () => {
    expect(purgeLogsSummary({ count: 1 }).consequences[0]).toBe('The 1 activity log entry is permanently deleted.')
  })

  it('says it is counting while the count is pending', () => {
    const { source, consequences } = purgeLogsSummary({ count: null })
    expect(source[1]).toEqual({ label: 'Log entries', value: 'Counting…' })
    expect(consequences[0]).toBe('Every activity log entry is permanently deleted.')
  })

  it('says so when the count failed', () => {
    expect(purgeLogsSummary({ count: null, failed: true }).source[1].value).toBe("Couldn't count them")
  })
})

describe('countActivityEntries', () => {
  const pages = (sizes) => {
    let id = sizes.reduce((a, b) => a + b, 0)
    return sizes.map((n) => Array.from({ length: n }, () => ({ id: id-- })))
  }

  it('pages backwards through every category until a short page', async () => {
    const [first, second] = pages([1000, 234])
    const getActivity = vi.fn(async (_limit, _category, beforeId) => (beforeId ? second : first))
    expect(await countActivityEntries(getActivity)).toBe(1234)
    expect(getActivity.mock.calls).toEqual([[1000, '', 0], [1000, '', first[999].id]])
  })

  it('counts an empty log as zero', async () => {
    expect(await countActivityEntries(async () => [])).toBe(0)
  })

  it('stops after a bounded number of pages', async () => {
    const getActivity = vi.fn(async () => Array.from({ length: 1000 }, (_, i) => ({ id: 5000 - i })))
    expect(await countActivityEntries(getActivity)).toBe(20000)
    expect(getActivity).toHaveBeenCalledTimes(20)
  })
})
