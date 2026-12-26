<script>
  import { onMount } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'
  import { api } from '../lib/api.js'
  import { onWsMessage } from '../lib/ws.svelte.js'
  import { DRILL_RUNNING, DRILLS_DISABLED, containerNotes, drillStatus, provenText } from '../lib/drills.js'
  import { describeSchedule, formatDate, relTime } from '../lib/utils.js'
  import DrillScheduleOptions from './DrillScheduleOptions.svelte'
  import InlineSpinner from './InlineSpinner.svelte'
  import LoadError from './LoadError.svelte'

  // Restore Drills card on the Disaster Recovery page (#793): each Backup Item
  // with a Database Dump, its latest drill and the latest one that proves it
  // restorable, grouped by Job with the Job's drill schedule, editable in
  // place (#855). With Restore Drills turned off it shows the history and the
  // kept schedules without any action. It reloads on restore_drill_* events;
  // it never polls.
  /** @type {{ readOnly?: boolean, refreshVersion?: number, ondirtychange?: ((dirty: boolean) => void) | null }} */
  let { readOnly = false, refreshVersion = 0, ondirtychange = null } = $props()

  const uid = $props.id()
  let loading = $state(true)
  let loadError = $state('')
  let items = $state([])
  let jobs = $state([])
  let drillsOn = $state(true)
  let active = $state(null)
  let drillTargets = $state(/** @type {Array<{ container_name: string }>} */ ([]))
  // The Job whose drill schedule is being edited, and the edit.
  let editing = $state(null)
  let draft = $state('')
  let savingSchedule = $state(false)
  let draftError = $state('')
  let scheduleError = $state('')
  let startingJob = $state(null)
  let cancelling = $state(false)
  let actionError = $state('')
  let notice = $state('')
  let expanded = new SvelteSet()

  async function load() {
    try {
      const res = await api.getRecoveryDrills()
      items = res?.items || []
      jobs = res?.jobs || []
      drillsOn = res?.enabled !== false
      active = res?.active || null
      drillTargets = res?.drill_targets || []
      loadError = ''
    } catch (e) {
      loadError = e?.message || 'Could not load Restore Drills'
    } finally {
      loading = false
    }
  }

  onMount(() => {
    load()
    const unsub = onWsMessage((msg) => {
      if (msg?.type === 'restore_drill_started' || msg?.type === 'restore_drill_completed') load()
    })
    return () => {
      unsub()
      ondirtychange?.(false)
    }
  })

  // Refresh server data in place when Drill settings change (#860), without
  // remounting the card or losing an open schedule draft.
  let lastRefresh = 0
  $effect(() => {
    if (refreshVersion !== lastRefresh) {
      lastRefresh = refreshVersion
      load()
    }
  })

  function key(it) {
    return `${it.job_id}:${it.item_name}`
  }

  function toggle(it) {
    const k = key(it)
    if (expanded.has(k)) expanded.delete(k)
    else expanded.add(k)
  }

  async function runNow(it) {
    startingJob = it.job_id
    actionError = ''
    notice = ''
    try {
      active = await api.startJobDrill(it.job_id)
      notice = `Restore Drill started for ${it.job_name}.`
    } catch (e) {
      if (e?.code === DRILLS_DISABLED) drillsOn = false
      actionError = e?.code === DRILL_RUNNING
        ? 'Another Restore Drill is running. Try again when it finishes.'
        : `Could not start the Restore Drill for ${it.job_name}: ${e?.message || 'request failed'}`
    } finally {
      startingJob = null
    }
  }

  function editSchedule(g) {
    if (savingSchedule) return
    editing = g.job_id
    draft = g.drill_schedule || ''
    scheduleError = ''
  }

  async function saveSchedule(g) {
    if (savingSchedule) return
    const jobId = g.job_id
    const submitted = draft
    savingSchedule = true
    scheduleError = ''
    try {
      const saved = await api.updateJobDrillSchedule(jobId, submitted)
      const schedule = saved?.drill_schedule ?? submitted
      const known = jobs.some((j) => j.job_id === jobId)
      jobs = known
        ? jobs.map((j) => (j.job_id === jobId ? { ...j, drill_schedule: schedule } : j))
        : [...jobs, { job_id: jobId, job_name: g.job_name, enabled: true, drill_schedule: schedule }]
      if (editing === jobId) editing = null
    } catch (e) {
      if (editing === jobId) {
        scheduleError = `Could not save the drill schedule of ${g.job_name}: ${e?.message || 'request failed'}`
      }
    } finally {
      savingSchedule = false
    }
  }

  // One group per Job, in the order the server lists them, then any Job only
  // the items name.
  const groups = $derived.by(() => {
    const out = jobs.map((j) => ({ ...j, items: [] }))
    const byId = Object.fromEntries(out.map((g) => [g.job_id, g]))
    for (const it of items) {
      let g = byId[it.job_id]
      if (!g) {
        g = { job_id: it.job_id, job_name: it.job_name, enabled: true, drill_schedule: '', items: [] }
        byId[it.job_id] = g
        out.push(g)
      }
      g.items.push(it)
    }
    return out.filter((g) => g.items.length > 0)
  })
  const actions = $derived(!readOnly && drillsOn)
  const editingGroup = $derived(editing == null ? null : groups.find((g) => g.job_id === editing) || null)
  const scheduleDirty = $derived(!readOnly && editingGroup !== null && draft.trim() !== (editingGroup.drill_schedule || '').trim())
  $effect(() => {
    ondirtychange?.(scheduleDirty)
  })

  async function cancel() {
    if (!active) return
    cancelling = true
    actionError = ''
    try {
      await api.cancelJobDrill(active.job_id, active.id)
    } catch (e) {
      actionError = `Could not cancel the Restore Drill: ${e?.message || 'request failed'}`
    } finally {
      cancelling = false
    }
  }

  // Jobs with more than one item share one Run Drill Now: a drill tests every
  // Database Dump in the Job's latest Restore Point.
  const runningJob = $derived(active?.job_id ?? null)
