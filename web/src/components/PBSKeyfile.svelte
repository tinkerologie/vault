<script>
  // The PBS keyfile of a destination: import, passphrase and removal (#1126).
  import { readKeyfile } from '../lib/keyfile.js'
  import InlineNotice from './InlineNotice.svelte'
  import PasswordInput from './PasswordInput.svelte'

  let {
    config = $bindable(),
    savedSecrets, // the SvelteSet of secret fields that hold a stored value
  } = $props()

  const uid = $props.id()
  const KEY = 'encryption_key'
  const PASSPHRASE = 'encryption_key_passphrase'
  const MAX_BYTES = 16 * 1024 // the daemon takes no larger one

  let picker = $state()
  let problem = $state('')
  const imported = $derived(config[KEY] ? readKeyfile(config[KEY]) : null)
  const saved = $derived(!imported && savedSecrets.has(KEY))
  const fingerprint = $derived(imported ? imported.fingerprint : config.encryption_key_fingerprint)
  const asksPassphrase = $derived(imported ? imported.passphrase : saved && savedSecrets.has(PASSPHRASE))

  // The saved passphrase belongs to the saved keyfile, so both go.
  function replace(text) {
    savedSecrets.delete(KEY)
    savedSecrets.delete(PASSPHRASE)
    config[KEY] = text
    config[PASSPHRASE] = ''
  }

  async function pick(event) {
    const input = event.currentTarget
    const file = input.files?.[0]
    if (!file) return
    const text = file.size <= MAX_BYTES ? await file.text() : ''
    input.value = '' // the same file can be picked again
    if (!readKeyfile(text)) {
      problem = `${file.name} is not a PBS keyfile. Pick the file that proxmox-backup-client key create made.`
      return
    }
    problem = ''
    replace(text)
  }

  function remove() {
    problem = ''
    replace('')
    picker?.focus()
  }
</script>

<fieldset class="space-y-2" aria-describedby="{uid}-about">
  <legend class="block text-sm font-medium text-text-muted mb-1.5">Encryption keyfile (optional)</legend>
  <p id="{uid}-about" class="text-xs text-text-dim">With a PBS keyfile, Vault encrypts everything it stores here before it leaves this server. The Backup Passphrase is not used on Proxmox Backup Server. Jobs with encryption need the keyfile.</p>
  {#if imported || saved}
    <p class="text-sm text-text" role="status">{imported ? 'Keyfile ready to save.' : 'Keyfile saved.'}</p>
    {#if fingerprint}
      <p class="text-xs text-text-muted">Key fingerprint: <span class="font-mono break-all" data-testid="keyfile-fingerprint">{fingerprint}</span></p>
    {/if}
  {/if}
  <div class="flex flex-wrap gap-2">
    <input bind:this={picker} id="{uid}-file" type="file" accept=".json,.key,.txt,application/json" onchange={pick} class="peer sr-only"
      aria-invalid={problem ? 'true' : undefined} aria-describedby={problem ? `${uid}-problem` : undefined} />
    <label for="{uid}-file" class="inline-flex items-center px-4 py-2 max-lg:min-h-11 text-sm font-medium rounded-lg border border-border text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 transition-colors cursor-pointer peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-vault">
      {imported || saved ? 'Replace keyfile' : 'Import keyfile'}
    </label>
    {#if imported || saved}
      <button type="button" onclick={remove} class="inline-flex items-center px-4 py-2 max-lg:min-h-11 text-sm font-medium rounded-lg border border-border text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4 transition-colors">Remove keyfile</button>
    {/if}
  </div>
  {#if problem}
    <p id="{uid}-problem" role="alert" class="text-xs text-danger">{problem}</p>
  {/if}
  {#if asksPassphrase}
    <div>
      <label for="{uid}-passphrase" class="block text-sm font-medium text-text-muted mb-1.5">Keyfile passphrase</label>
      <PasswordInput id="{uid}-passphrase" bind:value={config[PASSPHRASE]}
        placeholder={saved && !config[PASSPHRASE] ? 'Saved' : ''}
        aria-describedby={saved ? `${uid}-saved` : undefined}
        toggleLabel="Show keyfile passphrase"
        class="w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted" />
      {#if saved}
        <p id="{uid}-saved" class="text-xs text-text-dim mt-1">Saved. Leave blank to keep it.</p>
      {/if}
    </div>
  {/if}
  {#if imported || saved}
    <InlineNotice>Keep a copy of the keyfile and its passphrase outside this server. Without them, nobody can restore these backups. The Disaster Recovery Kit does not contain them.</InlineNotice>
  {/if}
</fieldset>
