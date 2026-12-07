<script>
  import { api } from '../lib/api.js'
  import { ICONS } from '../lib/icons.js'
  import { formatBytes, formatDate, relTime } from '../lib/utils.js'
  import {
    parseImportedRestorePoint,
    normalizeIntegrityStatus,
    canBrowseArtifact,
    canRestoreArtifactAlternate,
    canRestoreArtifactInPlace,
    isExportOnlyArtifact,
    formatArtifactType,
  } from '../lib/imported-history.js'
  import Spinner from './Spinner.svelte'
  import EmptyState from './EmptyState.svelte'
  import ConfirmDialog from './ConfirmDialog.svelte'
  import ArchiveBrowserModal from './migration/ArchiveBrowserModal.svelte'
  import LegacyRestoreModal from './migration/LegacyRestoreModal.svelte'
  import InPlaceReviewModal from './migration/InPlaceReviewModal.svelte'
  import ConvertToVaultJobModal from './migration/ConvertToVaultJobModal.svelte'

  let {
    jobs = [],
    initialJobId = null,
    onRestored = null,
    onRemoved = null,
    onConverted = null,
  } = $props()

  let selectedJobId = $state(null)
  let loadingPoints = $state(false)
  let loadError = $state('')
  let restorePoints = $state([])
  let liveSessions = $state({})
  let expandedPoints = $state({})
  let fetchSeq = 0

  let browsing = $state(null) // { sessionId, artifact }
  let restoring = $state(null) // { sessionId, artifact }
  let inPlace = $state(null) // { sessionId, artifact }
  let confirmRemoveOpen = $state(false)
  let removing = $state(false)
  let removeError = $state('')
  let convertModalOpen = $state(false)

  let selectedJob = $derived(jobs.find((j) => j.id === selectedJobId) || null)

  function overlayLiveSession(pt) {
    const liveSess = pt.sessionId > 0 ? liveSessions[pt.sessionId] : null
    if (!liveSess || !Array.isArray(liveSess.sets)) return pt

    const liveSet =
      pt.setId > 0
        ? liveSess.sets.find((s) => s.id === pt.setId)
        : pt.setName
          ? liveSess.sets.find(
              (s) =>
                s.set_name === pt.setName &&
                (!pt.scheduleKey || !s.schedule_key || s.schedule_key === pt.scheduleKey),
            )
          : null
    if (!liveSet) return pt

    const liveById = Object.create(null)
    const liveByName = Object.create(null)
    for (const a of liveSet.artifacts || []) {
      if (a.id > 0) liveById[a.id] = a
      if (a.artifact_name) liveByName[a.artifact_name] = a
    }

    const artifacts = pt.artifacts.map((art) => {
      const liveArt = art.id > 0 ? liveById[art.id] : art.artifact_name ? liveByName[art.artifact_name] : null
      if (!liveArt) return art
      return {
        ...art,
        integrity_status: liveArt.integrity_status || art.integrity_status,
        integrity_error: liveArt.integrity_error ?? '',
        available: liveArt.available !== undefined ? Boolean(liveArt.available) : art.available,
        supported: liveArt.supported !== undefined ? Boolean(liveArt.supported) : art.supported,
      }
    })

    return {
      ...pt,
      setState: liveSet.set_state || pt.setState,
      available: liveSet.available !== undefined ? Boolean(liveSet.available) : pt.available,
      artifacts,
    }
  }

  let parsedPoints = $derived(
    restorePoints.map((rp) =>
      overlayLiveSession(parseImportedRestorePoint(rp, selectedJob?.migration_session_id || 0)),
    ),
  )

  let selectedSession = $derived.by(() => {
    if (!selectedJob) return null
    if (selectedJob.migration_session_id > 0 && liveSessions[selectedJob.migration_session_id]) {
      return liveSessions[selectedJob.migration_session_id]
    }
    for (const pt of parsedPoints) {
      if (pt.sessionId > 0 && liveSessions[pt.sessionId]) {
        return liveSessions[pt.sessionId]
      }
    }
    return null
  })

  let selectedSchedule = $derived.by(() => {
    if (!selectedJob || !selectedSession || !Array.isArray(selectedSession.schedules)) return null
    return (
      selectedSession.schedules.find((sc) => sc.legacy_job_id === selectedJob.id) ||
      (selectedSession.schedules.length === 1 ? selectedSession.schedules[0] : null)
    )
  })

  let canConvertSelectedJob = $derived(
    Boolean(selectedSession && selectedSchedule && !(selectedSchedule.production_job_id > 0)),
  )

  // Pick initial or first available Imported History Job whenever jobs change.
  $effect(() => {
    if (jobs.length === 0) {
      selectedJobId = null
      return
    }
    if (selectedJobId != null && jobs.some((j) => j.id === selectedJobId)) {
      return
    }
    const initialNum = initialJobId != null ? Number(initialJobId) : null
    const match = initialNum != null ? jobs.find((j) => j.id === initialNum) : null
    selectedJobId = match ? match.id : jobs[0].id
  })

  // Load Restore Points for the currently selected Imported History Job.
  $effect(() => {
    const jobId = selectedJobId
    if (jobId == null) {
      restorePoints = []
      loadError = ''
      loadingPoints = false
      return
    }
    void fetchRestorePoints(jobId)
  })

  async function fetchRestorePoints(jobId) {
    const seq = ++fetchSeq
    loadingPoints = true
    loadError = ''
    try {
      const pts = (await api.getRestorePoints(jobId)) || []
      if (seq !== fetchSeq) return
      const sorted = [...pts].sort((a, b) => new Date(b.created_at) - new Date(a.created_at))
      restorePoints = sorted
      // Expand the newest restore point by default so artifacts are immediately accessible.
      expandedPoints = sorted.length > 0 ? { [sorted[0].id]: true } : {}

      const fallbackSid = selectedJob?.migration_session_id || 0
      const sessionIdSeen = Object.create(null)
      const sessionIds = []
      if (fallbackSid > 0) {
        sessionIdSeen[fallbackSid] = true
        sessionIds.push(fallbackSid)
      }
      for (const rp of sorted) {
        const parsed = parseImportedRestorePoint(rp, fallbackSid)
        if (parsed.sessionId > 0 && !sessionIdSeen[parsed.sessionId]) {
          sessionIdSeen[parsed.sessionId] = true
          sessionIds.push(parsed.sessionId)
        }
      }

      if (sessionIds.length > 0 && typeof api.getAppdataMigrationSession === 'function') {
        const entries = await Promise.all(
          sessionIds.map(async (sid) => {
            try {
              const sess = await api.getAppdataMigrationSession(sid)
              return [sid, sess]
            } catch {
              return [sid, null]
            }
          }),
        )
        if (seq !== fetchSeq) return
        const nextSessions = {}
        for (const [sid, sess] of entries) {
          if (sess) nextSessions[sid] = sess
        }
        liveSessions = nextSessions
      } else {
        liveSessions = {}
      }
    } catch (err) {
      if (seq !== fetchSeq) return
      restorePoints = []
      liveSessions = {}
      loadError = err?.message || 'Failed to load imported restore points.'
    } finally {
      if (seq === fetchSeq) {
        loadingPoints = false
      }
    }
  }

  function selectJob(jobId) {
    if (jobId === selectedJobId) return
    selectedJobId = jobId
  }

  function togglePoint(rpId) {
    expandedPoints = { ...expandedPoints, [rpId]: !expandedPoints[rpId] }
  }

  function setStateLabel(state, available) {
    if (!available) return 'Unavailable'
    switch (state) {
      case 'ok': return 'Complete'
      case 'flash_only': return 'Flash Only'
      case 'incomplete': return 'Incomplete'
      case 'failed': return 'Failed'
      default: return state || 'Imported'
    }
  }

  function setStateBadgeClass(state, available) {
    if (!available) return 'bg-danger/10 text-danger border border-danger/30'
    switch (state) {
      case 'ok': return 'bg-success/10 text-success border border-success/30'
      case 'flash_only': return 'bg-info/10 text-info border border-info/30'
      case 'failed': return 'bg-danger/10 text-danger border border-danger/30'
      case 'incomplete': return 'bg-warning/10 text-warning border border-warning/30'
      default: return 'bg-surface-3 text-text-muted border border-border'
    }
  }

  function integrityBadge(art) {
    const status = normalizeIntegrityStatus(art)
    switch (status) {
      case 'verified':
        return {
          label: 'Verified',
          cls: 'bg-success/10 text-success border border-success/30',
          title: 'Archive readability and SHA-256 checksum verified',
        }
      case 'unverified':
        return {
          label: 'Unverified',
          cls: 'bg-info/10 text-info border border-info/30',
          title: 'Archive is readable; no SHA-256 checksum entry was recorded',
        }
      case 'failed':
        return {
          label: 'Failed',
          cls: 'bg-danger/10 text-danger border border-danger/30',
          title: art.integrity_error || 'Integrity verification failed',
        }
      case 'unavailable':
        return {
          label: 'Unavailable',
          cls: 'bg-danger/10 text-danger border border-danger/30',
          title: art.integrity_error || 'Artifact is missing from disk',
        }
      default:
        return {
          label: 'Unchecked',
          cls: 'bg-surface-3 text-text-muted border border-border',
          title: 'Not yet verified',
        }
    }
  }

  function handleArtifactRestored(mode, artifact, res) {
    onRestored?.({ mode, artifact, result: res, job: selectedJob })
  }

  function handleJobConverted(res) {
    if (res?.session?.id) {
      liveSessions = { ...liveSessions, [res.session.id]: res.session }
    }
    convertModalOpen = false
    onConverted?.({ job: selectedJob, result: res })
  }

  function openRemoveConfirm() {
    removeError = ''
    confirmRemoveOpen = true
  }

  function closeRemoveConfirm() {
    if (removing) return
    confirmRemoveOpen = false
    removeError = ''
  }

  async function handleConfirmRemove() {
    const job = selectedJob
    if (!job || removing) return
    removing = true
    removeError = ''
    try {
      const result = await api.removeImportedHistory(job.id)
      confirmRemoveOpen = false
      onRemoved?.({ job, result })
    } catch (err) {
      removeError = err?.message || 'Failed to remove imported history.'
    } finally {
      removing = false
    }
  }
