<script>
  import { onMount } from 'svelte'
  import { api } from '../../lib/api.js'
  import { ICONS } from '../../lib/icons.js'
  import { isImportedHistoryJob } from '../../lib/imported-history.js'
  import { formatBytes } from '../../lib/utils.js'
  import PathBrowser from '../PathBrowser.svelte'

  const NEW_DEST_VALUE = '__new__'

  let {
    session,
    busy = false,
    importResult = null,
    reconstructResult = null,
    onImport = null,
    onReconstruct = null,
    onComplete = null,
    onRefresh = null,
    onBack = null,
  } = $props()

  let selectedIds = $state({})
  let initializedSessionId = $state(null)
  let scheduleOverrides = $state({})
  let scheduleConfigs = $state({})
  let loadedJobs = $state([])
  let loadedDestinations = $state([])
  let localImportResult = $state(null)
  let localReconstructResult = $state(null)
  let reconstructConflicts = $state([])
  let submitting = $state(false)
  let localError = $state('')

  const sets = $derived(session?.sets ?? [])
  const schedules = $derived(session?.schedules ?? [])
  const hasConfig = $derived(
    Boolean(session?.config_path?.trim()) ||
      schedules.some((sc) => (sc.settings_summary?.settings_version ?? 0) > 0),
  )

  const writableDestinations = $derived(
    loadedDestinations.filter((d) => !d.read_only && !d.migration_source),
  )
  const writableJobs = $derived(
    loadedJobs.filter((j) => !isImportedHistoryJob(j) && !j.source_id),
  )

  const activeImportResult = $derived(importResult ?? localImportResult)
  const activeReconstructResult = $derived(reconstructResult ?? localReconstructResult)
  const importConflicts = $derived(activeImportResult?.conflicts ?? [])
  const unavailableSets = $derived(sets.filter((s) => !s.available))
  const sourceUnavailable = $derived(
    session?.status === 'source_unavailable' || unavailableSets.length > 0,
  )
  const selectedIdList = $derived(
    Object.entries(selectedIds)
      .filter(([, checked]) => Boolean(checked))
      .map(([id]) => Number(id)),
  )
  const isBusy = $derived(busy || submitting)

  const anyFutureJobSelected = $derived(
    hasConfig &&
      schedules.some((sc) => {
        const cfg = scheduleConfigs[sc.schedule_key]
        return (cfg?.mode ?? 'create_new') !== 'skip'
      }),
  )

  const primaryActionLabel = $derived.by(() => {
    if (isBusy) return 'Importing...'
    if (selectedIdList.length === 0 && !anyFutureJobSelected) {
      return 'Continue'
    }
    return 'Import & Continue'
  })

  function defaultDestinationPath(sc) {
    const root = (sc?.source_root || '').trim().replace(/\/+$/, '')
    if (!root) {
      return sc?.schedule_key && sc.schedule_key !== 'main'
        ? `/mnt/user/vault-appdata-backups-${sc.schedule_key}`
        : '/mnt/user/vault-appdata-backups'
    }
    const idx = root.lastIndexOf('/')
    const parent = idx > 0 ? root.slice(0, idx) : ''
    const base = idx >= 0 ? root.slice(idx + 1) : root
    const suffix = sc?.schedule_key && sc.schedule_key !== 'main' ? `-${sc.schedule_key}` : ''
    return `${parent}/vault-${base || 'appdata-backups'}${suffix}`
  }

  function pathsOverlap(a, b) {
    const ca = (a || '').trim().replace(/\/+$/, '')
    const cb = (b || '').trim().replace(/\/+$/, '')
    if (!ca || !cb) return false
    return ca === cb || ca.startsWith(`${cb}/`) || cb.startsWith(`${ca}/`)
  }

  function validateNewDestPath(path, sourceRoot) {
    const clean = (path || '').trim()
    if (!clean) return 'Choose a destination folder.'
    if (!clean.startsWith('/')) return 'Destination path must be an absolute path.'
    if (sourceRoot && pathsOverlap(clean, sourceRoot)) {
      return 'Destination path must not overlap the AppData Backup source folder.'
    }
    return ''
  }

  function findWritableDestId(destId) {
    if (!(destId > 0)) return ''
    const match = writableDestinations.find((d) => d.id === destId)
    return match ? String(match.id) : ''
  }

  function resolveSavedScheduleState(sc, sid) {
    const firstDestId = writableDestinations[0]?.id
    const firstJobId = writableJobs[0]?.id
    const matchedJob = sc.production_job_id > 0
      ? writableJobs.find((j) => j.id === sc.production_job_id)
      : null

    let mode = 'create_new'
    let jobName = sc.proposed_production_job_name || 'AppData Backup'
    let targetJobId = firstJobId ? String(firstJobId) : ''
    let savedDestId = findWritableDestId(sc.production_dest_id)

    if (matchedJob) {
      if (matchedJob.migration_session_id !== sid) {
        mode = 'append_existing'
        targetJobId = String(matchedJob.id)
      } else {
        if (matchedJob.name) jobName = matchedJob.name
        if (!savedDestId && matchedJob.storage_dest_id > 0) {
          savedDestId = findWritableDestId(matchedJob.storage_dest_id)
        }
      }
    }

    const destinationChoice = savedDestId || (firstDestId ? String(firstDestId) : NEW_DEST_VALUE)

    return {
      mode,
      jobName,
      destinationChoice,
      destinationName: sc.proposed_dest_name || 'Vault AppData Backups',
      destinationPath: defaultDestinationPath(sc),
      targetJobId,
      includeMissing: false,
    }
  }

  // Initialize default selections once per session ID: all available sets checked,
  // and per-schedule future-backup defaults ready (restoring saved choices when present).
  $effect(() => {
    const sid = session?.id ?? null
    if (sid === null || sid === initializedSessionId) return
    initializedSessionId = sid

    const nextSelected = {}
    for (const s of session?.sets ?? []) {
      if (s.available) nextSelected[s.id] = true
    }
    selectedIds = nextSelected

    const nextConfigs = {}
    for (const sc of session?.schedules ?? []) {
      nextConfigs[sc.schedule_key] = resolveSavedScheduleState(sc, sid)
    }
    scheduleConfigs = nextConfigs
  })

  // When destinations or jobs finish loading asynchronously, restore saved
  // selections (or populate defaults) for schedules that haven't been customized yet.
  $effect(() => {
    const firstDestId = writableDestinations[0]?.id
    const firstJobId = writableJobs[0]?.id
    if (!firstDestId && !firstJobId) return

    const sid = session?.id ?? null
    let changed = false
    const updated = { ...scheduleConfigs }
    for (const sc of schedules) {
      const cur = updated[sc.schedule_key]
      if (!cur) continue
      let next = cur

      const matchedJob = sc.production_job_id > 0
        ? writableJobs.find((j) => j.id === sc.production_job_id)
        : null
      const savedDestId =
        findWritableDestId(sc.production_dest_id) ||
        (matchedJob?.migration_session_id === sid ? findWritableDestId(matchedJob.storage_dest_id) : '')

      if (!cur._userPickedDest) {
        if (savedDestId && cur.destinationChoice !== savedDestId) {
          next = { ...next, destinationChoice: savedDestId }
          changed = true
        } else if (!savedDestId && firstDestId && cur.destinationChoice === NEW_DEST_VALUE) {
          next = { ...next, destinationChoice: String(firstDestId) }
          changed = true
        }
      }

      if (matchedJob) {
        if (matchedJob.migration_session_id !== sid) {
          if (!cur._userPickedMode && cur.mode !== 'append_existing') {
            next = { ...next, mode: 'append_existing' }
            changed = true
          }
          if (!cur._userPickedJob && cur.targetJobId !== String(matchedJob.id)) {
            next = { ...next, targetJobId: String(matchedJob.id) }
            changed = true
          }
        } else if (!cur._userEditedJobName && matchedJob.name && cur.jobName !== matchedJob.name) {
          next = { ...next, jobName: matchedJob.name }
          changed = true
        }
      } else if (firstJobId && !cur.targetJobId && !cur._userPickedJob) {
        next = { ...next, targetJobId: String(firstJobId) }
        changed = true
      }

      updated[sc.schedule_key] = next
    }
    if (changed) {
      scheduleConfigs = updated
    }
  })

  onMount(async () => {
    await Promise.all([
      api
        .listJobs()
        .then((res) => {
          loadedJobs = Array.isArray(res) ? res : (res?.jobs ?? [])
        })
        .catch(() => {
          loadedJobs = []
        }),
      api
        .listStorage()
        .then((res) => {
          loadedDestinations = Array.isArray(res) ? res : (res?.destinations ?? [])
        })
        .catch(() => {
          loadedDestinations = []
        }),
    ])
  })

  function toggleSet(id) {
    selectedIds = { ...selectedIds, [id]: !selectedIds[id] }
    localError = ''
  }

  function selectAllAvailable() {
    const next = {}
    for (const s of sets) {
      if (s.available) next[s.id] = true
    }
    selectedIds = next
    localError = ''
  }

  function clearSelection() {
    selectedIds = {}
    localError = ''
  }

  function updateScheduleConfig(scheduleKey, patch) {
    const cur = scheduleConfigs[scheduleKey] || {}
    scheduleConfigs = {
      ...scheduleConfigs,
      [scheduleKey]: { ...cur, ...patch },
    }
    localError = ''
    reconstructConflicts = []
  }

  function setOverrideField(scheduleKey, field, value) {
    const current = scheduleOverrides[scheduleKey] || {}
    scheduleOverrides = {
      ...scheduleOverrides,
      [scheduleKey]: {
        ...current,
        [field]: value,
      },
    }
  }

  function buildOverridesPayload() {
    const out = {}
    for (const [key, val] of Object.entries(scheduleOverrides)) {
      const historyJobName = (val?.history_job_name || '').trim()
      const storageName = (val?.storage_name || '').trim()
      if (historyJobName || storageName) {
        out[key] = {}
        if (historyJobName) out[key].legacy_job_name = historyJobName
        if (storageName) out[key].storage_name = storageName
      }
    }
    return Object.keys(out).length > 0 ? out : undefined
  }

  function buildReconstructPayload() {
    const list = []
    for (const sc of schedules) {
      const cfg = scheduleConfigs[sc.schedule_key] || { mode: 'create_new' }
      const mode = cfg.mode || 'create_new'

      if (mode === 'skip') {
        list.push({
          schedule_key: sc.schedule_key,
          mode: 'skip',
        })
        continue
      }

      if (mode === 'append_existing') {
        const targetId = Number(cfg.targetJobId)
        if (!targetId) {
          return {
            error: `Choose an existing Vault Job for "${sc.label || sc.schedule_key}".`,
          }
        }
        list.push({
          schedule_key: sc.schedule_key,
          mode: 'append_existing',
          target_job_id: targetId,
          include_missing_containers: Boolean(cfg.includeMissing),
        })
        continue
      }

      const jobName = (cfg.jobName || '').trim()
      if (!jobName) {
        return {
          error: `Enter a Vault Job name for "${sc.label || sc.schedule_key}".`,
        }
      }

      const item = {
        schedule_key: sc.schedule_key,
        mode: 'create_new',
        production_job_name: jobName,
        include_missing_containers: Boolean(cfg.includeMissing),
      }

      if (cfg.destinationChoice && cfg.destinationChoice !== NEW_DEST_VALUE) {
        item.destination_id = Number(cfg.destinationChoice)
      } else {
        const destName = (cfg.destinationName || '').trim()
        const destPath = (cfg.destinationPath || '').trim()
        if (!destName) {
          return {
            error: `Enter a Destination name for "${sc.label || sc.schedule_key}".`,
          }
        }
        const pathErr = validateNewDestPath(destPath, sc.source_root)
        if (pathErr) {
          return { error: pathErr }
        }
        item.destination_name = destName
        item.destination_type = 'local'
        item.destination_path = destPath
      }

      list.push(item)
    }

    return { payload: { schedules: list } }
  }

  async function runImport(confirmConflicts = false) {
    const payload = {
      set_ids: selectedIdList,
      confirm_conflicts: confirmConflicts,
    }
    const overrides = buildOverridesPayload()
    if (overrides) {
      payload.schedule_overrides = overrides
    }
    const res = onImport
      ? await onImport(payload)
      : await api.importMigrationSets(session.id, payload)
    localImportResult = res
    return res
  }

  async function runReconstruct(payload) {
    const res = onReconstruct
      ? await onReconstruct(payload)
      : await api.reconstructMigrationJobs(session.id, payload)
    if (res?.conflicts?.length > 0) {
      reconstructConflicts = res.conflicts
      return { res, hasConflicts: true }
    }
    reconstructConflicts = []
    localReconstructResult = res
    return { res, hasConflicts: false }
  }

  async function handleSubmit(confirmConflicts = false) {
    localError = ''
    reconstructConflicts = []

    const wantImport = selectedIdList.length > 0
    const wantReconstruct = anyFutureJobSelected

    if (!wantImport && !wantReconstruct) {
      if (onComplete) {
        await onComplete({ importResult: null, reconstructResult: null })
      } else {
        localError = 'Select at least one backup set to import or configure a future Vault Job.'
      }
      return
    }

    let reconBuilt = null
    if (wantReconstruct) {
      reconBuilt = buildReconstructPayload()
      if (reconBuilt.error) {
        localError = reconBuilt.error
        return
      }
    }

    submitting = true
    try {
      let importOutcome = null
      let reconstructOutcome = null

      if (wantImport) {
        importOutcome = await runImport(confirmConflicts)
        if (!importOutcome || (importOutcome.conflicts && importOutcome.conflicts.length > 0)) {
          return
        }
      }

      if (wantReconstruct && reconBuilt?.payload) {
        const outcome = await runReconstruct(reconBuilt.payload)
        if (outcome.hasConflicts) {
          return
        }
        reconstructOutcome = outcome.res
      }

      await onComplete?.({ importResult: importOutcome, reconstructResult: reconstructOutcome })
    } catch (err) {
      if (err?.conflicts?.length > 0) {
        reconstructConflicts = err.conflicts
      } else {
        localError = err?.message || 'Import failed. Check your settings and try again.'
      }
    } finally {
      submitting = false
    }
  }

  const WEEKDAY_NAMES = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat']

  function clampInt(val, min, max) {
    const num = Number(val)
    if (!Number.isFinite(num)) return min
    return Math.min(max, Math.max(min, Math.trunc(num)))
  }

  function formatSchedulePreview(summary) {
    const freq = (summary?.frequency || '').trim().toLowerCase()
    const min = clampInt(summary?.frequency_minute ?? 0, 0, 59)
    const hour = clampInt(summary?.frequency_hour ?? 0, 0, 23)
    switch (freq) {
      case '':
      case 'disabled':
        return 'Manual only (no schedule)'
      case 'daily':
        return `Daily (${min} ${hour} * * *)`
      case 'weekly': {
        const dow = clampInt(summary?.frequency_weekday ?? 0, 0, 6)
        return `Weekly on ${WEEKDAY_NAMES[dow]} (${min} ${hour} * * ${dow})`
      }
      case 'monthly': {
        const dom = clampInt(summary?.frequency_day_of_month ?? 1, 1, 31)
        return `Monthly on day ${dom} (${min} ${hour} ${dom} * *)`
      }
      case 'custom': {
        const raw = (summary?.frequency_custom || '').trim()
        return raw ? `Custom (${raw})` : 'Custom (configure schedule in Vault)'
      }
      default:
        return `Manual (${summary.frequency})`
    }
  }

  function summarizeDiscoveredItems(sc) {
    const summary = sc?.settings_summary || {}
    const containers = []

    if (Array.isArray(sc?.preview_containers)) {
      for (const name of sc.preview_containers) {
        const clean = (name || '').trim()
        if (clean) containers.push(clean)
      }
    } else {
      const seen = Object.create(null)
      const isSkipped = (name) => {
        const ov = summary.container_overrides?.[name]
        if (ov?.skip) return ov.skip.toLowerCase() === 'yes'
        return Boolean(summary.default_skip)
      }
      const addContainer = (name) => {
        const clean = (name || '').trim()
        if (!clean || clean.startsWith('__grp__') || seen[clean]) return
        seen[clean] = true
        containers.push(clean)
      }

      if (sc?.schedule_key === 'extra') {
        const allowed = new Set((summary.extra_containers ?? []).map((c) => (c || '').trim()).filter(Boolean))
        for (const name of summary.container_order ?? []) {
          if (allowed.has((name || '').trim())) addContainer(name)
        }
        for (const name of summary.extra_containers ?? []) addContainer(name)
      } else {
        for (const name of summary.container_order ?? []) {
          const clean = (name || '').trim()
          if (clean && !isSkipped(clean)) addContainer(clean)
        }
        for (const name of Object.keys(summary.container_overrides ?? {}).sort()) {
          if (!isSkipped(name)) addContainer(name)
        }
      }

      if (containers.length === 0 && !summary.default_skip && sc?.schedule_key !== 'extra') {
        for (const s of sets) {
          if (s.schedule_key !== sc.schedule_key) continue
          for (const a of s.artifacts ?? []) {
            if (a.artifact_type === 'container_archive' && a.container_name && !isSkipped(a.container_name)) {
              addContainer(a.container_name)
            }
          }
        }
      }
    }

    const extras = []
    if (summary.flash_backup) extras.push('USB flash')
    if (summary.backup_vm_meta) extras.push('VM metadata')
    if ((summary.include_files?.length ?? 0) > 0) {
      extras.push(`${summary.include_files.length} extra path${summary.include_files.length === 1 ? '' : 's'}`)
    }

    let containerText = summary.default_skip || sc?.schedule_key === 'extra'
      ? 'No containers selected'
      : 'All installed Docker containers'
    if (containers.length > 0) {
      const preview = containers.slice(0, 5).join(', ')
      const extraCount = containers.length > 5 ? ` +${containers.length - 5} more` : ''
      containerText = `${containers.length} container${containers.length === 1 ? '' : 's'} (${preview}${extraCount})`
    }

    return {
      containerText,
      extrasText: extras.length > 0 ? extras.join(', ') : '',
    }
  }

  function stateBadgeClass(state, available) {
    if (!available) return 'bg-danger/10 text-danger border border-danger/30'
    switch (state) {
      case 'ok':
        return 'bg-success/10 text-success border border-success/30'
      case 'flash_only':
        return 'bg-info/10 text-info border border-info/30'
      case 'failed':
        return 'bg-danger/10 text-danger border border-danger/30'
      case 'incomplete':
        return 'bg-warning/10 text-warning border border-warning/30'
      default:
        return 'bg-surface-3 text-text-muted border border-border'
    }
  }

  function setArtifactStats(s) {
    const arts = s?.artifacts ?? []
    let valid = 0
    let warned = 0
    for (const a of arts) {
      const badIntegrity = ['corrupt', 'checksum_mismatch', 'failed', 'missing'].includes(
        (a.integrity_status || '').toLowerCase(),
      )
      if (a.available && a.supported && !badIntegrity) {
        valid++
      } else {
        warned++
      }
    }
    return { total: arts.length, valid, warned }
  }

  function scheduleLabel(key) {
    const sc = schedules.find((item) => item.schedule_key === key)
    return sc?.label || key
  }
