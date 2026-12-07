<script>
  import { api } from '../../lib/api.js'
  import { ICONS } from '../../lib/icons.js'
  import InlineSpinner from '../InlineSpinner.svelte'

  let {
    session,
    importResult = null,
    reconstructResult = null,
    onBack = null,
    onSessionCompleted = null,
  } = $props()

  let completing = $state(false)
  let completedSessionId = $state(null)
  let completionError = $state('')
  let jobActionState = $state({})

  const isCompleted = $derived(
    session?.status === 'completed' || (session?.id != null && completedSessionId === session.id),
  )

  const importedSetCount = $derived.by(() => {
    if (importResult) {
      return (importResult.imported_sets ?? 0) + (importResult.reused_sets ?? 0)
    }
    if (typeof session?.summary?.imported_set_count === 'number') {
      return session.summary.imported_set_count
    }
    return (session?.sets ?? []).filter((s) => s.imported_restore_point_id > 0).length
  })

  const importedHistoryJobId = $derived.by(() => {
    const fromResult = importResult?.imported_restore_points?.find((rp) => rp.job_id > 0)?.job_id
    if (fromResult) return fromResult
    const fromSchedule = (session?.schedules ?? []).find((sc) => sc.legacy_job_id > 0)?.legacy_job_id
    return fromSchedule || null
  })

  const restoreHref = $derived(
    importedHistoryJobId ? `#/restore?job=${importedHistoryJobId}` : '#/restore',
  )

  const configuredJobs = $derived.by(() => {
    const byId = Object.create(null)
    const order = []
    const upsert = (entry) => {
      const existing = byId[entry.id]
      if (!existing) {
        const next = {
          ...entry,
          scheduleLabels: entry.scheduleLabel ? [entry.scheduleLabel] : [],
        }
        byId[entry.id] = next
        order.push(next)
        return
      }
      existing.addedItemCount += entry.addedItemCount
      existing.containerCount = Math.max(existing.containerCount, entry.containerCount)
      if (!existing.scheduleCron && entry.scheduleCron) {
        existing.scheduleCron = entry.scheduleCron
      }
      if (entry.initialEnabled) {
        existing.initialEnabled = true
      }
      if (entry.mode === 'create_new') {
        existing.mode = 'create_new'
      }
      if (entry.scheduleLabel && !existing.scheduleLabels.includes(entry.scheduleLabel)) {
        existing.scheduleLabels.push(entry.scheduleLabel)
      }
    }

    if (Array.isArray(reconstructResult?.schedules) && reconstructResult.schedules.length > 0) {
      for (const sc of reconstructResult.schedules) {
        if (sc.mode === 'skip' || !(sc.production_job_id > 0)) continue
        const matchingSchedule = (session?.schedules ?? []).find(
          (s) => s.schedule_key === sc.schedule_key,
        )
        upsert({
          id: sc.production_job_id,
          name: sc.production_job_name || matchingSchedule?.proposed_production_job_name || `Job #${sc.production_job_id}`,
          mode: sc.mode || 'create_new',
          addedItemCount: sc.added_item_count ?? 0,
          containerCount: sc.container_count ?? 0,
          scheduleCron: sc.schedule_cron || '',
          initialEnabled: Boolean(matchingSchedule?.schedule_enabled),
          scheduleLabel: matchingSchedule?.label || sc.schedule_key || '',
        })
      }
      return order
    }

    for (const sc of session?.schedules ?? []) {
      if (!(sc.production_job_id > 0)) continue
      upsert({
        id: sc.production_job_id,
        name: sc.proposed_production_job_name || sc.label || `Job #${sc.production_job_id}`,
        mode: 'create_new',
        addedItemCount: 0,
        containerCount: 0,
        scheduleCron: '',
        initialEnabled: Boolean(sc.schedule_enabled),
        scheduleLabel: sc.label || sc.schedule_key || '',
      })
    }
    return order
  })

  async function markCompleted() {
    if (!session?.id || completing) return
    completing = true
    completionError = ''
    try {
      const res = await api.completeMigrationSession(session.id, { confirmed: true })
      completedSessionId = session.id
      if (res?.session) {
        onSessionCompleted?.(res.session)
      }
    } catch (err) {
      completionError = err?.message || 'Failed to mark migration session completed.'
    } finally {
      completing = false
    }
  }

  let autoAttemptedForId = null
  $effect(() => {
    const sid = session?.id ?? null
    if (!sid || session?.status === 'completed' || autoAttemptedForId === sid) return
    autoAttemptedForId = sid
    markCompleted()
  })

  function updateJobState(jobId, patch) {
    jobActionState = {
      ...jobActionState,
      [jobId]: { ...(jobActionState[jobId] || {}), ...patch },
    }
  }

  async function handleEnableSchedule(jobId) {
    updateJobState(jobId, { enabling: true, error: '' })
    try {
      const res = await api.getJob(jobId)
      const job = res?.job ?? res
      const items = res?.items ?? []
      await api.updateJob(jobId, { ...job, items, enabled: true })
      updateJobState(jobId, { enabling: false, enabled: true })
    } catch (err) {
      updateJobState(jobId, {
        enabling: false,
        error: err?.message || 'Failed to enable job schedule.',
      })
    }
  }

  async function handleRunNow(jobId) {
    updateJobState(jobId, { running: true, error: '' })
    try {
      await api.runJob(jobId)
      updateJobState(jobId, { running: false, started: true })
    } catch (err) {
      updateJobState(jobId, {
        running: false,
        error: err?.message || 'Failed to start backup job.',
      })
    }
  }
