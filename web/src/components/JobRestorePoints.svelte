<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { formatDate } from '../lib/utils.js'
  import { ICONS } from '../lib/icons.js'
  import { deleteRestorePointSummary } from '../lib/restore-confirm.js'
  import { appliesRetention, pointDestination, supports } from '../lib/supports.js'
  import RestorePointTimeline from './RestorePointTimeline.svelte'
  import ConfirmDialog from './ConfirmDialog.svelte'
  import LoadError from './LoadError.svelte'
  import InlineSpinner from './InlineSpinner.svelte'

  // A Job's Restore Points, where a single one can be deleted (#936). Deleting
  // lives here rather than in the restore wizard, so choosing what to recover
  // never sits beside a permanent delete. The typed confirmation names the
  // date and the Job (#704). Points carry no jobName, so each card skips a Job
  // badge that would only repeat the Job this list belongs to.
  /** @type {{ job: { id: number, name: string, storage_dest_id?: number }, storageList?: any[], jobs?: any[] }} */
  let { job, storageList = [], jobs = [] } = $props()

  let points = $state([])
  let loading = $state(true)
  let loadError = $state('')
  let confirmPoint = $state(null)
  let deletingId = $state(null)
  let deleteError = $state('')

  let confirmDest = $derived(confirmPoint ? pointDestination(confirmPoint, storageList, jobs) : undefined)
  let keptOn = $derived(confirmDest && supports(confirmDest, 'delete_backups') && !appliesRetention(confirmDest) ? confirmDest.name : '')
  let confirmContent = $derived(confirmPoint
    ? deleteRestorePointSummary({ ...confirmPoint, jobName: job.name }, formatDate(confirmPoint.created_at), keptOn)
    : { source: [], consequences: [] })

  async function load() {
    loading = true
    loadError = ''
    try {
      const pts = (await api.getRestorePoints(job.id)) || []
      points = pts.map((p) => ({
        ...p,
        jobId: job.id,
        storage_dest_id: p.storage_dest_id || job.storage_dest_id || 0,
      }))
    } catch (e) {
      loadError = e?.message || 'request failed'
    } finally {
      loading = false
    }
  }

  onMount(load)

  function askDelete(rp) {
    deleteError = ''
    confirmPoint = rp
  }

  async function confirmDelete() {
    const rp = confirmPoint
    if (!rp || deletingId != null) return
    deletingId = rp.id
    try {
      await api.deleteRestorePoint(job.id, rp.id)
      points = points.filter((p) => p.id !== rp.id)
    } catch (e) {
      deleteError = `Could not delete the Restore Point from ${formatDate(rp.created_at)} (${job.name}): ${e?.message || 'request failed'}`
    } finally {
      deletingId = null
      confirmPoint = null
    }
  }
</script>

<div data-job-restore-points={job.id}>
  {#if deleteError}
    <div role="alert" class="bg-danger/10 border border-danger/30 rounded-xl p-3 mb-3 flex items-start justify-between gap-3 text-xs">
      <span class="text-danger">{deleteError}</span>
      <button type="button" onclick={() => { deleteError = '' }} aria-label="Dismiss error"
        class="hit-target shrink-0 rounded text-text-dim hover:text-text cursor-pointer">
        <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
      </button>
    </div>
  {/if}

  {#if loading}
    <p role="status" class="flex items-center gap-2 text-sm text-text-muted py-2"><InlineSpinner /> Loading Restore Points…</p>
  {:else if loadError}
    <div role="alert">
      <LoadError compact title="Could not load the Restore Points" message={loadError} onretry={load} />
    </div>
  {:else if points.length === 0}
    <p class="text-sm text-text-muted py-2">This Job has no Restore Points yet.</p>
  {:else}
    <RestorePointTimeline
      {points}
      onDelete={askDelete}
      {deletingId}
      {storageList}
      {jobs}
    />
    <p class="text-xs text-text-dim mt-3">{points.length} Restore Point{points.length !== 1 ? 's' : ''}</p>
  {/if}
</div>

<ConfirmDialog
  show={confirmPoint != null}
  title="Delete Restore Point"
  message={keptOn ? 'Remove this Restore Point from Vault?' : 'Delete this Restore Point permanently?'}
  confirmLabel="Delete Restore Point"
  confirmWord="DELETE"
  busy={deletingId != null}
  busyLabel="Deleting…"
  source={confirmContent.source}
  consequences={confirmContent.consequences}
  onconfirm={confirmDelete}
  oncancel={() => { confirmPoint = null }}
/>
