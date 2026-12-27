// 3-2-1 Backup Rule progress (#885). The rule reads configuration: a copy is a
// distinct destination an enabled job writes to, as its Primary or a Secondary,
// plus any replication source. A copy is offsite when the daemon classifies its
// destination so (`offsite`: the user's override, else the type's default).
// With no goal chosen it measures the full rule, never the highest goal the
// setup already meets, so a single-array setup can't read as done. "Met" also
// needs evidence: items protected, recent runs not failing, storage healthy.

import { plural } from './utils.js'

export const GOAL_ORDER = ['local', 'offsite', 'full']
export const GOAL_LABELS = { local: 'Local only', offsite: 'Local + offsite', full: 'Full 3-2-1' }

// The shortfall named in the label, most important first.
const GAP_PRIORITY = ['offsite', 'local', 'media', 'copies', 'any']

function inputs({ storage, jobs, replicationSources }) {
  const activeIds = new Set(jobs.filter((j) => j.enabled)
    .flatMap((j) => [j.storage_dest_id, ...(j.secondary_destinations || []).map((d) => d.storage_dest_id)]))
  const active = storage.filter((s) => activeIds.has(s.id))
  // Media follow the type: an on-site NAS is still a second medium.
  const hasRemote = active.some((s) => s.type !== 'local') || replicationSources.length > 0
  const media = (active.some((s) => s.type === 'local') ? 1 : 0) + (hasRemote ? 1 : 0)
  return {
    copies: Math.min(active.length + replicationSources.length, 3),
    hasLocal: active.some((s) => !s.offsite),
    hasOffsite: active.some((s) => s.offsite) || replicationSources.length > 0,
    media,
  }
}

function criteriaFor(goal, { copies, hasLocal, hasOffsite, media }) {
  const offsite = { key: 'offsite', met: hasOffsite, gap: 'no offsite copy' }
  switch (goal) {
    case 'local':
      return [{ key: 'any', label: 'At least one backup copy', met: copies >= 1, gap: 'no backup copy', hint: 'Create a backup job that writes to a storage destination.' }]
    case 'offsite':
      return [
        { key: 'local', label: 'A local copy', met: hasLocal, gap: 'no local copy', hint: 'Add a local storage destination and assign it to a job.' },
        { ...offsite, label: 'An offsite copy', hint: 'Add a remote destination (SFTP, SMB, NFS, WebDAV, S3, Google Drive) or set up replication.' },
      ]
    default:
      return [
        { key: 'copies', label: '3 copies', met: copies >= 3, gap: copies === 0 ? 'no backup copy' : `only ${plural(copies, 'copy', 'copies')}`, hint: 'Add more storage destinations to reach three copies.' },
        { key: 'media', label: '2 media types', met: media >= 2, gap: 'one media type', hint: 'Add a remote storage so backups span more than one medium.' },
        { ...offsite, label: '1 offsite', hint: 'Configure an offsite destination or set up replication.' },
      ]
  }
}

/**
 * Progress toward the chosen 3-2-1 goal, or the full rule when none is chosen.
 *
 * state: 'progress' (goal unmet), 'unknown' (protection unknown), 'no-backups'
 * (nothing protected yet), 'failing' (recent runs failed), 'unhealthy' (a
 * destination is unhealthy) or 'met'. Blockers only qualify a goal whose
 * criteria are all met; an unmet goal shows its progress.
 *
 * @param {{ storage?: any[], jobs?: any[], replicationSources?: any[], goalSetting?: string,
 *   protectedCount?: number | null, failingRuns?: number, unhealthyDestinations?: number }} input
 */
export function backupRuleProgress({
  storage = [], jobs = [], replicationSources = [], goalSetting = '',
  protectedCount = null, failingRuns = 0, unhealthyDestinations = 0,
} = {}) {
  const isExplicit = GOAL_ORDER.includes(goalSetting)
  const goal = isExplicit ? goalSetting : 'full'
  const criteria = criteriaFor(goal, inputs({ storage, jobs, replicationSources }))
  const metCount = criteria.filter((c) => c.met).length
  const total = criteria.length
  const base = { goal, isExplicit, criteria, metCount, total }

  if (metCount < total) {
    const gap = GAP_PRIORITY.map((key) => criteria.find((c) => c.key === key && !c.met)).find(Boolean)
    return { ...base, state: 'progress', label: `${metCount}/${total} · ${gap.gap}`, message: null }
  }
  if (typeof protectedCount !== 'number' || !Number.isFinite(protectedCount)) {
    return { ...base, state: 'unknown', label: 'Unknown', message: "Vault can't tell what is backed up right now, so it can't confirm this goal." }
  }
  if (protectedCount <= 0) {
    return { ...base, state: 'no-backups', label: 'Configured — no backups yet', message: 'Configured, but no items are backed up yet. This goal is met once a backup completes.' }
  }
  if (failingRuns > 0) {
    return {
      ...base, state: 'failing', label: 'Configured — backups failing',
      message: `Configured, but ${plural(failingRuns, 'recent backup run', 'recent backup runs')} failed. This goal is met again once backups succeed.`,
    }
  }
  if (unhealthyDestinations > 0) {
    return {
      ...base, state: 'unhealthy', label: 'Configured — storage unhealthy',
      message: `Configured, but ${plural(unhealthyDestinations, 'storage destination is', 'storage destinations are')} unhealthy. Check the Storage page.`,
    }
  }
  return { ...base, state: 'met', label: 'Met', message: `Your ${GOAL_LABELS[goal]} goal is met.` }
}