</script>

<div class="space-y-6">
  <!-- Imported Backups header & Job selector -->
  <section class="bg-surface-2 border border-border rounded-xl p-5 space-y-4" aria-labelledby="imported-backups-heading">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div class="space-y-1">
        <div class="flex items-center gap-2 flex-wrap">
          <h2 id="imported-backups-heading" class="text-base font-semibold text-text">
            Imported Backups
          </h2>
          <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-info/10 text-info border border-info/30">
            Read-Only Imported History
          </span>
        </div>
        <p class="text-xs text-text-muted">
          Inspect and recover archives imported from AppData Backup. Source backup files remain strictly read-only and are never modified or pruned by Vault.
        </p>
      </div>
    </div>

    <div class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2.5" role="group" aria-label="Imported History Jobs">
      {#each jobs as job (job.id)}
        {@const active = job.id === selectedJobId}
        <button
          type="button"
          aria-pressed={active}
          onclick={() => selectJob(job.id)}
          class="text-left rounded-xl border p-3.5 transition-all cursor-pointer
            {active ? 'border-vault ring-1 ring-vault/30 bg-surface' : 'border-border bg-surface/50 hover:border-vault/40'}"
        >
          <div class="flex items-center justify-between gap-2 mb-1">
            <span class="text-sm font-semibold text-text truncate" title={job.name}>{job.name}</span>
            <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-surface-3 text-text-muted shrink-0">
              Imported History
            </span>
          </div>
          <p class="text-xs text-text-dim">
            Read-only AppData Backup history
          </p>
        </button>
      {/each}
    </div>
  </section>

  <!-- Selected Job's Imported Restore Points -->
  {#if selectedJob}
    <section class="space-y-3" aria-labelledby="imported-rp-heading">
      <div class="flex items-center justify-between gap-3 flex-wrap">
        <h3 id="imported-rp-heading" class="text-sm font-semibold text-text">
          Imported Restore Points — {selectedJob.name}
        </h3>
        <div class="flex items-center gap-3 flex-wrap">
          {#if !loadingPoints && !loadError}
            <span class="text-xs text-text-muted tabular-nums">
              {parsedPoints.length} restore point{parsedPoints.length === 1 ? '' : 's'}
            </span>
          {/if}
          {#if canConvertSelectedJob}
            <button
              type="button"
              class="btn btn-primary text-xs"
              onclick={() => { convertModalOpen = true }}
            >
              Convert to Vault Job
            </button>
          {/if}
          <button
            type="button"
            class="btn btn-danger text-xs"
            onclick={openRemoveConfirm}
          >
            Remove Imported History
          </button>
        </div>
      </div>

      {#if loadingPoints}
        <Spinner text="Loading imported restore points..." />
      {:else if loadError}
        <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 flex items-start justify-between gap-3 flex-wrap">
          <div class="flex items-start gap-2.5 text-xs">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/>
            </svg>
            <div>
              <div class="font-semibold">Could not load imported restore points</div>
              <p class="mt-0.5">{loadError}</p>
            </div>
          </div>
          <button
            type="button"
            class="btn btn-secondary text-xs shrink-0"
            onclick={() => fetchRestorePoints(selectedJob.id)}
          >
            Retry
          </button>
        </div>
      {:else if parsedPoints.length === 0}
        <EmptyState
          title="No imported restore points"
          description="This Imported History Job does not have any imported AppData Backup sets yet."
        />
      {:else}
        <div class="space-y-3">
          {#each parsedPoints as rp (rp.id)}
            {@const expanded = Boolean(expandedPoints[rp.id])}
            <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
              <button
                type="button"
                aria-expanded={expanded}
                onclick={() => togglePoint(rp.id)}
                class="w-full text-left px-4 py-3.5 flex items-center justify-between gap-3 hover:bg-surface-3/40 transition-colors cursor-pointer"
              >
                <div class="min-w-0 space-y-1">
                  <div class="flex items-center gap-2 flex-wrap">
                    <span class="text-sm font-semibold font-mono text-text break-all">{rp.setName}</span>
                    <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-vault/10 text-vault-text">
                      Imported Backup
                    </span>
                    <span class="px-2 py-0.5 rounded-full text-2xs font-medium {setStateBadgeClass(rp.setState, rp.available)}">
                      {setStateLabel(rp.setState, rp.available)}
                    </span>
                  </div>
                  <div class="flex items-center gap-3 text-xs text-text-dim flex-wrap tabular-nums">
                    {#if rp.createdAt}
                      <span title={formatDate(rp.createdAt)}>{formatDate(rp.createdAt)} ({relTime(rp.createdAt)})</span>
                    {/if}
                    <span>{formatBytes(rp.sizeBytes)}</span>
                    <span>{rp.artifacts.length} artifact{rp.artifacts.length === 1 ? '' : 's'}</span>
                  </div>
                </div>
                <svg
                  aria-hidden="true"
                  class="w-4 h-4 text-text-muted shrink-0 transition-transform {expanded ? 'rotate-90' : ''}"
                  fill="none"
                  viewBox="0 0 24 24"
                  stroke="currentColor"
                >
                  <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronRight}/>
                </svg>
              </button>

              {#if expanded}
                <div class="border-t border-border px-4 py-3.5 bg-surface space-y-3">
                  {#if rp.warnings.length > 0}
                    <div class="rounded-lg border border-warning/30 bg-warning/10 p-3 text-xs text-warning space-y-1">
                      <div class="font-semibold">Import Notes</div>
                      <ul class="list-disc pl-4 space-y-0.5">
                        {#each rp.warnings as w, idx (idx)}
                          <li>{w.message || w}</li>
                        {/each}
                      </ul>
                    </div>
                  {/if}

                  {#if rp.artifacts.length === 0}
                    <p class="text-xs text-text-muted py-2">
                      No artifacts are recorded for this imported backup set.
                    </p>
                  {:else}
                    <ul class="divide-y divide-border/70">
                      {#each rp.artifacts as art (art.id || art.artifact_name)}
                        {@const badge = integrityBadge(art)}
                        {@const exportOnly = isExportOnlyArtifact(art)}
                        {@const hasSession = rp.sessionId > 0 && art.id > 0}
                        <li class="py-3 first:pt-0 last:pb-0 flex flex-col lg:flex-row lg:items-center justify-between gap-3">
                          <div class="min-w-0 space-y-1">
                            <div class="flex items-center gap-2 flex-wrap">
                              <span class="text-xs font-mono font-medium text-text break-all">{art.artifact_name}</span>
                              {#if art.container_name}
                                <span class="px-1.5 py-0.5 rounded bg-surface-3 text-2xs font-medium text-text-muted">
                                  {art.container_name}
                                </span>
                              {/if}
                              <span class="px-2 py-0.5 rounded-full text-2xs font-medium {badge.cls}" title={badge.title}>
                                {badge.label}
                              </span>
                            </div>
                            <div class="flex items-center gap-2.5 text-2xs text-text-dim flex-wrap tabular-nums">
                              <span>{formatArtifactType(art.artifact_type)}</span>
                              {#if art.compression}
                                <span>· {art.compression}</span>
                              {/if}
                              <span>· {formatBytes(art.size_bytes)}</span>
                              {#if art.integrity_error}
                                <span class="text-danger">· {art.integrity_error}</span>
                              {/if}
                            </div>
                          </div>

                          <div class="flex items-center gap-2 flex-wrap shrink-0">
                            {#if hasSession && canBrowseArtifact(art)}
                              <button
                                type="button"
                                class="btn btn-secondary text-xs"
                                onclick={() => { browsing = { sessionId: rp.sessionId, artifact: art } }}
                              >
                                Browse Contents
                              </button>
                            {/if}
                            {#if hasSession && canRestoreArtifactAlternate(art)}
                              <button
                                type="button"
                                class="btn btn-secondary text-xs"
                                onclick={() => { restoring = { sessionId: rp.sessionId, artifact: art } }}
                              >
                                {exportOnly ? 'Export to Alternate' : 'Restore to Alternate'}
                              </button>
                            {/if}
                            {#if hasSession && canRestoreArtifactInPlace(art)}
                              <button
                                type="button"
                                class="btn btn-primary text-xs"
                                onclick={() => { inPlace = { sessionId: rp.sessionId, artifact: art } }}
                              >
                                In-Place Restore
                              </button>
                            {/if}
                            {#if !art.available}
                              <span class="text-2xs text-danger">Source file unavailable</span>
                            {:else if !art.supported}
                              <span class="text-2xs text-text-dim">Unsupported format</span>
                            {:else if art.integrity_status === 'failed'}
                              <span class="text-2xs text-danger">Restore blocked (verification failed)</span>
                            {/if}
                          </div>
                        </li>
                      {/each}
                    </ul>
                  {/if}
                </div>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</div>

{#if browsing}
  <ArchiveBrowserModal
    sessionId={browsing.sessionId}
    artifact={browsing.artifact}
    onClose={() => { browsing = null }}
  />
{/if}

{#if restoring}
  <LegacyRestoreModal
    sessionId={restoring.sessionId}
    artifact={restoring.artifact}
    onClose={() => { restoring = null }}
    onRestored={(res) => handleArtifactRestored('alternate', restoring.artifact, res)}
  />
{/if}

{#if inPlace}
  <InPlaceReviewModal
    sessionId={inPlace.sessionId}
    artifact={inPlace.artifact}
    onClose={() => { inPlace = null }}
    onRestored={(res) => handleArtifactRestored('inplace', inPlace.artifact, res)}
  />
{/if}

<ConfirmDialog
  show={confirmRemoveOpen && selectedJob !== null}
  title="Remove Imported History"
  message="Remove this Imported History Job and its imported Restore Points from Vault's database?"
  confirmLabel="Remove Imported History"
  busyLabel="Removing..."
  variant="danger"
  busy={removing}
  source={selectedJob ? [{ label: 'Imported History Job', value: selectedJob.name }] : []}
  consequences={[
    "Only Vault's imported history records (this Imported History Job, its imported Restore Points, and its unreferenced read-only imported Destination) will be removed.",
    'Files on disk in the AppData Backup directory are never modified or deleted.',
    'Any converted standard Vault Job and its writable Destination remain untouched.',
  ]}
  onconfirm={handleConfirmRemove}
  oncancel={closeRemoveConfirm}
>
  {#if removeError}
    <div role="alert" class="mt-3 rounded-lg border border-danger/30 bg-danger/10 px-3 py-2 text-xs text-danger">
      {removeError}
    </div>
  {/if}
</ConfirmDialog>

<ConvertToVaultJobModal
  show={convertModalOpen && Boolean(selectedSession && selectedSchedule)}
  session={selectedSession}
  scheduleKey={selectedSchedule?.schedule_key || ''}
  onclose={() => { convertModalOpen = false }}
  onconverted={handleJobConverted}
/>
