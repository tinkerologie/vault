<script>
  // Protocol mode and push URL for a Dead Man's Switch (#788). Pasting a URL
  // suggests a mode; the operator keeps the final say. A saved URL arrives
  // masked and is kept by the server unless a new one is typed.
  import PasswordInput from '../PasswordInput.svelte'
  import { MODE_OPTIONS, detectMode } from '../../lib/deadMansSwitch.js'

  /** @type {{ mode?: string, pushUrl?: string, disabled?: boolean }} */
  let { mode = $bindable('healthchecks'), pushUrl = $bindable(''), disabled = false } = $props()

  const uid = $props.id()
  let hint = $state('')

  function suggest(raw) {
    const detected = detectMode(raw)
    if (!detected) {
      hint = ''
      return
    }
    const label = MODE_OPTIONS.find((o) => o.value === detected)?.label
    if (detected !== mode) {
      mode = detected
      hint = `Looks like ${label}, so the mode is now ${label}. Change it if that’s wrong.`
    } else {
      hint = `Looks like ${label}.`
    }
  }

  let modeHelp = $derived(MODE_OPTIONS.find((o) => o.value === mode)?.help ?? '')
  let plaintext = $derived(/^http:\/\//i.test(pushUrl || ''))
</script>

<div class="grid grid-cols-1 sm:grid-cols-[minmax(0,12rem)_1fr] gap-4">
  <div>
    <label for="{uid}-mode" class="block text-sm font-medium text-text mb-1.5">Monitor</label>
    <select
      id="{uid}-mode"
      bind:value={mode}
      {disabled}
      aria-describedby="{uid}-mode-help"
      class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
    >
      {#each MODE_OPTIONS as o (o.value)}
        <option value={o.value}>{o.label}</option>
      {/each}
    </select>
  </div>
  <div class="min-w-0">
    <label for="{uid}-url" class="block text-sm font-medium text-text mb-1.5">Push URL</label>
    <PasswordInput
      id="{uid}-url"
      bind:value={pushUrl}
      {disabled}
      toggleLabel="Show push URL"
      placeholder="https://hc-ping.com/…"
      aria-describedby="{uid}-url-help"
      oninput={(e) => suggest(e.currentTarget.value)}
      class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted"
    />
  </div>
</div>
<p id="{uid}-mode-help" class="mt-1 text-xs text-text-muted">{modeHelp}</p>
<p id="{uid}-url-help" class="mt-1 text-xs text-text-muted">The URL holds the monitor’s token, so it’s stored encrypted and never shown again.</p>
{#if hint}<p class="mt-1 text-xs text-text" role="status">{hint}</p>{/if}
{#if plaintext}
  <p class="mt-1 text-xs text-warning">Plain HTTP is allowed only to a private LAN address, and the token crosses your network unencrypted.</p>
{/if}