</script>

<section class="bg-surface-2 border border-border rounded-xl p-5 mb-8" aria-labelledby="{uid}-title" data-restore-drills>
  <div class="flex items-start justify-between gap-3 flex-wrap">
    <div class="min-w-0">
      <h2 id="{uid}-title" class="text-base font-semibold text-text">Restore Drills</h2>
      <p class="text-xs text-text-muted mt-0.5">
        {#if drillTargets.length === 0}
          A Restore Drill restores a backup's databases to temporary storage on this server and checks they open, without touching your apps. Server databases are replayed in a throwaway container with no network.
        {:else}
          A Restore Drill restores a backup's databases to temporary storage on this server and checks they open. Server databases are replayed in a throwaway container with no network, except for items that name a drill target: their dump is replayed into it instead, replacing its data: {drillTargets.map((t) => t.container_name).join(', ')}. Your other apps are not touched.
        {/if}
      </p>
    </div>
    {#if active}
      <div class="flex items-center gap-2 text-xs text-info" role="status">
        <InlineSpinner size="sm" />
        <span>Restore Drill running</span>
        <!-- Cancel stays offered with drills turned off: it stops work, never starts it. -->
        {#if !readOnly}
          <button type="button" class="btn btn-secondary text-xs" onclick={cancel} disabled={cancelling}>
            {cancelling ? 'Cancelling…' : 'Cancel drill'}
          </button>
        {/if}
      </div>
    {/if}
  </div>

  {#if actionError}
    <p class="text-xs text-danger mt-3" role="alert">{actionError}</p>
  {:else if notice}
    <p class="text-xs text-text-muted mt-3" role="status">{notice}</p>
  {/if}

  {#if loading}
    <div class="mt-4"><InlineSpinner size="sm" /></div>
  {:else if loadError}
    <div class="mt-4"><LoadError compact title="Couldn't load Restore Drills" message={loadError} onretry={load} /></div>
  {:else}
    {#if !drillsOn}
      <p class="text-sm text-text mt-4 bg-surface-3 rounded-lg p-3" data-drills-off>
        Restore Drills are turned off: no drill runs, manual or scheduled, and the Job drill schedules below are kept.
        <a href="#/recovery/drill-settings" class="text-vault-text hover:underline font-medium">Turn them on in Drill settings</a>
      </p>
    {/if}
    {#if items.length === 0}
      <div class="mt-4 text-sm text-text-muted space-y-2" data-drills-empty>
        <p>No Backup Item has a Database Dump yet, so there is nothing to drill.</p>
        <p>
          Edit a Job, open a container or folder item, and turn on SQLite Online Backup, or a Database Dump for a PostgreSQL, MySQL, MariaDB, MongoDB, Redis or Valkey container. After the next backup its databases can be drilled here.
        </p>
        <a href="#/jobs" class="action-link hit-target text-xs text-vault-text hover:underline font-medium">Turn on a Database Dump in a Job</a>
      </div>
    {:else}
      <div class="mt-4 space-y-4">
        {#each groups as g (g.job_id)}
          {@const isEditing = editing === g.job_id}
          <div class="border border-border rounded-lg" data-drill-job={g.job_id}>
            <div class="flex items-start justify-between gap-3 flex-wrap px-4 py-3 bg-surface-3/50 rounded-t-lg">
              <div class="min-w-0">
                <h3 class="text-sm font-semibold text-text break-words">{g.job_name}</h3>
                <p class="text-xs text-text-muted mt-0.5">
                  {#if !g.drill_schedule}
                    Manual drills only
                  {:else if drillsOn}
                    Scheduled: {describeSchedule(g.drill_schedule)}
                  {:else}
                    Schedule kept: {describeSchedule(g.drill_schedule)}
                  {/if}
                  {#if g.drill_schedule && !g.enabled}<span class="text-warning"> (the Job is disabled, so it does not run)</span>{/if}
                </p>
              </div>
              {#if actions}
                <div class="flex items-center gap-2 shrink-0">
                  {#if !isEditing}
                    <button type="button" class="btn btn-secondary text-xs" onclick={() => editSchedule(g)} disabled={savingSchedule} aria-label="Edit drill schedule for {g.job_name}">
                      Edit schedule
                    </button>
                  {/if}
                  <button
                    type="button"
                    class="btn btn-secondary text-xs"
                    onclick={() => runNow(g)}
                    disabled={active != null || startingJob != null}
                    aria-label="Run Drill Now for Job {g.job_name}"
                  >
                    {#if startingJob === g.job_id || runningJob === g.job_id}<InlineSpinner size="sm" />{/if}
                    Run Drill Now
                  </button>
                </div>
              {/if}
            </div>
            {#if actions && isEditing}
              <div class="px-4 py-3 border-t border-border space-y-3" data-drill-schedule-editor>
                <DrillScheduleOptions bind:value={draft} disabled={savingSchedule} onerror={(msg) => (draftError = msg)} />
                {#if scheduleError}<p class="text-xs text-danger" role="alert">{scheduleError}</p>{/if}
                <div class="flex items-center gap-2">
                  <button type="button" class="btn btn-primary text-xs" onclick={() => saveSchedule(g)} disabled={savingSchedule || !!draftError}>
                    {#if savingSchedule}<InlineSpinner size="sm" />{/if}
                    Save schedule
                  </button>
                  <button type="button" class="btn btn-secondary text-xs" onclick={() => (editing = null)} disabled={savingSchedule}>Cancel</button>
                </div>
              </div>
            {/if}
            <ul class="divide-y divide-border px-4">
              {#each g.items as it (key(it))}
                {@const latest = it.latest}
                {@const st = drillStatus(latest?.status)}
                {@const proven = provenText(it.last_passed, latest)}
                {@const open = expanded.has(key(it))}
                {@const notes = containerNotes(latest)}
                {@const hasDetail = Boolean(latest?.probe_detail || latest?.error_summary || notes.length)}
                <li class="py-3" data-drill-item={key(it)}>
                  <div class="flex items-start gap-3 flex-wrap">
                    <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5 {st.tone}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={st.icon}/></svg>
                    <div class="min-w-0 flex-1">
                      <p class="text-sm text-text">
                        <span class="font-medium">{it.item_name}</span>
                        <span class="text-text-muted">· {it.job_name}</span>
                        {#if it.dump_kind}<span class="text-xs text-text-dim uppercase ml-1">{it.dump_kind}</span>{/if}
                      </p>
                      <p class="text-xs mt-0.5">
                        <span class="font-medium {st.tone}">{st.label}</span>
                        {#if latest}
                          <span class="text-text-dim" title={formatDate(latest.drilled_at)}> · last drilled {relTime(latest.drilled_at)}</span>
                        {/if}
                      </p>
                      {#if proven}
                        <p class="text-xs text-text-muted mt-0.5" data-proven>{proven}</p>
                      {:else if latest}
                        <p class="text-xs text-text-muted mt-0.5">Not yet proven restorable: no Restore Drill of this item has passed.</p>
                      {/if}
                      {#if hasDetail}
                        <button type="button" class="text-xs text-vault-text hover:underline mt-1" aria-expanded={open} aria-controls="{uid}-detail-{key(it)}" onclick={() => toggle(it)}>
                          {open ? 'Hide details' : 'Show details'}
                        </button>
                        {#if open}
                          <div id="{uid}-detail-{key(it)}" class="mt-1.5 text-xs space-y-1 bg-surface-3 rounded-lg p-2.5">
                            {#if latest.probe_detail}<p class="text-text-muted break-words">{latest.probe_detail}</p>{/if}
                            {#if latest.error_summary}<p class="{latest.status === 'skipped_image_missing' ? 'text-warning' : 'text-danger'} break-words"><span class="font-medium">Problem:</span> {latest.error_summary}</p>{/if}
                            {#each notes as note (note.text)}
                              <p class="break-words {note.warn ? 'text-warning' : 'text-text-dim'}" data-container-note>{note.text}</p>
                            {/each}
                          </div>
                        {/if}
                      {/if}
                    </div>
                    {#if actions}
                      <button
                        type="button"
                        class="btn btn-secondary text-xs shrink-0"
                        onclick={() => runNow(it)}
                        disabled={active != null || startingJob != null}
                        aria-label="Run Drill Now for {it.item_name} in {it.job_name}"
                      >
                        {#if startingJob === it.job_id || runningJob === it.job_id}<InlineSpinner size="sm" />{/if}
                        Run Drill Now
                      </button>
                    {/if}
                  </div>
                </li>
              {/each}
            </ul>
          </div>
        {/each}
      </div>
    {/if}
  {/if}
</section>
