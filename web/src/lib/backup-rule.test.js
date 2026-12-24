import { describe, expect, it } from 'vitest'
import { backupRuleProgress } from './backup-rule.js'

// 3-2-1 Backup Rule progress (#885). Without a chosen goal the card measures the
// full rule, and it never reads "Met" while protection is unknown, zero, failing
// or on unhealthy storage.
const LOCAL = { id: 1, type: 'local', offsite: false }
const LOCAL2 = { id: 2, type: 'local', offsite: false }
const LOCAL3 = { id: 3, type: 'local', offsite: false }
const LOCAL4 = { id: 4, type: 'local', offsite: false }
const S3 = { id: 5, type: 's3', offsite: true }
const SFTP = { id: 6, type: 'sftp', offsite: true }
const jobsFor = (...dests) => dests.map((d, i) => ({ id: i + 1, enabled: true, storage_dest_id: d.id }))
const FULL = { storage: [LOCAL, S3, SFTP], jobs: jobsFor(LOCAL, S3, SFTP) }

describe('backupRuleProgress', () => {
  it('measures the full rule when no goal is chosen, not the highest goal already met', () => {
    // The live case: four local destinations on one array.
    const dests = [LOCAL, LOCAL2, LOCAL3, LOCAL4]
    const rule = backupRuleProgress({ storage: dests, jobs: jobsFor(...dests), protectedCount: 7 })
    expect(rule.goal).toBe('full')
    expect(rule.isExplicit).toBe(false)
    expect(rule.state).toBe('progress')
    expect(rule.label).toBe('1/3 · no offsite copy')
  })

  it('names the shortfall that matters most first', () => {
    expect(backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), protectedCount: 1 }).label).toBe('0/3 · no offsite copy')
    expect(backupRuleProgress({ storage: [LOCAL, S3], jobs: jobsFor(LOCAL, S3), protectedCount: 1 }).label).toBe('2/3 · only 2 copies')
    expect(backupRuleProgress({ storage: [], jobs: [], protectedCount: 0 }).label).toBe('0/3 · no offsite copy')
  })

  it('counts only destinations an enabled job writes to', () => {
    const jobs = [...jobsFor(LOCAL), { id: 9, enabled: false, storage_dest_id: S3.id }]
    expect(backupRuleProgress({ storage: [LOCAL, S3], jobs, protectedCount: 1 }).label).toBe('0/3 · no offsite copy')
  })

  it('counts the Secondary Destinations of an enabled job (#1019)', () => {
    const job = { id: 1, enabled: true, storage_dest_id: LOCAL.id, secondary_destinations: [{ storage_dest_id: S3.id }] }
    const input = { storage: [LOCAL, S3], goalSetting: 'offsite', protectedCount: 1 }
    expect(backupRuleProgress({ ...input, jobs: [job] }).state).toBe('met')
    expect(backupRuleProgress({ ...input, goalSetting: '', jobs: [job] }).label).toBe('2/3 · only 2 copies')
    expect(backupRuleProgress({ ...input, jobs: [{ ...job, enabled: false }] }).metCount).toBe(0)
  })

  it('counts a Destination shared by several jobs once', () => {
    const jobs = [LOCAL, S3].map((d, i) => ({ id: i, enabled: true, storage_dest_id: d.id, secondary_destinations: [{ storage_dest_id: SFTP.id }] }))
    expect(backupRuleProgress({ storage: [LOCAL, S3, SFTP], jobs, protectedCount: 1 }).state).toBe('met')
    expect(backupRuleProgress({ storage: [LOCAL, SFTP], jobs, protectedCount: 1 }).label).toBe('2/3 · only 2 copies')
  })

  it('uses the effective offsite classification, not the Destination type (#1019)', () => {
    const nas = { id: 7, type: 'nfs', counts_as_offsite: false, offsite: false }
    const usb = { id: 8, type: 'local', counts_as_offsite: true, offsite: true }
    const progress = (...dests) => backupRuleProgress({ storage: dests, jobs: jobsFor(...dests), goalSetting: 'offsite', protectedCount: 1 })
    // A NAS set to not count as offsite is an on-site copy, on a second medium.
    expect(progress(LOCAL, nas).label).toBe('1/2 · no offsite copy')
    expect(backupRuleProgress({ storage: [LOCAL, nas], jobs: jobsFor(LOCAL, nas), protectedCount: 1 }).label).toBe('1/3 · no offsite copy')
    expect(progress(nas, S3).state).toBe('met')
    // A rotated drive that counts as offsite is not also the local copy.
    expect(progress(LOCAL, usb).state).toBe('met')
    expect(progress(usb).label).toBe('1/2 · no local copy')
  })

  it('counts replication sources as an offsite network copy', () => {
    const rule = backupRuleProgress({ storage: [LOCAL, LOCAL2], jobs: jobsFor(LOCAL, LOCAL2), replicationSources: [{ id: 1 }], protectedCount: 4 })
    expect(rule.state).toBe('met')
  })

  it('reads Met only with the full rule met, items protected and nothing failing', () => {
    const rule = backupRuleProgress({ ...FULL, protectedCount: 7, failingRuns: 0, unhealthyDestinations: 0 })
    expect(rule.state).toBe('met')
    expect(rule.label).toBe('Met')
    expect(rule.message).toBe('Your Full 3-2-1 goal is met.')
  })

  it.each([['null', null], ['undefined', undefined], ['NaN', Number.NaN]])('treats a %s protected count as unknown', (_name, protectedCount) => {
    const rule = backupRuleProgress({ ...FULL, protectedCount })
    expect(rule.state).toBe('unknown')
    expect(rule.label).toBe('Unknown')
    expect(rule.message).toMatch(/can't confirm this goal/)
  })

  it('reads "Configured — no backups yet" when nothing is protected', () => {
    const rule = backupRuleProgress({ ...FULL, protectedCount: 0 })
    expect(rule.state).toBe('no-backups')
    expect(rule.label).toBe('Configured — no backups yet')
    expect(rule.message).toBe('Configured, but no items are backed up yet. This goal is met once a backup completes.')
  })

  it('is not met while recent backup runs are failing', () => {
    const rule = backupRuleProgress({ ...FULL, protectedCount: 7, failingRuns: 2 })
    expect(rule.state).toBe('failing')
    expect(rule.label).toBe('Configured — backups failing')
    expect(rule.message).toMatch(/2 recent backup runs failed/)
  })

  it('is not met while a destination is unhealthy', () => {
    const one = backupRuleProgress({ ...FULL, protectedCount: 7, unhealthyDestinations: 1 })
    expect(one.state).toBe('unhealthy')
    expect(one.label).toBe('Configured — storage unhealthy')
    expect(one.message).toMatch(/1 storage destination is unhealthy/)
    expect(backupRuleProgress({ ...FULL, protectedCount: 7, unhealthyDestinations: 2 }).message).toMatch(/2 storage destinations are unhealthy/)
  })

  it('checks blockers in order: unknown, zero, failing, unhealthy', () => {
    expect(backupRuleProgress({ ...FULL, protectedCount: null, failingRuns: 1, unhealthyDestinations: 1 }).state).toBe('unknown')
    expect(backupRuleProgress({ ...FULL, protectedCount: 0, failingRuns: 1, unhealthyDestinations: 1 }).state).toBe('no-backups')
    expect(backupRuleProgress({ ...FULL, protectedCount: 3, failingRuns: 1, unhealthyDestinations: 1 }).state).toBe('failing')
  })

  it('keeps showing progress while the goal is unmet, whatever the blockers', () => {
    const rule = backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), protectedCount: null, failingRuns: 3 })
    expect(rule.state).toBe('progress')
    expect(rule.label).toBe('0/3 · no offsite copy')
    expect(rule.message).toBeNull()
    expect(rule.criteria.filter((c) => !c.met).map((c) => c.hint)).toHaveLength(3)
  })

  it('honours an explicitly chosen goal', () => {
    const local = backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), goalSetting: 'local', protectedCount: 2 })
    expect(local.goal).toBe('local')
    expect(local.isExplicit).toBe(true)
    expect(local.label).toBe('Met')
    expect(local.message).toBe('Your Local only goal is met.')

    const offsite = backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), goalSetting: 'offsite', protectedCount: 2 })
    expect(offsite.label).toBe('1/2 · no offsite copy')
    expect(backupRuleProgress({ storage: [S3], jobs: jobsFor(S3), goalSetting: 'offsite', protectedCount: 2 }).label).toBe('1/2 · no local copy')
    expect(backupRuleProgress({ storage: [], jobs: [], goalSetting: 'local', protectedCount: 0 }).label).toBe('0/1 · no backup copy')
  })

  it('still applies blockers to a chosen goal', () => {
    expect(backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), goalSetting: 'local', protectedCount: 0 }).state).toBe('no-backups')
    expect(backupRuleProgress({ storage: [LOCAL], jobs: jobsFor(LOCAL), goalSetting: 'local', protectedCount: 2, failingRuns: 1 }).state).toBe('failing')
  })

  it('ignores an unknown goal setting', () => {
    const rule = backupRuleProgress({ ...FULL, goalSetting: 'bogus', protectedCount: 1 })
    expect(rule.goal).toBe('full')
    expect(rule.isExplicit).toBe(false)
  })
})
