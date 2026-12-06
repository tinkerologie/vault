<script>
  import { api } from '../../lib/api.js'
  import Modal from '../Modal.svelte'
  import Spinner from '../Spinner.svelte'

  let {
    show = false,
    onclose = () => {},
    onrepaired = () => {},
    onScan = null,
    onApply = null,
  } = $props()

  let scanning = $state(false)
  let applying = $state(false)
  let errorMsg = $state('')
  let scanResult = $state(null)
  let applyResult = $state(null)
  let conflicts = $state([])

  let records = $derived(scanResult?.records || [])
  let eligibleRecords = $derived(records.filter((r) => r.status === 'eligible'))
  let alreadyRepairedRecords = $derived(records.filter((r) => r.status === 'already_repaired'))
  let ambiguousRecords = $derived(records.filter((r) => r.status === 'ambiguous'))

  $effect(() => {
    if (show) {
      applyResult = null
      conflicts = []
      errorMsg = ''
      runScan()
    }
  })

  async function runScan() {
    scanning = true
    errorMsg = ''
    try {
      const fn = onScan || api.scanPreviousAppdataImports
      scanResult = await fn()
    } catch (e) {
      errorMsg = e?.message || 'Failed to scan previous AppData Backup imports.'
    } finally {
      scanning = false
    }
  }

  async function runRepair(confirmConflicts = false) {
    applying = true
    errorMsg = ''
    conflicts = []
    try {
      const fn = onApply || api.applyPreviousAppdataImportRepair
      const res = await fn({ confirm_conflicts: confirmConflicts })
      if (res?.conflicts && res.conflicts.length > 0) {
        conflicts = res.conflicts
        return
      }
      applyResult = res
      await runScan()
      onrepaired(res)
    } catch (e) {
      errorMsg = e?.message || 'Failed to repair previous AppData Backup imports.'
    } finally {
      applying = false
    }
  }
</script>

