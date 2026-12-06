<script>
  import { untrack } from 'svelte'
  import { ICONS } from '../../lib/icons.js'

  let {
    session,
    busy = false,
    unmetGates = [],
    onValidate,
    onUnlock,
    onBack,
  } = $props()

  let forms = $state({})

  $effect(() => {
    const schedules = session?.schedules || []
    const current = untrack(() => forms)
    let changed = false
    const next = { ...current }
    for (const sc of schedules) {
      const val = sc.validation
      const existing = next[sc.schedule_key]
      const checklist = (val?.app_health_checklist?.length
        ? val.app_health_checklist
        : [
            { key: 'data_integrity', label: 'Restored application data integrity verified', required: true, checked: false },
            { key: 'app_boots_cleanly', label: 'Application starts and responds cleanly in isolated test', required: true, checked: false },
            { key: 'config_verified', label: 'Restored configuration, paths, and permissions verified', required: true, checked: false },
          ]
      ).map((item) => ({ ...item }))

      const serverBackupId = val?.backup_run_id ? String(val.backup_run_id) : ''
      const serverRestoreId = val?.restore_run_id ? String(val.restore_run_id) : ''
      const serverDest = val?.automated_checks?.isolated_destination || ''

      if (!existing) {
        changed = true
        next[sc.schedule_key] = {
          backup_run_id: serverBackupId,
          restore_run_id: serverRestoreId,
          _synced_backup_run_id: serverBackupId,
          _synced_restore_run_id: serverRestoreId,
          isolated_destination: serverDest,
          archive_readable: Boolean(val?.automated_checks?.archive_readable),
          paths_verified: Boolean(val?.automated_checks?.paths_verified),
          files_extracted: Boolean(val?.automated_checks?.files_extracted),
          container_started: Boolean(val?.automated_checks?.container_started),
          container_start_skipped: Boolean(val?.automated_checks?.container_start_skipped),
          container_start_reason: val?.automated_checks?.container_start_reason || '',
          checklist,
          enable_schedule: true,
        }
      } else {
        const backupChanged = serverBackupId !== existing._synced_backup_run_id
        const restoreChanged = serverRestoreId !== existing._synced_restore_run_id
        if (backupChanged || restoreChanged) {
          changed = true
          next[sc.schedule_key] = {
            ...existing,
            backup_run_id: backupChanged ? serverBackupId : existing.backup_run_id,
            restore_run_id: restoreChanged ? serverRestoreId : existing.restore_run_id,
            _synced_backup_run_id: serverBackupId,
            _synced_restore_run_id: serverRestoreId,
          }
        }
      }
    }
    if (changed) {
      forms = next
    }
  })

  let schedules = $derived(session?.schedules || [])

  function archiveBadge(status) {
    switch (status) {
      case 'verified':
        return { label: 'Verified', cls: 'bg-success/10 text-success border border-success/30' }
      case 'failed':
        return { label: 'Failed', cls: 'bg-danger/10 text-danger border border-danger/30' }
      case 'stale':
        return { label: 'Stale', cls: 'bg-warning/10 text-warning border border-warning/30' }
      case 'incomplete':
        return { label: 'Incomplete', cls: 'bg-warning/10 text-warning border border-warning/30' }
      default:
        return { label: 'Pending', cls: 'bg-surface-3 text-text-muted border border-border' }
    }
  }

  function drillBadge(status) {
    switch (status) {
      case 'passed':
        return { label: 'Passed', cls: 'bg-success/10 text-success border border-success/30' }
      case 'awaiting_health_check':
        return { label: 'Awaiting Health Check', cls: 'bg-info/10 text-info border border-info/30' }
      case 'checks_failed':
        return { label: 'Checks Failed', cls: 'bg-danger/10 text-danger border border-danger/30' }
      default:
        return { label: 'Pending', cls: 'bg-surface-3 text-text-muted border border-border' }
    }
  }

  function readinessBadge(status) {
    switch (status) {
      case 'ready_for_cutover':
        return { label: 'Ready for Cutover', cls: 'bg-success/10 text-success border border-success/30' }
      case 'validation_required':
        return { label: 'Validation Required', cls: 'bg-warning/10 text-warning border border-warning/30' }
      case 'ready_for_backup':
        return { label: 'Ready for Backup', cls: 'bg-info/10 text-info border border-info/30' }
      case 'needs_review':
        return { label: 'Needs Review', cls: 'bg-warning/10 text-warning border border-warning/30' }
      default:
        return { label: 'Not Ready', cls: 'bg-surface-3 text-text-muted border border-border' }
    }
  }

  function allRequiredChecked(scheduleKey) {
    const f = forms[scheduleKey]
    if (!f?.checklist?.length) return false
    const reqItems = f.checklist.filter((it) => it.required)
    return reqItems.length > 0 && reqItems.every((it) => it.checked)
  }

  function handleSaveEvidence(scheduleKey) {
    const f = forms[scheduleKey]
    if (!f) return
    const payload = {
      automated_checks: {
        isolated_destination: (f.isolated_destination || '').trim(),
        archive_readable: Boolean(f.archive_readable),
        paths_verified: Boolean(f.paths_verified),
        files_extracted: Boolean(f.files_extracted),
        container_started: Boolean(f.container_started),
        container_start_skipped: Boolean(f.container_start_skipped),
        container_start_reason: (f.container_start_reason || '').trim(),
      },
      app_health_checklist: f.checklist.map((item) => ({ ...item })),
    }
    const bId = Number.parseInt(String(f.backup_run_id || '').trim(), 10)
    if (Number.isInteger(bId) && bId > 0) {
      payload.backup_run_id = bId
    }
    const rId = Number.parseInt(String(f.restore_run_id || '').trim(), 10)
    if (Number.isInteger(rId) && rId > 0) {
      payload.restore_run_id = rId
    }
    if ((f.isolated_destination || '').trim()) {
      payload.isolated_destination = f.isolated_destination.trim()
    }
    onValidate?.(session.id, scheduleKey, payload)
  }

  function handleConfirmHealth(scheduleKey) {
    const f = forms[scheduleKey]
    if (!f || !allRequiredChecked(scheduleKey)) return
    onValidate?.(session.id, scheduleKey, {
      app_health_checklist: f.checklist.map((item) => ({ ...item })),
      confirm_app_health: true,
    })
  }

  function handleTriggerBackup(scheduleKey) {
    onValidate?.(session.id, scheduleKey, {
      trigger_backup: true,
    })
  }

  function handleTriggerRestoreDrill(scheduleKey) {
    const f = forms[scheduleKey]
    if (!f) return
    onValidate?.(session.id, scheduleKey, {
      trigger_restore_drill: true,
      isolated_destination: f.isolated_destination.trim(),
    })
  }

  function handleUnlock(scheduleKey) {
    const f = forms[scheduleKey]
    onUnlock?.(session.id, scheduleKey, {
      enable_schedule: Boolean(f?.enable_schedule ?? true),
    })
  }
