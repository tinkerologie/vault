<script>
  // The Google Drive part of StorageForm. The user signs in with a code at
  // Google, on any device, because Google does not redirect back to a server on
  // a home network (ADR 0022).
  import { onDestroy } from 'svelte'
  import { api } from '../lib/api.js'
  import { copyText } from '../lib/clipboard.js'
  import InlineNotice from './InlineNotice.svelte'
  import InlineSpinner from './InlineSpinner.svelte'
  import PasswordInput from './PasswordInput.svelte'
  import Tooltip from './Tooltip.svelte'

  let {
    config = $bindable(),
    savedSecrets, // the SvelteSet of secret fields that hold a stored value
    destinationId = undefined,
    configForServer, // () => config with the marker in place of kept secrets
    invalid = false,
    describedby = undefined,
  } = $props()

  const GUIDE = 'https://tinkerologie.github.io/vault/guides/storage-destinations/#use-your-own-google-client'
  const inputClass = 'w-full px-3 py-2 max-lg:min-h-11 bg-surface-3 border border-border rounded-lg text-sm text-text placeholder-text-muted'

  let builtIn = $state(true)
  api.gdriveStatus().then(
    (r) => { builtIn = r?.built_in_client !== false },
    () => {}, // Connect reports what is wrong
  )

  let signIn = $state(null) // what gdriveConnect returned, while waiting
  let starting = $state(false)
  let error = $state('')
  let copied = $state(false)
  let timer = null
  let attempt = 0 // a later sign-in, or leaving the form, ends the earlier one

  const connected = $derived(!!config.refresh_token || savedSecrets.has('refresh_token'))
  const ownClient = $derived(!!config.client_id || !!config.client_secret || savedSecrets.has('client_secret'))

  function stop() {
    attempt++
    clearTimeout(timer)
    signIn = null
    starting = false
  }
  onDestroy(stop)

  const payload = () => ({ id: destinationId, type: 'gdrive', config: JSON.stringify(configForServer()) })

  async function connect() {
    stop()
    const mine = attempt
    error = ''
    copied = false
    starting = true
    try {
      const body = payload()
      const started = await api.gdriveConnect(body)
      if (mine !== attempt) return
      signIn = started
      wait(mine, body, started.interval, Date.now() + started.expires_in * 1000)
    } catch (e) {
      if (mine === attempt) error = e?.message || 'Could not reach Google'
    } finally {
      if (mine === attempt) starting = false
    }
  }

  function wait(mine, body, seconds, deadline) {
    timer = setTimeout(async () => {
      let next = seconds
      try {
        const res = await api.gdrivePoll({ ...body, device_code: signIn.device_code })
        if (mine !== attempt) return
        if (res.status === 'connected') {
          config.refresh_token = res.refresh_token
          error = ''
          stop()
          return
        }
        if (res.status === 'denied') return fail('Access was denied at Google.')
        if (res.status === 'expired') return fail('The code has expired. Connect again to get a new one.')
        if (res.status === 'slow_down') next += 5
      } catch (e) {
        if (mine !== attempt) return
        // One lost request does not end the sign-in, but a refusal does.
        if (Date.now() > deadline || (e?.status >= 400 && e.status < 500)) return fail(e?.message || 'Could not reach Google')
        error = e?.message || 'Could not reach Google'
      }
      if (Date.now() > deadline) return fail('The code has expired. Connect again to get a new one.')
      wait(mine, body, next, deadline)
    }, seconds * 1000)
  }

  function fail(message) {
    stop()
    error = message
  }

  async function copyCode() {
    copied = await copyText(signIn.user_code).then((ok) => ok !== false, () => false)
  }

  // A sign-in and a saved secret belong to the client they were made with.
  function clientChanged() {
    stop()
    savedSecrets.delete('client_secret')
    savedSecrets.delete('refresh_token')
    config.refresh_token = ''
  }
</script>