</script>

<div class="space-y-6">
  <!-- Completion header -->
  <section
    class="bg-surface-2 border border-border rounded-xl p-6 space-y-4"
    aria-labelledby="finish-step-heading"
  >
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="flex items-start gap-3 min-w-0">
        <div
          class="w-10 h-10 rounded-full flex items-center justify-center shrink-0 {completionError ? 'bg-warning/15 text-warning' : 'bg-success/15 text-success'}"
        >
          {#if completing}
            <InlineSpinner size="sm" />
          {:else}
            <svg aria-hidden="true" class="w-5 h-5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path
                stroke-linecap="round"
                stroke-linejoin="round"
                stroke-width="2"
                d={completionError ? ICONS.warning : ICONS.check}
              />
            </svg>
          {/if}
        </div>
        <div class="space-y-1 min-w-0">
          <h2 id="finish-step-heading" class="text-lg font-semibold text-text">
            {#if completing}
              Finishing Migration...
            {:else if isCompleted}
              Migration Complete
            {:else}
              Finish Migration
            {/if}
          </h2>
          <p class="text-sm text-text-muted">
            Your AppData Backup migration summary is ready below. Vault has not modified or deleted any of your original AppData Backup files.
          </p>
        </div>
      </div>

      {#if completionError}
        <button
          type="button"
          class="btn btn-primary shrink-0"
          onclick={markCompleted}
          disabled={completing}
        >
          Mark Migration Completed
        </button>
      {/if}
    </div>

    {#if completionError}
      <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-lg p-3 text-sm">
        {completionError}
      </div>
    {/if}
  </section>

  <!-- Summary cards -->
  <div class="grid grid-cols-1 lg:grid-cols-2 gap-6">
    <!-- Imported backup history -->
    <section
      class="bg-surface-2 border border-border rounded-xl p-5 flex flex-col justify-between gap-4"
      aria-labelledby="finish-imported-heading"
    >
      <div class="space-y-2">
        <h3 id="finish-imported-heading" class="text-base font-semibold text-text">
          Imported Backup History
        </h3>
        {#if importedSetCount > 0}
          <p class="text-sm text-text-muted">
            <span class="font-semibold text-text">{importedSetCount} backup {importedSetCount === 1 ? 'set' : 'sets'}</span>
            {importedSetCount === 1 ? 'is' : 'are'} available in Vault as read-only Restore Points. Browse and restore them anytime from the main Restore page.
          </p>
        {:else}
          <p class="text-sm text-text-muted">
            No existing backup sets were imported in this session. You can always browse or restore backups from the main Restore page.
          </p>
        {/if}
      </div>

      <div>
        <a href={restoreHref} class="btn btn-secondary inline-flex items-center gap-2">
          {importedHistoryJobId ? 'View & Restore Imported Backups' : 'Open Restore Page'}
        </a>
      </div>
    </section>

    <!-- Created / updated Vault Jobs -->
    <section
      class="bg-surface-2 border border-border rounded-xl p-5 space-y-4"
      aria-labelledby="finish-jobs-heading"
    >
      <div class="space-y-1">
        <h3 id="finish-jobs-heading" class="text-base font-semibold text-text">
          Future Vault Jobs
        </h3>
        <p class="text-xs text-text-muted">
          Newly created Jobs start disabled so they do not overlap your old AppData Backup schedule.
        </p>
      </div>

      {#if configuredJobs.length === 0}
        <p class="text-sm text-text-muted">
          No future Vault Jobs were created or updated in this session. You can configure a Job anytime from the Jobs page.
        </p>
      {:else}
        <div class="space-y-3">
          {#each configuredJobs as job (job.id)}
            {@const st = jobActionState[job.id] || {}}
            {@const isEnabled = st.enabled ?? job.initialEnabled}
            <div class="bg-surface-3/50 border border-border rounded-lg p-3.5 space-y-2.5">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <div class="min-w-0">
                  <div class="text-sm font-semibold text-text truncate">{job.name}</div>
                  <div class="text-xs text-text-muted mt-0.5">
                    {#if job.mode === 'append_existing'}
                      Added {job.addedItemCount} {job.addedItemCount === 1 ? 'item' : 'items'} to existing Job
                    {:else}
                      Created new Vault Job
                    {/if}
                    {#if job.scheduleLabels?.length > 1}
                      ({job.scheduleLabels.join(', ')})
                    {/if}
                    {#if job.scheduleCron}
                      · Schedule: <span class="font-mono">{job.scheduleCron}</span>
                    {/if}
                  </div>
                </div>
                <span
                  class="px-2 py-0.5 rounded-full text-xs font-medium shrink-0 {isEnabled ? 'bg-success/10 text-success border border-success/30' : 'bg-surface-4 text-text-muted border border-border'}"
                >
                  {isEnabled ? 'Schedule enabled' : 'Disabled'}
                </span>
              </div>

              {#if st.error}
                <div role="alert" class="text-xs text-danger">{st.error}</div>
              {/if}

              <div class="flex flex-wrap items-center gap-2">
                {#if !isEnabled}
                  <button
                    type="button"
                    class="btn btn-secondary text-xs"
                    onclick={() => handleEnableSchedule(job.id)}
                    disabled={st.enabling}
                  >
                    {st.enabling ? 'Enabling...' : 'Enable schedule'}
                  </button>
                {/if}
                <button
                  type="button"
                  class="btn btn-secondary text-xs"
                  onclick={() => handleRunNow(job.id)}
                  disabled={st.running || st.started}
                >
                  {#if st.running}
                    Starting...
                  {:else if st.started}
                    Backup started
                  {:else}
                    Run first backup now
                  {/if}
                </button>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  </div>

  <!-- Non-blocking operator reminder -->
  <section
    class="bg-info/10 border border-info/30 rounded-xl p-4 flex items-start gap-3"
    aria-labelledby="finish-reminder-heading"
  >
    <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info} />
    </svg>
    <div class="space-y-1 text-sm">
      <h3 id="finish-reminder-heading" class="font-semibold text-text">Next steps</h3>
      <ul class="list-disc list-inside text-xs text-text-muted space-y-1">
        <li>
          Remember to disable your old AppData Backup plugin schedule in Unraid (<span class="font-medium text-text">Settings → Appdata Backup</span>) once you are happy with your Vault backups.
        </li>
        <li>
          Keep your existing <span class="font-mono text-text">ab_*</span> backup folder read-only until you no longer need imported history.
        </li>
      </ul>
    </div>
  </section>

  <!-- Footer navigation -->
  <div class="flex flex-wrap items-center justify-between gap-3 pt-2">
    <div>
      {#if onBack}
        <button type="button" class="btn btn-secondary" onclick={() => onBack?.()}>
          Back to Import
        </button>
      {/if}
    </div>
    <div class="flex flex-wrap items-center gap-2">
      <a href="#/storage" class="btn btn-secondary">Back to Storage</a>
      <a href="#/jobs" class="btn btn-primary">Go to Jobs</a>
    </div>
  </div>
</div>