</script>

<div class="space-y-6">
  <section
    class="bg-info/10 border border-info/30 rounded-xl p-4 flex flex-wrap items-start gap-3"
    aria-label="Production validation overview"
  >
    <svg aria-hidden="true" class="w-5 h-5 text-info shrink-0 mt-0.5" fill="none" viewBox="0 0 24 24" stroke="currentColor">
      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info} />
    </svg>
    <div class="text-sm text-text space-y-1 flex-1">
      <div class="font-semibold text-info">Prove Fresh Backup & Isolated Recovery Before Unlocking Schedules</div>
      <p class="text-xs text-text-muted">
        Archive Verification proves stored archive integrity only — it does not prove application correctness.
        Complete a fresh verified Vault Backup Run, an isolated Restore Drill, and explicit application-health confirmation before unlocking each Production Job schedule.
      </p>
    </div>
    {#if onBack}
      <button type="button" class="btn btn-secondary shrink-0" onclick={() => onBack?.()} disabled={busy}>
        Back to Settings Review
      </button>
    {/if}
  </section>

  {#if unmetGates.length > 0}
    <div role="alert" class="bg-warning/10 border border-warning/30 rounded-xl p-4 space-y-2">
      <div class="text-sm font-semibold text-warning">Schedule Unlock Blocked — Unmet Gates ({unmetGates.length})</div>
      <ul class="list-disc pl-5 text-xs text-text space-y-1">
        {#each unmetGates as gate (gate.key)}
          <li>
            <span class="font-medium">{gate.label}:</span> {gate.reason}
          </li>
        {/each}
      </ul>
    </div>
  {/if}

  {#if schedules.length === 0}
    <div class="bg-surface-2 border border-border rounded-xl p-6 text-sm text-text-muted">
      No migration schedules are available for validation yet.
    </div>
  {:else}
    {#each schedules as sc (sc.schedule_key)}
      {@const val = sc.validation}
      {@const f = forms[sc.schedule_key]}
      {@const arch = archiveBadge(sc.archive_verification_status || val?.archive_verification_status)}
      {@const drill = drillBadge(sc.restore_drill_status || val?.restore_drill_status)}
      {@const ready = readinessBadge(sc.readiness_status || val?.readiness_status)}
      {@const canUnlock = Boolean(val?.can_unlock)}
      {@const scheduleUnmet = val?.unmet_gates || []}

      <section
        class="bg-surface-2 border border-border rounded-xl p-5 space-y-5"
        aria-label={`Validation for ${sc.label || sc.schedule_key}`}
      >
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h2 class="text-lg font-semibold text-text">
              {sc.proposed_production_job_name || sc.label || sc.schedule_key}
            </h2>
            <p class="text-xs text-text-muted mt-0.5">
              Schedule: <span class="font-mono">{sc.schedule_key}</span>
              {#if sc.production_job_id > 0}
                · Production Job #{sc.production_job_id}
                · {sc.schedule_locked ? 'Schedule Locked' : (sc.schedule_enabled ? 'Unlocked & Enabled' : 'Unlocked (Disabled)')}
              {:else}
                · Not reconstructed yet
              {/if}
            </p>
          </div>

          <!-- Separate status badges: Archive Verification, Restore Drill, Cutover Readiness -->
          <div class="flex flex-wrap items-center gap-2 text-xs">
            <span class="px-2.5 py-1 rounded-full font-medium {arch.cls}">
              Archive Verification: {arch.label}
            </span>
            <span class="px-2.5 py-1 rounded-full font-medium {drill.cls}">
              Restore Drill: {drill.label}
            </span>
            <span class="px-2.5 py-1 rounded-full font-medium {ready.cls}">
              Cutover Readiness: {ready.label}
            </span>
          </div>
        </div>

        {#if sc.production_job_id <= 0}
          <div class="bg-surface-3/50 border border-border rounded-lg p-3 text-xs text-text-muted">
            Reconstruct this schedule's Production Job in Step 2 before running validation.
          </div>
        {:else if f}
          <!-- Container coverage summary -->
          <div class="bg-surface border border-border rounded-lg p-3.5 text-xs space-y-1.5">
            <div class="font-semibold text-text">Fresh Backup Coverage</div>
            {#if val?.expected_containers?.length}
              <div class="text-text-muted">
                Selected current containers ({val.covered_containers?.length || 0}/{val.expected_containers.length} covered):
                <span class="font-mono text-text">{val.expected_containers.join(', ')}</span>
              </div>
              {#if val.missing_containers?.length}
                <div class="text-warning">
                  Missing from fresh backup: <span class="font-mono">{val.missing_containers.join(', ')}</span>
                </div>
              {/if}
            {:else}
              <div class="text-text-muted">No active container items on this Production Job.</div>
            {/if}
            {#if val?.backup_run_id}
              <div class="text-text-muted">
                Linked Backup Run: <span class="font-mono text-text">#{val.backup_run_id}</span>
                {#if val.backup_run_status} ({val.backup_run_status}){/if}
                {#if val.backup_restore_point_id} · Restore Point #{val.backup_restore_point_id}{/if}
              </div>
            {/if}
          </div>

          <!-- Backup & Isolated Restore Drill evidence form -->
          <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
            <div class="bg-surface border border-border rounded-lg p-4 space-y-3">
              <h3 class="text-sm font-semibold text-text">Backup & Isolated Restore Drill Evidence</h3>

              <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <label class="block text-xs space-y-1">
                  <span class="text-text-muted font-medium">Fresh Backup Run ID</span>
                  <input
                    type="text"
                    inputmode="numeric"
                    class="input w-full"
                    placeholder="e.g. 101"
                    bind:value={f.backup_run_id}
                    disabled={busy}
                  />
                </label>

                <label class="block text-xs space-y-1">
                  <span class="text-text-muted font-medium">Isolated Restore Run ID</span>
                  <input
                    type="text"
                    inputmode="numeric"
                    class="input w-full"
                    placeholder="e.g. 102"
                    bind:value={f.restore_run_id}
                    disabled={busy}
                  />
                </label>
              </div>

              <label class="block text-xs space-y-1">
                <span class="text-text-muted font-medium">Isolated Restore Destination</span>
                <input
                  type="text"
                  class="input w-full font-mono"
                  placeholder="/mnt/user/vault-restore-drill/main"
                  bind:value={f.isolated_destination}
                  disabled={busy}
                />
              </label>

              <fieldset class="space-y-2 pt-1">
                <legend class="text-xs font-medium text-text-muted">Automated Drill Checks</legend>
                <label class="flex items-center gap-2 text-xs text-text">
                  <input type="checkbox" bind:checked={f.archive_readable} disabled={busy} />
                  <span>Archive readable</span>
                </label>
                <label class="flex items-center gap-2 text-xs text-text">
                  <input type="checkbox" bind:checked={f.paths_verified} disabled={busy} />
                  <span>Paths verified</span>
                </label>
                <label class="flex items-center gap-2 text-xs text-text">
                  <input type="checkbox" bind:checked={f.files_extracted} disabled={busy} />
                  <span>Files extracted to isolated destination</span>
                </label>
                <label class="flex items-center gap-2 text-xs text-text">
                  <input type="checkbox" bind:checked={f.container_started} disabled={busy} />
                  <span>Test container started cleanly</span>
                </label>
                {#if !f.container_started}
                  <label class="flex items-center gap-2 text-xs text-text">
                    <input type="checkbox" bind:checked={f.container_start_skipped} disabled={busy} />
                    <span>Container start N/A (record explicit skip reason)</span>
                  </label>
                  {#if f.container_start_skipped}
                    <input
                      type="text"
                      class="input w-full text-xs"
                      aria-label="Container start skip reason"
                      placeholder="Explain why container start was skipped"
                      bind:value={f.container_start_reason}
                      disabled={busy}
                    />
                  {/if}
                {/if}
              </fieldset>

              <div class="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  class="btn btn-secondary w-full sm:w-auto"
                  onclick={() => handleTriggerBackup(sc.schedule_key)}
                  disabled={busy}
                >
                  Run Fresh Backup
                </button>
                <button
                  type="button"
                  class="btn btn-secondary w-full sm:w-auto"
                  onclick={() => handleTriggerRestoreDrill(sc.schedule_key)}
                  disabled={busy || !f.isolated_destination?.trim()}
                >
                  Run Isolated Restore Drill
                </button>
                <button
                  type="button"
                  class="btn btn-secondary w-full sm:w-auto"
                  onclick={() => handleSaveEvidence(sc.schedule_key)}
                  disabled={busy}
                >
                  Save Validation Evidence
                </button>
              </div>
            </div>

            <!-- Explicit Application-Health Checklist -->
            <div class="bg-surface border border-border rounded-lg p-4 space-y-3 flex flex-col justify-between">
              <div class="space-y-3">
                <div>
                  <h3 class="text-sm font-semibold text-text">Application-Health Checklist</h3>
                  <p class="text-xs text-text-muted mt-0.5">
                    Vault cannot automatically prove application correctness. Verify your restored application in the isolated drill and confirm each required check below.
                  </p>
                </div>

                <div class="space-y-2">
                  {#each f.checklist as item, idx (item.key)}
                    <label class="flex items-start gap-2.5 text-xs text-text p-2 rounded-lg bg-surface-2 border border-border/60">
                      <input
                        type="checkbox"
                        class="mt-0.5"
                        bind:checked={f.checklist[idx].checked}
                        disabled={busy}
                      />
                      <span class="flex-1">
                        {item.label}
                        {#if item.required}
                          <span class="text-warning font-medium ml-1">(required)</span>
                        {/if}
                      </span>
                    </label>
                  {/each}
                </div>

                {#if val?.app_health_confirmed_at}
                  <div class="text-xs text-success font-medium">
                    Application health confirmed at {val.app_health_confirmed_at}
                  </div>
                {/if}
              </div>

              <button
                type="button"
                class="btn btn-primary w-full sm:w-auto"
                onclick={() => handleConfirmHealth(sc.schedule_key)}
                disabled={busy || !allRequiredChecked(sc.schedule_key)}
              >
                Confirm Application Health
              </button>
            </div>
          </div>

          <!-- Gate checklist & Unlock Schedule action -->
          <div class="bg-surface border border-border rounded-lg p-4 space-y-3">
            <div class="flex flex-wrap items-center justify-between gap-3">
              <div>
                <h3 class="text-sm font-semibold text-text">Schedule Unlock Gates</h3>
                {#if scheduleUnmet.length > 0}
                  <p class="text-xs text-text-muted mt-0.5">
                    {scheduleUnmet.length} gate(s) remaining before this Production Job schedule can be unlocked.
                  </p>
                {:else}
                  <p class="text-xs text-success mt-0.5">
                    All review and validation gates passed. You can now unlock this Production Job schedule.
                  </p>
                {/if}
              </div>

              {#if sc.schedule_locked}
                <div class="flex flex-wrap items-center gap-3">
                  <label class="flex items-center gap-2 text-xs text-text">
                    <input type="checkbox" bind:checked={f.enable_schedule} disabled={busy || !canUnlock} />
                    <span>Enable schedule on unlock</span>
                  </label>
                  <button
                    type="button"
                    class="btn btn-primary"
                    onclick={() => handleUnlock(sc.schedule_key)}
                    disabled={busy || !canUnlock}
                  >
                    Unlock Schedule
                  </button>
                </div>
              {:else}
                <span class="px-3 py-1 rounded-full text-xs font-medium bg-success/10 text-success border border-success/30">
                  Schedule Unlocked
                </span>
              {/if}
            </div>

            {#if val?.gates?.length}
              <ul class="space-y-1.5 text-xs">
                {#each val.gates as gate (gate.key)}
                  <li class="flex items-start gap-2">
                    <span class="font-semibold {gate.passed ? 'text-success' : 'text-warning'}">
                      {gate.passed ? 'PASS' : 'LOCKED'}
                    </span>
                    <span class="text-text font-medium">{gate.label}</span>
                    {#if !gate.passed && gate.reason}
                      <span class="text-text-muted">— {gate.reason}</span>
                    {/if}
                  </li>
                {/each}
              </ul>
            {/if}
          </div>
        {/if}
      </section>
    {/each}
  {/if}
</div>
