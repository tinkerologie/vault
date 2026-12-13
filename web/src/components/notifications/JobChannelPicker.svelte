<script>
  // Job Editor: which Notification Channels this Job's alerts go to (ADR 0015).
  // No channel picked means every enabled channel.
  import { onMount } from 'svelte'
  import { api } from '../../lib/api.js'

  /** @type {{ selected?: number[] }} */
  let { selected = $bindable([]) } = $props()

  const uid = $props.id()
  let channels = $state(/** @type {any[]} */ ([]))
  let loadError = $state('')

  onMount(async () => {
    try {
      channels = (await api.listNotificationChannels()) || []
      // A channel deleted since the Job was saved would make the save fail,
      // so it leaves the selection here.
      const ids = selected || []
      const live = ids.filter((id) => channels.some((c) => c.id === id))
      if (live.length !== ids.length) selected = live
    } catch (e) {
      loadError = e.message
    }
  })

  function toggle(id, on) {
    const ids = selected || []
    selected = on ? [...ids, id] : ids.filter((x) => x !== id)
  }

  let known = $derived((selected || []).filter((id) => channels.some((c) => c.id === id)))
</script>

<fieldset class="mt-4" aria-describedby="{uid}-help">
  <legend class="block text-xs font-medium text-text-muted mb-1">Notification Channels</legend>
  <p id="{uid}-help" class="text-xs text-text-dim mb-2">
    {#if known.length === 0}
      None picked: alerts go to every enabled channel.
    {:else}
      Alerts go only to the {known.length === 1 ? 'channel' : `${known.length} channels`} picked below.
    {/if}
  </p>
  {#if loadError}
    <p role="alert" class="text-xs text-danger">Couldn’t load Notification Channels: {loadError}</p>
  {:else}
    {#each channels as ch (ch.id)}
      <label class="flex items-center gap-2 py-1 text-sm text-text cursor-pointer max-lg:min-h-11">
        <input
          type="checkbox"
          checked={(selected || []).includes(ch.id)}
          onchange={(e) => toggle(ch.id, e.currentTarget.checked)}
          class="w-4 h-4 accent-vault"
        />
        {ch.name}
        {#if !ch.enabled}<span class="text-xs text-text-dim">(off)</span>{/if}
      </label>
    {/each}
  {/if}
</fieldset>
