<script>
  import { api } from '../lib/api.js'
  import { isRemoteKeyClient } from '../lib/auth.svelte.js'
  import { formatDate, relTime } from '../lib/utils.js'
  import { ICONS } from '../lib/icons.js'
  import Modal from './Modal.svelte'
  import InlineSpinner from './InlineSpinner.svelte'

  // Disaster Recovery Kit export (#784). The kit itself never holds a secret;
  // vault.key goes in only when ticked, and the daemon allows that only from
  // its own host, so a remote API-key session sees the option disabled.
  /** @type {{
   *   remote?: boolean,
   *   exportedAt?: string,
   *   onexported?: (result: { includedServerKey: boolean }) => void,
   * }} */
  let { remote = isRemoteKeyClient(), exportedAt = '', onexported = () => {} } = $props()

  const id = $props.id()
  let open = $state(false)
  let includeKey = $state(false)
  let exporting = $state(false)
  let error = $state('')
  let done = $state('')

  function show() {
    includeKey = false
    error = ''
    open = true
  }

  function close() {
    if (!exporting) open = false
  }

  async function exportKit() {
    exporting = true
    error = ''
    const withKey = includeKey && !remote
    try {
      const { blob, filename } = await api.exportRecoveryKit(withKey)
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = filename
      a.click()
      // Revoked later: some browsers start the download after click() returns.
      setTimeout(() => URL.revokeObjectURL(url), 1000)
      done = withKey
        ? `Disaster Recovery Kit downloaded with vault.key (${filename}). Store it somewhere only you can reach, not on this server.`
        : `Disaster Recovery Kit downloaded (${filename}). Store it somewhere other than this server.`
      exporting = false
      open = false
      onexported({ includedServerKey: withKey })
    } catch (e) {
      error = e?.message || 'Could not export the kit'
      exporting = false
    }
  }
</script>

<section id="dr-kit" class="bg-surface-2 border border-border rounded-xl p-4 mb-6 flex flex-col sm:flex-row sm:items-center gap-3" aria-labelledby="{id}-heading">
  <div class="flex-1 min-w-0">
    <h2 id="{id}-heading" class="text-sm font-medium text-text">Disaster Recovery Kit</h2>
    <p class="text-xs text-text-muted">
      An offline ZIP with a printable recovery guide, your Destination details, Job inventory and recovery commands. Keep it off this server.
    </p>
    <p class="text-xs text-text-dim mt-1">
      {#if exportedAt}
        Last exported <time datetime={exportedAt} title={formatDate(exportedAt)}>{relTime(exportedAt)}</time>.
      {:else}
        No kit exported yet.
      {/if}
    </p>
    <p class="text-xs text-success mt-1" role="status">{done}</p>
  </div>
  <button type="button" onclick={show} class="btn btn-secondary shrink-0 flex items-center justify-center gap-2">
    <svg aria-hidden="true" class="w-4 h-4" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.download} /></svg>
    Export Disaster Recovery Kit
  </button>
</section>

<Modal show={open} title="Export Disaster Recovery Kit" size="md" onclose={close}>
  <div class="space-y-4" aria-busy={exporting ? 'true' : undefined}>
    <p class="text-sm text-text-muted">
      The kit holds a printable recovery guide (<code>recovery-guide.html</code>), a machine-readable manifest with
      <code>vault recover</code> templates, and a plain-text README. It never includes storage passwords, S3 secret keys,
      API keys or your Backup Passphrase: keep those in your password manager.
    </p>

    <div class="rounded-lg border border-border p-3">
      <label class="flex items-start gap-3 {remote ? 'opacity-60' : 'cursor-pointer'}">
        <input
          type="checkbox"
          bind:checked={includeKey}
          disabled={remote || exporting}
          aria-describedby={remote ? `${id}-remote` : `${id}-key-help`}
          class="mt-0.5 h-4 w-4 shrink-0"
        />
        <span class="text-sm font-medium text-text">Include vault.key</span>
      </label>
      <p id="{id}-key-help" class="text-xs text-text-muted mt-0.5 pl-7">
        Adds your Server Key and a SECURITY-WARNING.txt, and counts as your saved copy of vault.key.
      </p>
      {#if remote}
        <p id="{id}-remote" class="text-xs text-text-muted mt-2">
          vault.key can be exported only from the Unraid server (the Unraid web UI or an SSH tunnel), not over an API key.
        </p>
      {:else if includeKey}
        <p class="text-xs text-warning mt-2">
          <strong>Anyone with this ZIP</strong> and access to your backup storage can open your deduplicated backups. Keep it encrypted or offline.
        </p>
      {/if}
    </div>

    {#if error}
      <p class="text-sm text-danger" role="alert">Couldn't export the kit: {error}</p>
    {/if}

    <div class="flex justify-end gap-2 pt-2">
      <button type="button" class="btn btn-secondary" onclick={close} disabled={exporting}>Cancel</button>
      <button type="button" class="btn btn-primary flex items-center gap-2" onclick={exportKit} disabled={exporting} data-autofocus>
        {#if exporting}<InlineSpinner />{/if}
        Export kit
      </button>
    </div>
  </div>
</Modal>
