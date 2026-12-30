<script>
  // The Proxmox Backup Server part of StorageForm (#1118).
  import InlineNotice from './InlineNotice.svelte'
  import PasswordInput from './PasswordInput.svelte'
  import PBSKeyfile from './PBSKeyfile.svelte'
  import Tooltip from './Tooltip.svelte'

  let {
    config = $bindable(),
    savedSecrets, // the SvelteSet of secret fields that hold a stored value
    // The host, port, datastore or fingerprint differs from the saved one, so
    // Vault does not send the saved secret there.
    serverChanged = false,
    requiredProps = () => ({}), // (input id) => ARIA props of a missing field
  } = $props()

  const uid = $props.id()
  const inputClass = 'w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted'
  const labelClass = 'block text-sm font-medium text-text-muted mb-1.5'
  const secretSaved = $derived(savedSecrets.has('token_secret'))
  const enterAgain = $derived(secretSaved && serverChanged && !config.token_secret)
</script>

<div class="grid grid-cols-1 sm:grid-cols-3 gap-3">
  <div class="sm:col-span-2">
    <label for="pbs_host" class={labelClass}>Host</label>
    <input id="pbs_host" {...requiredProps('pbs_host')} type="text" bind:value={config.host} placeholder="e.g. pbs.example.com" class={inputClass} />
  </div>
  <div>
    <label for="pbs_port" class={labelClass}>Port</label>
    <input id="pbs_port" type="number" min="1" max="65535" bind:value={config.port} placeholder="8007" class={inputClass} />
  </div>
</div>
<div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
  <div>
    <label for="pbs_datastore" class={labelClass}>Datastore</label>
    <input id="pbs_datastore" {...requiredProps('pbs_datastore')} type="text" bind:value={config.datastore} placeholder="e.g. backups" class={inputClass} />
  </div>
  <div>
    <div class={labelClass}>
      <label for="pbs_namespace">Namespace (optional)</label>
      <Tooltip label="Namespace" text="A namespace that already exists in the datastore, such as unraid/tower. Vault does not create namespaces. Leave it blank to use the root of the datastore." />
    </div>
    <input id="pbs_namespace" type="text" bind:value={config.namespace} placeholder="e.g. unraid" class={inputClass} />
  </div>
</div>
<div class="space-y-1.5">
  <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
    <div>
      <label for="pbs_token" class={labelClass}>API token ID</label>
      <input id="pbs_token" {...requiredProps('pbs_token')} type="text" bind:value={config.token_id} autocomplete="off" placeholder="vault@pbs!unraid" class="{inputClass} font-mono" />
    </div>
    <div>
      <label for="pbs_secret" class={labelClass}>API token secret</label>
      <PasswordInput id="pbs_secret" bind:value={config.token_secret}
        aria-describedby={secretSaved ? `${uid}-secret` : undefined}
        {...requiredProps('pbs_secret')}
        placeholder={secretSaved && !serverChanged && !config.token_secret ? 'Saved' : ''}
        toggleLabel="Show API token secret"
        class={inputClass} />
      {#if enterAgain}
        <InlineNotice id="{uid}-secret" class="mt-1">Enter the secret again. The server, datastore or fingerprint changed, and Vault does not send the saved secret there.</InlineNotice>
      {:else if secretSaved}
        <p id="{uid}-secret" class="text-xs text-text-dim mt-1">Saved. Leave blank to keep it.</p>
      {/if}
    </div>
  </div>
  <p class="text-xs text-text-dim">Create the token in Proxmox Backup Server. Give the token and its user the role <code>DatastorePowerUser</code> on the datastore or the namespace.</p>
</div>
<div>
  <div class={labelClass}>
    <label for="pbs_fingerprint">Certificate fingerprint (optional)</label>
    <Tooltip label="Certificate fingerprint" text="Needed when the server uses its own self-signed certificate, which is the default. Vault then accepts only the certificate with this SHA-256 fingerprint. Leave it blank if the certificate comes from a trusted authority." />
  </div>
  <input id="pbs_fingerprint" type="text" bind:value={config.fingerprint} autocomplete="off" spellcheck="false" aria-describedby="{uid}-fingerprint" placeholder="e.g. 0a:1b:2c:…" class="{inputClass} font-mono" />
  <p id="{uid}-fingerprint" class="text-xs text-text-dim mt-1">Copy it from the Dashboard of Proxmox Backup Server, under <strong>Show Fingerprint</strong>.</p>
</div>
<div>
  <label for="pbs_retention" class={labelClass}>Retention</label>
  <select id="pbs_retention" aria-describedby="{uid}-retention"
    bind:value={() => config.retention_mode || 'pbs', (mode) => { config.retention_mode = mode }} class={inputClass}>
    <option value="pbs">Managed by Proxmox Backup Server</option>
    <option value="vault">Managed by Vault</option>
  </select>
  <div id="{uid}-retention" class="mt-1">
    {#if config.retention_mode === 'vault'}
      <InlineNotice>After each Backup Run, Vault deletes the snapshots that the Retention Policy of the Job does not keep. It deletes only snapshots it has a Restore Point for, and leaves protected ones.</InlineNotice>
    {:else}
      <p class="text-xs text-text-dim">Set up a prune job in Proxmox Backup Server. Vault deletes no backups there, and removes a Restore Point from its list after its snapshot was pruned.</p>
    {/if}
  </div>
</div>
<PBSKeyfile bind:config {savedSecrets} />