<Modal {show} title="Repair Previous AppData Backup Imports" {onclose}>
  <div class="space-y-4">
    <p class="text-sm text-text-muted">
      Rescan records created by Vault's retired AppData Backup importer and upgrade eligible entries into read-only
      <strong class="text-text">Legacy History Jobs</strong> under a guided Migration Session. Ambiguous or unverifiable
      records are left untouched for manual review.
    </p>

    {#if errorMsg}
      <div role="alert" class="p-3 rounded-lg bg-danger/10 border border-danger/30 text-sm text-danger">
        {errorMsg}
      </div>
    {/if}

    {#if applyResult}
      <div role="status" class="p-3 rounded-lg bg-success/10 border border-success/30 text-sm text-text space-y-1">
        <p class="font-medium text-success">
          {#if applyResult.repaired_sets > 0}
            Repaired {applyResult.repaired_sets} backup set{applyResult.repaired_sets !== 1 ? 's' : ''} ({applyResult.repaired_records} record{applyResult.repaired_records !== 1 ? 's' : ''} upgraded).
          {:else}
            No eligible records needed repair ({applyResult.already_repaired || 0} already repaired).
          {/if}
        </p>
        {#if applyResult.skipped_ambiguous > 0}
          <p class="text-xs text-text-muted">
            {applyResult.skipped_ambiguous} ambiguous record{applyResult.skipped_ambiguous !== 1 ? 's were' : ' was'} left untouched.
          </p>
        {/if}
        {#if applyResult.retired_old_job_ids?.length > 0}
          <p class="text-xs text-text-muted">
            Marked {applyResult.retired_old_job_ids.length} empty legacy import job{applyResult.retired_old_job_ids.length !== 1 ? 's' : ''} as retired without deleting them.
          </p>
        {/if}
      </div>
    {/if}

    {#if conflicts.length > 0}
      <div role="alert" class="p-3 rounded-lg bg-warning/10 border border-warning/30 space-y-2">
        <p class="text-sm font-medium text-warning">Naming conflict detected</p>
        <p class="text-xs text-text-muted">
          Existing Vault Jobs or Storage Destinations will never be modified or overwritten. Confirm the suggested unique names below to proceed.
        </p>
        <ul class="space-y-1 text-xs text-text">
          {#each conflicts as c (c.resource_type + ':' + c.proposed_name)}
            <li class="flex flex-wrap items-center justify-between gap-2 bg-surface-3 rounded px-2.5 py-1.5">
              <span>{c.reason}</span>
              <span class="font-mono text-vault-text">→ {c.suggested_name}</span>
            </li>
          {/each}
        </ul>
        <div class="flex justify-end">
          <button
            type="button"
            onclick={() => runRepair(true)}
            disabled={applying}
            class="px-3 py-1.5 text-xs font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40"
          >
            {applying ? 'Repairing…' : 'Confirm Suggested Names & Repair'}
          </button>
        </div>
      </div>
    {/if}

    {#if scanning}
      <Spinner text="Scanning previous AppData Backup imports..." />
    {:else if scanResult}
      <!-- Summary counts -->
      <div class="grid grid-cols-3 gap-2 text-center">
        <div class="p-2.5 rounded-lg bg-surface-3 border border-border">
          <p class="text-lg font-semibold text-vault-text">{scanResult.eligible_count || 0}</p>
          <p class="text-xs text-text-muted">Eligible</p>
        </div>
        <div class="p-2.5 rounded-lg bg-surface-3 border border-border">
          <p class="text-lg font-semibold text-success">{scanResult.already_repaired_count || 0}</p>
          <p class="text-xs text-text-muted">Already Repaired</p>
        </div>
        <div class="p-2.5 rounded-lg bg-surface-3 border border-border">
          <p class="text-lg font-semibold text-warning">{scanResult.ambiguous_count || 0}</p>
          <p class="text-xs text-text-muted">Needs Review</p>
        </div>
      </div>

      {#if records.length === 0}
        <div class="p-4 rounded-lg bg-surface-3 border border-border text-sm text-text-muted text-center">
          No previous AppData Backup import records were found in Vault.
        </div>
      {:else}
        <div class="max-h-72 overflow-y-auto space-y-3 pr-1">
          {#if eligibleRecords.length > 0}
            <section aria-label="Eligible records" class="space-y-1.5">
              <h3 class="text-xs font-semibold uppercase tracking-wide text-text-muted">Eligible for Repair</h3>
              {#each eligibleRecords as rec (rec.restore_point_id)}
                <div class="p-3 rounded-lg bg-surface-3 border border-vault/30 text-xs space-y-1">
                  <div class="flex items-center justify-between gap-2">
                    <span class="font-medium text-text truncate">{rec.job_name}</span>
                    <span class="px-2 py-0.5 rounded bg-vault/15 text-vault-text font-medium shrink-0">Eligible</span>
                  </div>
                  <p class="font-mono text-text-dim truncate">{rec.storage_path}</p>
                  <p class="text-text-muted">
                    Set <span class="font-mono text-text">{rec.set_name}</span> · {rec.artifact_count || 0} artifact{rec.artifact_count !== 1 ? 's' : ''} on disk →
                    <span class="text-text">{rec.proposed_legacy_job_name || 'AppData Backup (Legacy)'}</span>
                  </p>
                </div>
              {/each}
            </section>
          {/if}

          {#if ambiguousRecords.length > 0}
            <section aria-label="Ambiguous records needing review" class="space-y-1.5">
              <h3 class="text-xs font-semibold uppercase tracking-wide text-warning">Ambiguous / Left Untouched</h3>
              {#each ambiguousRecords as rec (rec.restore_point_id)}
                <div class="p-3 rounded-lg bg-warning/10 border border-warning/30 text-xs space-y-1">
                  <div class="flex items-center justify-between gap-2">
                    <span class="font-medium text-text truncate">{rec.job_name}</span>
                    <span class="px-2 py-0.5 rounded bg-warning/20 text-warning font-medium shrink-0">Needs Review</span>
                  </div>
                  <p class="font-mono text-text-dim truncate">{rec.storage_path}</p>
                  <p class="text-text">{rec.reason}</p>
                </div>
              {/each}
            </section>
          {/if}

          {#if alreadyRepairedRecords.length > 0}
            <section aria-label="Already repaired records" class="space-y-1.5">
              <h3 class="text-xs font-semibold uppercase tracking-wide text-success">Already Repaired</h3>
              {#each alreadyRepairedRecords as rec (rec.restore_point_id)}
                <div class="p-3 rounded-lg bg-surface-3 border border-border text-xs space-y-1">
                  <div class="flex items-center justify-between gap-2">
                    <span class="font-medium text-text truncate">{rec.job_name}</span>
                    <span class="px-2 py-0.5 rounded bg-success/15 text-success font-medium shrink-0">Repaired</span>
                  </div>
                  <p class="font-mono text-text-dim truncate">{rec.set_name || rec.storage_path}</p>
                </div>
              {/each}
            </section>
          {/if}
        </div>
      {/if}
    {/if}

    <div class="flex flex-wrap items-center justify-between gap-2 pt-3 border-t border-border">
      <a
        href="#/migration"
        onclick={onclose}
        class="text-xs font-medium text-vault-text hover:underline"
      >
        Open Guided Migration →
      </a>
      <div class="flex items-center gap-2">
        <button
          type="button"
          onclick={runScan}
          disabled={scanning || applying}
          class="px-3 py-2 text-xs font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors disabled:opacity-40"
        >
          Rescan
        </button>
        <button
          type="button"
          onclick={onclose}
          class="px-3 py-2 text-xs font-medium text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 rounded-lg transition-colors"
        >
          Close
        </button>
        <button
          type="button"
          onclick={() => runRepair(false)}
          disabled={scanning || applying || eligibleRecords.length === 0}
          class="px-4 py-2 text-xs font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors disabled:opacity-40 disabled:cursor-not-allowed"
        >
          {applying ? 'Repairing…' : `Repair Eligible Records (${eligibleRecords.length})`}
        </button>
      </div>
    </div>
  </div>
</Modal>