</script>

<div class="space-y-6">
  <!-- Header -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="import-step-heading">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="space-y-1 min-w-0">
        <h2 id="import-step-heading" class="text-lg font-semibold text-text">
          Import Backups &amp; Configure Future Jobs
        </h2>
        <p class="text-sm text-text-muted">
          Choose which existing AppData Backup sets to adopt into Vault and decide how future backups should run.
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2 shrink-0">
        {#if onBack}
          <button type="button" class="btn btn-secondary" onclick={() => onBack?.()} disabled={isBusy}>
            Back
          </button>
        {/if}
        <button
          type="button"
          class="btn btn-primary"
          onclick={() => handleSubmit(false)}
          disabled={isBusy}
        >
          {primaryActionLabel}
        </button>
      </div>
    </div>
  </section>

  <!-- Source availability warning banner -->
  {#if sourceUnavailable}
    <section
      role="status"
      aria-label="Source availability warning"
      class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 flex flex-wrap items-start justify-between gap-3"
    >
      <div class="flex items-start gap-3 min-w-0 flex-1">
        <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error} />
        </svg>
        <div class="text-sm space-y-1">
          <div class="font-semibold">Backup source currently unavailable</div>
          <p class="text-xs text-text-muted">
            {unavailableSets.length} backup set(s) are unreachable on disk. Vault preserves all imported
            Restore Points and prior integrity verification evidence. Reconnect the storage source and
            refresh to restore availability.
          </p>
        </div>
      </div>
      {#if onRefresh}
        <button
          type="button"
          class="btn btn-secondary shrink-0"
          onclick={() => onRefresh?.(session.id)}
          disabled={isBusy}
        >
          Reconnect &amp; Refresh
        </button>
      {/if}
    </section>
  {/if}

  <!-- Validation error -->
  {#if localError}
    <div role="alert" class="bg-danger/10 border border-danger/30 text-danger rounded-xl p-4 text-sm">
      {localError}
    </div>
  {/if}

  <!-- Import name conflicts panel (409 Conflict) -->
  {#if importConflicts.length > 0}
    <section
      role="alert"
      aria-labelledby="conflict-heading"
      class="bg-warning/10 border border-warning/30 rounded-xl p-5 space-y-4"
    >
      <div class="space-y-1">
        <h3 id="conflict-heading" class="text-base font-semibold text-warning">
          Name conflicts require confirmation
        </h3>
        <p class="text-sm text-text-muted">
          Vault never renames, merges, moves, or overwrites existing Jobs or Storage Destinations.
          Choose custom names below or confirm to use the suggested names.
        </p>
      </div>

      <div class="space-y-3">
        {#each importConflicts as conflict (`${conflict.schedule_key}:${conflict.resource_type}:${conflict.proposed_name}`)}
          <div class="bg-surface-2 border border-border rounded-lg p-3 space-y-2">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-sm font-medium text-text">
                {conflict.resource_type === 'job' ? 'Imported History Job' : 'Read-only Storage Destination'}
                ({scheduleLabel(conflict.schedule_key)})
              </span>
              <span class="text-xs text-warning font-mono">{conflict.proposed_name}</span>
            </div>
            <p class="text-xs text-text-muted">{conflict.reason}</p>
            <div class="flex flex-col sm:flex-row sm:items-center gap-2">
              <label
                class="text-xs text-text-dim shrink-0"
                for={`override-${conflict.schedule_key}-${conflict.resource_type}`}
              >
                Custom name:
              </label>
              <input
                id={`override-${conflict.schedule_key}-${conflict.resource_type}`}
                type="text"
                class="input flex-1 text-sm"
                placeholder={conflict.suggested_name}
                value={conflict.resource_type === 'job'
                  ? scheduleOverrides[conflict.schedule_key]?.history_job_name ?? ''
                  : scheduleOverrides[conflict.schedule_key]?.storage_name ?? ''}
                oninput={(e) =>
                  setOverrideField(
                    conflict.schedule_key,
                    conflict.resource_type === 'job' ? 'history_job_name' : 'storage_name',
                    e.currentTarget.value,
                  )}
              />
            </div>
          </div>
        {/each}
      </div>

      <div class="flex flex-wrap items-center gap-2">
        <button
          type="button"
          class="btn btn-primary"
          onclick={() => handleSubmit(true)}
          disabled={isBusy}
        >
          Confirm &amp; Use Suggested Names
        </button>
        <button
          type="button"
          class="btn btn-secondary"
          onclick={() => handleSubmit(false)}
          disabled={isBusy}
        >
          Retry with Custom Names
        </button>
      </div>
    </section>
  {/if}

  <!-- Reconstruct conflicts panel (409 Conflict) -->
  {#if reconstructConflicts.length > 0}
    <section
      role="alert"
      aria-labelledby="reconstruct-conflict-heading"
      class="bg-warning/10 border border-warning/30 rounded-xl p-4 space-y-2"
    >
      <h3 id="reconstruct-conflict-heading" class="text-sm font-semibold text-warning">
        Future Job naming or destination conflict
      </h3>
      <ul class="text-xs text-text-muted space-y-1 list-disc list-inside">
        {#each reconstructConflicts as conflict, idx (`${conflict.schedule_key}-${conflict.field}-${idx}`)}
          <li>{conflict.reason}</li>
        {/each}
      </ul>
    </section>
  {/if}

  <!-- Import outcome banner -->
  {#if activeImportResult && importConflicts.length === 0}
    <section
      role="status"
      aria-label="Import summary"
      class="bg-success/10 border border-success/30 rounded-xl p-4 space-y-2"
    >
      <div class="text-sm font-semibold text-success">
        Import complete — {activeImportResult.imported_sets ?? 0} imported, {activeImportResult.reused_sets ?? 0} already imported (reused)
        {#if (activeImportResult.skipped_unavailable ?? 0) > 0}
          , {activeImportResult.skipped_unavailable} skipped (unavailable)
        {/if}
      </div>
      <div class="text-xs text-text-muted">
        Imported History Jobs: {activeImportResult.created_jobs ?? 0} created, {activeImportResult.reused_jobs ?? 0} reused ·
        Read-only Destinations: {activeImportResult.created_destinations ?? 0} created, {activeImportResult.reused_destinations ?? 0} reused
      </div>
      {#if (activeImportResult.warnings ?? []).length > 0}
        <ul class="text-xs text-warning space-y-1 pt-1 list-disc list-inside">
          {#each activeImportResult.warnings as w, idx (`${w.code}-${w.subject || idx}`)}
            <li>{w.message}</li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}

  <!-- Reconstruct outcome banner -->
  {#if activeReconstructResult?.schedules?.length > 0 && reconstructConflicts.length === 0}
    <section
      role="status"
      aria-label="Future Vault Job summary"
      class="bg-success/10 border border-success/30 rounded-xl p-4 space-y-1"
    >
      <div class="text-sm font-semibold text-success">
        Future Vault backup configuration saved
      </div>
      <ul class="text-xs text-text-muted space-y-0.5">
        {#each activeReconstructResult.schedules as sr (sr.schedule_key)}
          <li>
            {#if sr.mode === 'skip'}
              {scheduleLabel(sr.schedule_key)}: Skipped
            {:else if sr.mode === 'append_existing'}
              {scheduleLabel(sr.schedule_key)}: Added {sr.added_item_count ?? 0} item(s) to "{sr.production_job_name}"
              {#if (sr.skipped_duplicate_count ?? 0) > 0}
                ({sr.skipped_duplicate_count} already present)
              {/if}
            {:else}
              {scheduleLabel(sr.schedule_key)}: Created "{sr.production_job_name}" (disabled &amp; unlocked)
            {/if}
          </li>
        {/each}
      </ul>
    </section>
  {/if}

  <!-- Section 1: Import existing backups -->
  <section class="bg-surface-2 border border-border rounded-xl p-5 space-y-4" aria-labelledby="existing-backups-heading">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div class="space-y-1">
        <h3 id="existing-backups-heading" class="text-base font-semibold text-text">
          1. Import existing backups ({selectedIdList.length} of {sets.length} selected)
        </h3>
        <p class="text-xs text-text-muted">
          Selected backup sets are adopted into a read-only Imported History Job pointing at the original folder —
          no files are copied, and imported history is excluded from Retention Policy, Garbage Collection,
          Replication, and ordinary deletion. Uncheck all sets to skip importing history.
        </p>
      </div>
      {#if sets.length > 0}
        <div class="flex flex-wrap items-center gap-2 shrink-0">
          <button type="button" class="btn btn-secondary text-xs" onclick={selectAllAvailable} disabled={isBusy}>
            Select All Available
          </button>
          <button type="button" class="btn btn-secondary text-xs" onclick={clearSelection} disabled={isBusy}>
            Clear Selection
          </button>
        </div>
      {/if}
    </div>

    {#if sets.length === 0}
      <p class="text-sm text-text-muted">No AppData Backup sets were discovered in this session.</p>
    {:else}
      <div class="space-y-3">
        {#each sets as s (s.id)}
          {@const stats = setArtifactStats(s)}
          <div class="bg-surface-3/50 border border-border rounded-lg p-4 space-y-2">
            <div class="flex flex-wrap items-start justify-between gap-3">
              <label class="flex items-start gap-3 cursor-pointer min-w-0 flex-1">
                <input
                  type="checkbox"
                  class="mt-1"
                  checked={Boolean(selectedIds[s.id])}
                  onchange={() => toggleSet(s.id)}
                  disabled={isBusy}
                  aria-label={`Select backup set ${s.set_name}`}
                />
                <div class="min-w-0 space-y-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <span class="font-mono text-sm font-semibold text-text break-all">{s.set_name}</span>
                    <span class="px-2 py-0.5 rounded-full text-xs font-medium {stateBadgeClass(s.set_state, s.available)}">
                      {!s.available ? 'Unavailable' : s.set_state}
                    </span>
                    {#if s.imported_restore_point_id}
                      <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-success/10 text-success border border-success/30">
                        Imported (RP #{s.imported_restore_point_id})
                      </span>
                    {/if}
                  </div>
                  <div class="text-xs text-text-muted">
                    Schedule: {scheduleLabel(s.schedule_key)} · {formatBytes(s.size_bytes)} ·
                    {stats.valid} valid artifact{stats.valid === 1 ? '' : 's'}
                    {#if stats.warned > 0}
                      · <span class="text-warning">{stats.warned} with warning{stats.warned === 1 ? '' : 's'}</span>
                    {/if}
                  </div>
                </div>
              </label>
            </div>

            {#if (s.warnings ?? []).length > 0 || stats.warned > 0}
              <div class="pl-7 space-y-1">
                {#each s.warnings ?? [] as w, idx (`set-${s.id}-${w.code}-${idx}`)}
                  <div class="text-xs text-warning">Warning: {w.message}</div>
                {/each}
                {#each (s.artifacts ?? []).filter((a) => !a.available || !a.supported || ['corrupt', 'checksum_mismatch', 'failed', 'missing'].includes((a.integrity_status || '').toLowerCase())) as a (a.id)}
                  <div class="text-xs text-warning">
                    Artifact <span class="font-mono">{a.artifact_name}</span>:
                    {!a.available
                      ? 'unavailable on disk'
                      : !a.supported
                        ? 'unknown or unsupported format'
                        : `integrity ${a.integrity_status}`}
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>

  <!-- Section 2: Future Vault backups -->
  <section class="bg-surface-2 border border-border rounded-xl p-5 space-y-4" aria-labelledby="future-backups-heading">
    <div class="space-y-1">
      <h3 id="future-backups-heading" class="text-base font-semibold text-text">
        2. Future Vault backups
      </h3>
      {#if hasConfig}
        <p class="text-xs text-text-muted">
          Choose where future scheduled backups from your AppData Backup configuration should go.
        </p>
      {/if}
    </div>

    {#if !hasConfig}
      <div class="bg-surface-3/50 border border-border rounded-lg p-4 text-sm text-text-muted">
        Only a backup folder was scanned (no <span class="font-mono text-text">config.json</span> found), so only
        existing backups can be imported here. You can set up a new Vault Job anytime from the Jobs page.
      </div>
    {:else}
      <div class="space-y-5">
        {#each schedules as sc (sc.schedule_key)}
          {@const cfg = scheduleConfigs[sc.schedule_key] || {
            mode: 'create_new',
            jobName: sc.proposed_production_job_name || 'AppData Backup',
            destinationChoice: NEW_DEST_VALUE,
            destinationName: sc.proposed_dest_name || 'Vault AppData Backups',
            destinationPath: defaultDestinationPath(sc),
            targetJobId: '',
            includeMissing: false,
          }}
          {@const missingList = sc.missing_containers ?? []}
          {@const notes = sc.notes ?? []}

          <div class="bg-surface-3/40 border border-border rounded-xl p-4 space-y-4">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="text-sm font-semibold text-text">
                {sc.label || sc.schedule_key}
              </div>
              {#if sc.source_root}
                <span class="text-xs font-mono text-text-dim">{sc.source_root}</span>
              {/if}
            </div>

            <!-- Mode choice -->
            <fieldset class="space-y-2">
              <legend class="sr-only">Future backup option for {sc.label || sc.schedule_key}</legend>
              <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
                <label class="flex items-start gap-2.5 p-3 rounded-lg border cursor-pointer transition-colors {cfg.mode === 'create_new' ? 'bg-primary/10 border-primary text-text' : 'bg-surface-2 border-border text-text-muted hover:border-border-hover'}">
                  <input
                    type="radio"
                    name={`mode-${sc.schedule_key}`}
                    value="create_new"
                    checked={cfg.mode === 'create_new'}
                    onchange={() => updateScheduleConfig(sc.schedule_key, { mode: 'create_new', _userPickedMode: true })}
                    disabled={isBusy}
                    class="mt-0.5"
                  />
                  <span class="text-sm font-medium">Create a new Vault Job</span>
                </label>

                <label class="flex items-start gap-2.5 p-3 rounded-lg border cursor-pointer transition-colors {cfg.mode === 'append_existing' ? 'bg-primary/10 border-primary text-text' : 'bg-surface-2 border-border text-text-muted hover:border-border-hover'}">
                  <input
                    type="radio"
                    name={`mode-${sc.schedule_key}`}
                    value="append_existing"
                    checked={cfg.mode === 'append_existing'}
                    onchange={() => updateScheduleConfig(sc.schedule_key, { mode: 'append_existing', _userPickedMode: true })}
                    disabled={isBusy}
                    class="mt-0.5"
                  />
                  <span class="text-sm font-medium">Add to an existing Vault Job</span>
                </label>

                <label class="flex items-start gap-2.5 p-3 rounded-lg border cursor-pointer transition-colors {cfg.mode === 'skip' ? 'bg-primary/10 border-primary text-text' : 'bg-surface-2 border-border text-text-muted hover:border-border-hover'}">
                  <input
                    type="radio"
                    name={`mode-${sc.schedule_key}`}
                    value="skip"
                    checked={cfg.mode === 'skip'}
                    onchange={() => updateScheduleConfig(sc.schedule_key, { mode: 'skip', _userPickedMode: true })}
                    disabled={isBusy}
                    class="mt-0.5"
                  />
                  <span class="text-sm font-medium">Skip for now</span>
                </label>
              </div>
            </fieldset>

            <!-- Mode-specific controls -->
            {#if cfg.mode === 'create_new'}
              {@const itemsPreview = summarizeDiscoveredItems(sc)}
              <div class="space-y-3 pt-1">
                <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
                  <div class="space-y-1">
                    <label class="text-xs font-medium text-text-muted" for={`job-name-${sc.schedule_key}`}>
                      New Vault Job name
                    </label>
                    <input
                      id={`job-name-${sc.schedule_key}`}
                      type="text"
                      class="input w-full text-sm"
                      value={cfg.jobName}
                      oninput={(e) => updateScheduleConfig(sc.schedule_key, { jobName: e.currentTarget.value, _userEditedJobName: true })}
                      disabled={isBusy}
                    />
                  </div>

                  <div class="space-y-1">
                    <label class="text-xs font-medium text-text-muted" for={`dest-select-${sc.schedule_key}`}>
                      Storage Destination
                    </label>
                    <select
                      id={`dest-select-${sc.schedule_key}`}
                      class="input w-full text-sm"
                      value={cfg.destinationChoice}
                      onchange={(e) =>
                        updateScheduleConfig(sc.schedule_key, {
                          destinationChoice: e.currentTarget.value,
                          _userPickedDest: true,
                        })}
                      disabled={isBusy}
                    >
                      {#each writableDestinations as dest (dest.id)}
                        <option value={String(dest.id)}>{dest.name} ({dest.type})</option>
                      {/each}
                      <option value={NEW_DEST_VALUE}>Create new destination…</option>
                    </select>
                  </div>
                </div>

                {#if cfg.destinationChoice === NEW_DEST_VALUE}
                  <div class="bg-surface-2 border border-border rounded-lg p-3 space-y-3">
                    <div class="space-y-1">
                      <label class="text-xs font-medium text-text-muted" for={`new-dest-name-${sc.schedule_key}`}>
                        New Destination name
                      </label>
                      <input
                        id={`new-dest-name-${sc.schedule_key}`}
                        type="text"
                        class="input w-full text-sm"
                        value={cfg.destinationName}
                        oninput={(e) =>
                          updateScheduleConfig(sc.schedule_key, { destinationName: e.currentTarget.value })}
                        disabled={isBusy}
                      />
                    </div>
                    <div class="space-y-1">
                      <label class="text-xs font-medium text-text-muted" for={`new-dest-path-${sc.schedule_key}`}>
                        New Destination folder
                      </label>
                      <PathBrowser
                        id={`new-dest-path-${sc.schedule_key}`}
                        label="New Destination folder"
                        bind:value={
                          () => cfg.destinationPath,
                          (v) => updateScheduleConfig(sc.schedule_key, { destinationPath: v })
                        }
                        onselect={(p) => updateScheduleConfig(sc.schedule_key, { destinationPath: p })}
                        includeZfs={true}
                        placeholder="/mnt/user/vault-appdata-backups"
                        validate={(p) => validateNewDestPath(p, sc.source_root)}
                        disabled={isBusy}
                      />
                    </div>
                  </div>
                {/if}

                <div
                  class="bg-surface-2 border border-border rounded-lg p-3 text-xs space-y-1"
                  aria-label="Translated Vault Job preview"
                >
                  <div class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                    <span class="font-medium text-text-muted">Translated schedule:</span>
                    <span class="font-mono text-text">{formatSchedulePreview(sc.settings_summary)}</span>
                  </div>
                  <div class="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
                    <span class="font-medium text-text-muted">Pre-filled items:</span>
                    <span class="text-text">{itemsPreview.containerText}</span>
                    {#if itemsPreview.extrasText}
                      <span class="text-text-dim">· Also in source: {itemsPreview.extrasText}</span>
                    {/if}
                  </div>
                </div>

                <p class="text-xs text-text-dim">
                  Created disabled and unlocked so you can review settings before enabling its schedule.
                </p>
              </div>
            {:else if cfg.mode === 'append_existing'}
              <div class="space-y-2 pt-1">
                {#if writableJobs.length === 0}
                  <p class="text-xs text-warning">
                    No existing writable Vault Jobs were found. Choose "Create a new Vault Job" or "Skip for now".
                  </p>
                {:else}
                  <div class="space-y-1">
                    <label class="text-xs font-medium text-text-muted" for={`target-job-${sc.schedule_key}`}>
                      Existing Vault Job
                    </label>
                    <select
                      id={`target-job-${sc.schedule_key}`}
                      class="input w-full text-sm"
                      value={cfg.targetJobId}
                      onchange={(e) =>
                        updateScheduleConfig(sc.schedule_key, {
                          targetJobId: e.currentTarget.value,
                          _userPickedJob: true,
                        })}
                      disabled={isBusy}
                    >
                      {#each writableJobs as job (job.id)}
                        <option value={String(job.id)}>{job.name}</option>
                      {/each}
                    </select>
                  </div>
                  <p class="text-xs text-text-muted">
                    Adds missing items only — your existing Destination, schedule, and retention stay unchanged.
                  </p>
                {/if}
              </div>
            {/if}

            <!-- Missing/stale containers toggle -->
            {#if cfg.mode !== 'skip' && missingList.length > 0}
              <div class="bg-surface-2 border border-border rounded-lg p-3">
                <label class="flex items-start gap-2.5 cursor-pointer">
                  <input
                    type="checkbox"
                    class="mt-0.5"
                    checked={Boolean(cfg.includeMissing)}
                    onchange={(e) =>
                      updateScheduleConfig(sc.schedule_key, { includeMissing: e.currentTarget.checked })}
                    disabled={isBusy}
                  />
                  <div class="space-y-0.5">
                    <span class="text-sm font-medium text-text">Include missing containers</span>
                    <p class="text-xs text-text-muted">
                      {missingList.length} container{missingList.length === 1 ? ' is' : 's are'} not currently
                      installed ({missingList.join(', ')}). Leave unchecked to skip them.
                    </p>
                  </div>
                </label>
              </div>
            {/if}

            <!-- Non-blocking translation notes -->
            {#if cfg.mode !== 'skip' && notes.length > 0}
              <div class="bg-info/10 border border-info/30 rounded-lg p-3 space-y-2" role="note" aria-label="Translation notes">
                <div class="text-xs font-semibold text-info">
                  Heads up — translation notes ({notes.length})
                </div>
                <ul class="text-xs text-text-muted space-y-1.5 list-disc list-inside">
                  {#each notes as note (note.key)}
                    <li>
                      <span class="font-medium text-text">{note.title}:</span>
                      {note.description}
                    </li>
                  {/each}
                </ul>
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</div>
