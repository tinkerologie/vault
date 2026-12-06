<script>
  import { api } from '../../lib/api.js'
  import { ICONS } from '../../lib/icons.js'
  import InlineSpinner from '../InlineSpinner.svelte'

  let {
    sessionId,
    artifact,
    onClose,
    onRestored,
  } = $props()

  let destinationPath = $state('')
  let overwrite = $state(false)
  let restoring = $state(false)
  let cancelling = $state(false)
  let validationError = $state('')
  let errorMsg = $state('')
  let result = $state(null)
  let dialogEl = $state(null)

  const ARTIFACT_SCOPE = {
    container_archive: {
      title: 'Restore Container Volumes to Alternate Location',
      actionLabel: 'Restore to Alternate Location',
      exportOnly: false,
      recovers: 'Extracts the archived container volume files into the alternate destination directory.',
      doesNotRecover: [
        'Container volumes only — does not recreate the Docker image or container definition.',
        'Does not stop, start, or modify any running Docker container.',
        'Does not write to original host paths or modify the legacy backup archive.',
      ],
    },
    extra_files: {
      title: 'Restore Extra Files to Alternate Location',
      actionLabel: 'Restore to Alternate Location',
      exportOnly: false,
      recovers: 'Extracts the archived extra files into the alternate destination directory.',
      doesNotRecover: [
        'Does not overwrite original host file locations.',
        'Does not modify the legacy backup archive.',
      ],
    },
    template: {
      title: 'Restore XML Template to Alternate Location',
      actionLabel: 'Restore to Alternate Location',
      exportOnly: false,
      recovers: 'Copies the Docker XML template file into the alternate destination directory.',
      doesNotRecover: [
        'Does not create or start a Docker container.',
        'Does not write to /boot/config/plugins/dockerMan/templates-user.',
      ],
    },
    vm_metadata: {
      title: 'Export VM Metadata to Alternate Location',
      actionLabel: 'Export to Alternate Location',
      exportOnly: true,
      recovers: 'Extracts VM XML metadata files (etc/libvirt/qemu/...) to the alternate destination for inspection.',
      doesNotRecover: [
        'VM metadata export only — does not define or modify libvirt VMs.',
        'Does not recover VM virtual disks or NVRAM files.',
      ],
    },
    flash_backup: {
      title: 'Export Flash Backup ZIP to Alternate Location',
      actionLabel: 'Export to Alternate Location',
      exportOnly: true,
      recovers: 'Extracts the flash backup ZIP archive to the alternate destination for inspection or manual recovery.',
      doesNotRecover: [
        'Flash ZIP export only — does not modify or replace the Unraid USB flash drive (/boot).',
        'Does not alter system boot configuration automatically.',
      ],
    },
  }

  let scope = $derived(
    ARTIFACT_SCOPE[artifact?.artifact_type] || {
      title: 'Restore Legacy Artifact to Alternate Location',
      actionLabel: 'Restore to Alternate Location',
      exportOnly: false,
      recovers: 'Extracts this legacy artifact to the selected alternate destination.',
      doesNotRecover: ['Does not modify original host paths or the legacy source archive.'],
    },
  )

  let integrityFailed = $derived(artifact?.integrity_status === 'failed')
  let integrityUnverified = $derived(
    artifact?.integrity_status === 'unverified' || artifact?.integrity_status === 'unchecked',
  )

  $effect(() => {
    if (artifact?.id) {
      const baseName = (artifact.container_name || artifact.artifact_name || 'artifact')
        .replace(/\.tar(\.gz|\.zst)?$|\.tgz$|\.zip$|\.xml$/i, '')
        .replace(/[^A-Za-z0-9_.-]+/g, '-')
      destinationPath = `/mnt/user/restore-staging/${baseName}`
      overwrite = false
      validationError = ''
      errorMsg = ''
      result = null
    }
  })

  $effect(() => {
    if (dialogEl) {
      dialogEl.focus()
    }
  })

  function handleKeydown(e) {
    if (e.key === 'Escape' && !restoring) {
      e.preventDefault()
      onClose?.()
    }
  }

  function validateDestination(raw) {
    const trimmed = (raw || '').trim()
    if (!trimmed) {
      return 'Enter an alternate destination path under /mnt or /tmp.'
    }
    if (!trimmed.startsWith('/')) {
      return 'Destination path must be an absolute path (for example /mnt/user/restore-staging/app).'
    }
    if (trimmed === '/' || /^\/+$/.test(trimmed)) {
      return 'Cannot restore to root (/). Choose a dedicated alternate directory under /mnt or /tmp.'
    }
    if (trimmed.split('/').includes('..')) {
      return 'Destination path must not contain traversal segments (..).'
    }
    const protectedPrefixes = ['/etc', '/usr', '/var', '/bin', '/sbin', '/lib', '/proc', '/sys', '/dev']
    if (protectedPrefixes.some((p) => trimmed === p || trimmed.startsWith(`${p}/`))) {
      return `Protected system path (${trimmed}) is not allowed. Choose a location under /mnt or /tmp.`
    }
    if (trimmed === '/boot' || (trimmed.startsWith('/boot/') && !trimmed.startsWith('/boot/config/plugins/'))) {
      return 'Cannot restore directly to /boot flash drive. Choose an alternate location under /mnt or /tmp.'
    }
    return ''
  }

  async function handleSubmit(e) {
    e.preventDefault()
    if (integrityFailed || restoring) return

    const err = validateDestination(destinationPath)
    validationError = err
    if (err) return

    restoring = true
    errorMsg = ''
    result = null
    try {
      const res = await api.restoreMigrationArtifact(sessionId, artifact.id, {
        destination_path: destinationPath.trim(),
        overwrite,
      })
      result = res
      onRestored?.(res)
    } catch (apiErr) {
      errorMsg = apiErr?.message || 'Legacy artifact restore failed.'
    } finally {
      restoring = false
      cancelling = false
    }
  }

  async function handleCancelRestore() {
    if (!restoring || cancelling) return
    cancelling = true
    try {
      await api.cancelAppdataMigrationOperation(sessionId)
    } catch {
      // Ignore cancel transport errors; the restore request will settle.
    }
  }

  function formatBytes(bytes) {
    if (!bytes || bytes <= 0) return '0 B'
    const units = ['B', 'KB', 'MB', 'GB', 'TB']
    let val = bytes
    let idx = 0
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024
      idx++
    }
    return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`
  }
</script>

<svelte:window onkeydown={handleKeydown} />

<div class="fixed inset-0 z-50 flex items-center justify-center p-3 sm:p-6 bg-black/60 backdrop-blur-xs">
  <button
    type="button"
    class="fixed inset-0 cursor-default"
    aria-label="Close legacy restore dialog backdrop"
    tabindex="-1"
    onclick={() => { if (!restoring) onClose?.() }}
  ></button>

  <div
    bind:this={dialogEl}
    role="dialog"
    aria-modal="true"
    aria-labelledby="legacy-restore-title"
    tabindex="-1"
    class="relative z-10 w-full max-w-2xl max-h-[90vh] flex flex-col rounded-xl bg-surface border border-border shadow-xl overflow-hidden focus:outline-none"
  >
    <div class="flex items-start justify-between gap-3 px-5 py-4 border-b border-border bg-surface-2">
      <div class="min-w-0">
        <div class="flex items-center gap-2 flex-wrap">
          <h2 id="legacy-restore-title" class="text-base font-semibold text-text">
            {scope.title}
          </h2>
          {#if scope.exportOnly}
            <span class="px-2 py-0.5 rounded-full text-2xs font-medium bg-info/10 text-info border border-info/30">
              Export Only
            </span>
          {/if}
        </div>
        <p class="text-xs text-text-muted font-mono mt-0.5 break-all">
          {artifact?.artifact_name}
          {#if artifact?.compression}
            · {artifact.compression}
          {/if}
        </p>
      </div>
      <button
        type="button"
        class="btn btn-secondary text-xs shrink-0"
        aria-label="Close legacy restore dialog"
        disabled={restoring}
        onclick={() => onClose?.()}
      >
        Close
      </button>
    </div>

    <div class="p-5 overflow-y-auto space-y-4">
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 text-xs">
        <div class="rounded-lg border border-success/30 bg-success/5 p-3 space-y-1">
          <div class="font-semibold text-success">What this recovers</div>
          <p class="text-text">{scope.recovers}</p>
        </div>
        <div class="rounded-lg border border-warning/30 bg-warning/5 p-3 space-y-1">
          <div class="font-semibold text-warning">What this does NOT recover</div>
          <ul class="list-disc pl-4 space-y-1 text-text">
            {#each scope.doesNotRecover as item, idx (idx)}
              <li>{item}</li>
            {/each}
          </ul>
        </div>
      </div>

      {#if integrityFailed}
        <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-3 text-xs text-danger flex items-start gap-2">
          <svg aria-hidden="true" class="w-4 h-4 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
          </svg>
          <div>
            <div class="font-semibold">Integrity verification failed</div>
            <p class="mt-0.5">
              This artifact failed checksum or archive verification and cannot be restored.
              {#if artifact?.integrity_error}
                ({artifact.integrity_error})
              {/if}
            </p>
          </div>
        </div>
      {:else if integrityUnverified}
        <div role="status" class="rounded-lg border border-warning/30 bg-warning/10 p-3 text-xs text-warning flex items-start gap-2">
          <svg aria-hidden="true" class="w-4 h-4 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
            <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/>
          </svg>
          <div>
            <div class="font-semibold">Unverified artifact</div>
            <p class="mt-0.5">
              No verified SHA-256 checksum is recorded for this artifact. Vault will validate archive safety before extracting, and source files remain strictly read-only.
            </p>
          </div>
        </div>
      {/if}

      {#if result}
        <div role="status" class="rounded-lg border border-success/30 bg-success/10 p-4 space-y-2 text-xs">
          <div class="font-semibold text-success text-sm flex items-center gap-1.5">
            <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
              <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/>
            </svg>
            <span>{result.export_only ? 'Export completed' : 'Alternate restore completed'}</span>
          </div>
          <div class="text-text space-y-1">
            <div>
              Destination: <span class="font-mono break-all">{result.destination_path}</span>
            </div>
            <div>
              Restored {result.files_restored} file(s) ({formatBytes(result.bytes_restored)})
              {#if result.job_run_id}
                · History Run #{result.job_run_id}
              {/if}
            </div>
          </div>
          {#if result.unverified_warning}
            <p class="text-warning">{result.unverified_warning}</p>
          {/if}
          {#if result.what_was_not_restored?.length > 0}
            <div class="pt-1 border-t border-success/20">
              <div class="font-medium text-text-muted mb-1">Not restored:</div>
              <ul class="list-disc pl-4 space-y-0.5 text-text-muted">
                {#each result.what_was_not_restored as item, idx (idx)}
                  <li>{item}</li>
                {/each}
              </ul>
            </div>
          {/if}
        </div>
      {:else}
        <form onsubmit={handleSubmit} class="space-y-4">
          <div class="space-y-1.5">
            <label for="legacy-restore-dest" class="block text-xs font-medium text-text">
              Alternate destination path
            </label>
            <input
              id="legacy-restore-dest"
              type="text"
              bind:value={destinationPath}
              disabled={restoring || integrityFailed}
              placeholder="/mnt/user/restore-staging/app"
              class="w-full rounded-lg border border-border bg-surface-2 px-3 py-2 text-xs font-mono text-text focus:outline-none focus:ring-2 focus:ring-vault/40"
            />
            <p class="text-2xs text-text-muted">
              Choose an alternate directory under <span class="font-mono">/mnt</span> or <span class="font-mono">/tmp</span>. Source legacy archives are never modified.
            </p>
            {#if validationError}
              <p role="alert" class="text-xs text-danger">{validationError}</p>
            {/if}
          </div>

          <label class="flex items-center gap-2 text-xs text-text cursor-pointer">
            <input
              type="checkbox"
              bind:checked={overwrite}
              disabled={restoring || integrityFailed}
              class="rounded border-border"
            />
            <span>Overwrite existing files if they already exist at this destination</span>
          </label>

          {#if errorMsg}
            <div role="alert" class="rounded-lg border border-danger/30 bg-danger/10 p-3 text-xs text-danger">
              {errorMsg}
            </div>
          {/if}

          <div class="flex items-center justify-end gap-2 pt-2 border-t border-border">
            {#if restoring}
              <button
                type="button"
                class="btn btn-secondary text-xs"
                disabled={cancelling}
                onclick={handleCancelRestore}
              >
                {cancelling ? 'Cancelling...' : 'Cancel Restore'}
              </button>
            {:else}
              <button
                type="button"
                class="btn btn-secondary text-xs"
                onclick={() => onClose?.()}
              >
                Cancel
              </button>
            {/if}
            <button
              type="submit"
              class="btn btn-primary text-xs inline-flex items-center gap-1.5"
              disabled={restoring || integrityFailed}
            >
              {#if restoring}
                <InlineSpinner size="xs" />
                <span>{scope.exportOnly ? 'Exporting...' : 'Restoring...'}</span>
              {:else}
                <span>{scope.actionLabel}</span>
              {/if}
            </button>
          </div>
        </form>
      {/if}
    </div>
  </div>
</div>