<div class="space-y-3">
  <div role="status" class="text-sm empty:hidden">
    {#if signIn}
      <div class="rounded-lg border border-border bg-surface-3 p-4 space-y-3" data-testid="gdrive-code">
        <p class="text-text">Enter this code at Google to give Vault access to its own folder in your Drive:</p>
        <p class="text-2xl font-mono font-semibold tracking-widest text-text select-all">{signIn.user_code}</p>
        <div class="flex flex-wrap items-center gap-3">
          <!-- eslint-disable-next-line svelte/no-navigation-without-resolve -- Google's sign-in page -->
          <a href={signIn.verification_url} target="_blank" rel="noopener noreferrer" onclick={copyCode}
            class="inline-flex items-center px-4 py-2 max-lg:min-h-11 text-sm font-medium text-on-vault bg-vault hover:bg-vault-dark rounded-lg transition-colors">
            Copy code and open Google
          </a>
          <span class="inline-flex items-center gap-1.5 text-text-muted"><InlineSpinner size="sm" /> Waiting for Google…</span>
        </div>
        <p class="text-xs text-text-dim">{copied ? 'Code copied. ' : ''}You can also open {signIn.verification_url} on your phone.</p>
      </div>
    {:else if connected}
      <p class="text-success">Connected to Google Drive.</p>
    {/if}
  </div>
  {#if error}
    <InlineNotice role="alert">{error}</InlineNotice>
  {/if}
  <button id="gd_connect" type="button" onclick={signIn ? stop : connect} disabled={starting}
    aria-describedby={invalid ? describedby : undefined}
    class="inline-flex items-center gap-1.5 px-4 py-2 max-lg:min-h-11 text-sm font-medium rounded-lg border transition-colors disabled:opacity-50 disabled:cursor-not-allowed
      {signIn || connected ? 'border-border text-text-muted hover:text-text bg-surface-3 hover:bg-surface-4' : 'border-transparent text-on-vault bg-vault hover:bg-vault-dark'}">
    {#if starting}<InlineSpinner size="sm" /> Connecting…{:else if signIn}Cancel sign-in{:else if connected}Reconnect{:else}Connect Google Drive{/if}
  </button>
  <p class="text-xs text-text-dim">Vault sees only the files it creates, not the rest of your Drive.</p>
</div>

<div>
  <div class="block text-sm font-medium text-text-muted mb-1.5">
    <label for="gd_folder">Folder</label>
    <Tooltip label="Folder" text="Vault creates this folder in My Drive. Use a different one for each Vault server that shares the Google account. To recover on a new server, enter the same name." />
  </div>
  <input id="gd_folder" type="text" bind:value={config.base_path} placeholder="Vault" class={inputClass} />
</div>

<details class="group" open={!builtIn || ownClient}>
  <summary class="text-sm font-medium text-text-muted hover:text-text cursor-pointer select-none">
    {builtIn ? 'Advanced · Use your own Google OAuth client' : 'Your Google OAuth client'}
  </summary>
  <div class="space-y-3 mt-3">
    <p class="text-xs text-text-dim">
      {#if builtIn}Optional. Leave both fields empty to use Vault's client.{:else}To connect, create a Google client and enter its details here. You do this once, and it is free.{/if}
      Keep using the same client, because Google hides backups that were made with a different one.
      <!-- eslint-disable-next-line svelte/no-navigation-without-resolve -- the online guide -->
      <a href={GUIDE} target="_blank" rel="noopener noreferrer" class="text-vault-text underline">Show me how</a>
    </p>
    <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
      <div>
        <label for="gd_client" class="block text-sm font-medium text-text-muted mb-1.5">Client ID</label>
        <input id="gd_client" type="text" bind:value={config.client_id} oninput={clientChanged} autocomplete="off"
          placeholder="….apps.googleusercontent.com" class="{inputClass} font-mono" />
      </div>
      <div>
        <label for="gd_secret" class="block text-sm font-medium text-text-muted mb-1.5">Client secret</label>
        <PasswordInput id="gd_secret" bind:value={config.client_secret} oninput={stop}
          placeholder={savedSecrets.has('client_secret') && !config.client_secret ? 'Saved' : ''}
          aria-describedby={savedSecrets.has('client_secret') ? 'gd_secret-saved' : undefined}
          toggleLabel="Show client secret" class="{inputClass} font-mono" />
        {#if savedSecrets.has('client_secret')}
          <p id="gd_secret-saved" class="text-xs text-text-dim mt-1">Saved. Leave blank to keep it.</p>
        {/if}
      </div>
    </div>
  </div>
</details>
