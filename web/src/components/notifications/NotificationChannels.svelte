<script>
  // Settings → Notifications: the Notification Channels list (ADR 0015).
  // The built-in Unraid channel can be switched off but not deleted.
  import { onMount } from 'svelte'
  import Switch from '../Switch.svelte'
  import InlineSpinner from '../InlineSpinner.svelte'
  import SavedAutomatically from '../SavedAutomatically.svelte'
  import ConfirmDialog from '../ConfirmDialog.svelte'
  import ChannelEditor from './ChannelEditor.svelte'
  import { api } from '../../lib/api.js'
  import { formatDate } from '../../lib/utils.js'
  import { PROVIDER_FIELDS, blankChannel, editableChannel, deliveryStatus } from '../../lib/notificationChannels.js'

  /** @type {{ readOnly?: boolean, ontoast?: (message: string, type: string) => void }} */
  let { readOnly = false, ontoast = () => {}, ondirtychange = () => {} } = $props()

  let loading = $state(true)
  let loadError = $state('')
  let channels = $state(/** @type {any[]} */ ([]))
  let events = $state(/** @type {any[]} */ ([]))
  let providers = $state(/** @type {{ type: string, label: string }[]} */ ([]))
  let editing = $state(/** @type {any} */ (null))
  let editorKey = $state(0)
  let busy = $state(/** @type {Record<number, string>} */ ({}))
  let deleting = $state(/** @type {{ channel: any, jobs: { id: number, name: string }[] } | null} */ (null))
  let deleteBusy = $state(false)

  // Only providers the UI knows how to configure can be added here.
  let addable = $derived(
    providers
      .filter((p) => p.type !== 'unraid' && PROVIDER_FIELDS[p.type])
      .sort((a, b) => a.label.localeCompare(b.label)),
  )
  let addType = $state('')
  let chosenType = $derived(addable.some((p) => p.type === addType) ? addType : addable[0]?.type || '')
  const providerLabel = (type) => providers.find((p) => p.type === type)?.label || type

  async function load() {
    loadError = ''
    try {
      const [list, catalog] = await Promise.all([api.listNotificationChannels(), api.getNotificationEvents()])
      channels = list || []
      events = catalog?.events || []
      providers = catalog?.providers || []
    } catch (e) {
      loadError = e.message
    } finally {
      loading = false
    }
  }
  onMount(load)

  function replace(saved) {
    channels = channels.map((c) => (c.id === saved.id ? saved : c))
  }

  function openEditor(form) {
    editing = form
    editorKey++
  }

  function onsaved(saved) {
    const existed = channels.some((c) => c.id === saved.id)
    if (existed) replace(saved)
    else channels = [...channels, saved]
    editing = null
    ontoast(`${saved.name} saved`, 'success')
  }

  async function toggle(ch) {
    busy[ch.id] = 'toggle'
    try {
      replace(await api.updateNotificationChannel(ch.id, { enabled: !ch.enabled }))
    } catch (e) {
      ontoast(e.message, 'error')
    } finally {
      delete busy[ch.id]
    }
  }

  async function test(ch) {
    busy[ch.id] = 'test'
    try {
      await api.testNotificationChannel(ch.id)
      ontoast(`Test notification sent to ${ch.name}`, 'success')
    } catch (e) {
      ontoast(e.message, 'error')
    } finally {
      delete busy[ch.id]
      // The test recorded its outcome as the channel's delivery status.
      try { replace(await api.getNotificationChannel(ch.id)) } catch { /* keep the old row */ }
    }
  }

  async function askDelete(ch) {
    busy[ch.id] = 'delete'
    try {
      const full = await api.getNotificationChannel(ch.id)
      deleting = { channel: ch, jobs: full?.jobs || [] }
    } catch (e) {
      ontoast(e.message, 'error')
    } finally {
      delete busy[ch.id]
    }
  }

  async function confirmDelete() {
    if (!deleting) return
    deleteBusy = true
    const { channel } = deleting
    try {
      const res = await api.deleteNotificationChannel(channel.id)
      channels = channels.filter((c) => c.id !== channel.id)
      const reverted = res?.jobs_reverted || 0
      ontoast(reverted > 0
        ? `${channel.name} deleted. ${reverted} Job${reverted === 1 ? '' : 's'} now notify every enabled channel.`
        : `${channel.name} deleted`, 'success')
      deleting = null
    } catch (e) {
      ontoast(e.message, 'error')
    } finally {
      deleteBusy = false
    }
  }

  let deleteConsequences = $derived(deleting && deleting.jobs.length > 0
    ? [`${deleting.jobs.length} Job${deleting.jobs.length === 1 ? '' : 's'} select this channel: ${deleting.jobs.map((j) => j.name).join(', ')}. A Job left with no channel selected notifies every enabled channel.`]
    : [])
</script>

<div data-save-model="auto" class="bg-surface-2 border border-border rounded-xl overflow-hidden">
  <div class="px-5 py-4 border-b border-border flex flex-wrap items-start justify-between gap-3">
    <div>
      <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
        <h2 class="text-base font-semibold text-text">Notification Channels</h2>
        {#if !readOnly}<SavedAutomatically />{/if}
      </div>
      <p class="text-xs text-text-muted mt-0.5">Where Vault sends backup, restore and Anomaly alerts. Jobs use every enabled channel unless they pick their own.</p>
    </div>
    {#if !readOnly}
      {#if addable.length > 0}
        <div class="flex items-center gap-2">
          <select
            aria-label="Provider for the new channel"
            value={chosenType}
            onchange={(e) => { addType = e.currentTarget.value }}
            class="text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
          >
            {#each addable as p (p.type)}
              <option value={p.type}>{p.label}</option>
            {/each}
          </select>
          <button
            type="button"
            onclick={() => openEditor(blankChannel(chosenType, events))}
            class="px-3 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors whitespace-nowrap max-lg:min-h-11"
          >Add Channel</button>
        </div>
      {/if}
    {/if}
  </div>

  {#if loading}
    <div class="px-5 py-6 flex justify-center"><InlineSpinner /></div>
  {:else if loadError}
    <p role="alert" class="px-5 py-4 text-sm text-danger">Couldn’t load Notification Channels: {loadError}</p>
  {:else}
    <ul class="divide-y divide-border">
      {#each channels as ch (ch.id)}
        {@const status = deliveryStatus(ch, formatDate)}
        <li class="px-5 py-4 flex flex-wrap items-center gap-x-4 gap-y-2" data-testid="channel-{ch.id}">
          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-2">
              <p class="text-sm font-medium text-text">{ch.name}</p>
              <span class="text-xs px-2 py-0.5 rounded-full bg-surface-4 text-text-muted">{providerLabel(ch.type)}</span>
              {#if ch.builtin}<span class="text-xs px-2 py-0.5 rounded-full bg-surface-4 text-text-muted">Built in</span>{/if}
              {#if ch.credentials_locked}
                <span class="text-xs px-2.5 py-1 rounded-full bg-danger/10 text-danger font-medium whitespace-nowrap" title="This server’s vault.key can’t open the stored secret. Edit the channel and enter it again, or restore the original vault.key.">Credentials Locked</span>
              {/if}
              {#if ch.warnings?.includes('plaintext_lan')}
                {#if ch.type === 'email'}
                  <span class="text-xs px-2 py-0.5 rounded-full bg-warning/10 text-warning" title="This channel sends mail unencrypted on your local network.">Unencrypted SMTP</span>
                {:else}
                  <span class="text-xs px-2 py-0.5 rounded-full bg-warning/10 text-warning" title="This channel sends over plain HTTP on your local network.">Plain HTTP</span>
                {/if}
              {/if}
              {#if ch.job_count > 0}
                <span class="text-xs text-text-dim">{ch.job_count} Job{ch.job_count === 1 ? '' : 's'}</span>
              {/if}
            </div>
            <p class="mt-1 text-xs break-words {status.kind === 'error' ? 'text-danger' : 'text-text-muted'}">{status.text}</p>
          </div>
          <div class="flex items-center gap-2">
            {#if !readOnly}
              <button
                type="button"
                onclick={() => test(ch)}
                disabled={!!busy[ch.id] || ch.credentials_locked}
                class="px-3 py-1.5 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-1.5"
                aria-label="Send a test to {ch.name}"
              >
                {#if busy[ch.id] === 'test'}<InlineSpinner />{/if}
                Test
              </button>
              <button
                type="button"
                onclick={() => openEditor(editableChannel(ch))}
                disabled={!!busy[ch.id]}
                class="px-3 py-1.5 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50"
                aria-label="Edit {ch.name}"
              >Edit</button>
              {#if !ch.builtin}
                <button
                  type="button"
                  onclick={() => askDelete(ch)}
                  disabled={!!busy[ch.id]}
                  class="px-3 py-1.5 text-sm font-medium text-danger rounded-lg hover:bg-danger/10 transition-colors disabled:opacity-50"
                  aria-label="Delete {ch.name}"
                >Delete</button>
              {/if}
            {/if}
            <Switch
              size="md"
              checked={ch.enabled}
              onchange={() => toggle(ch)}
              disabled={readOnly || !!busy[ch.id]}
              label="Enable {ch.name}"
            />
          </div>
        </li>
      {/each}
    </ul>
  {/if}
</div>

{#key editorKey}
  {#if editing}
    <ChannelEditor
      form={editing}
      {events}
      providerLabel={providerLabel(editing.type)}
      {onsaved}
      onclose={() => (editing = null)}
      {ondirtychange}
    />
  {/if}
{/key}

<ConfirmDialog
  show={!!deleting}
  title="Delete {deleting?.channel.name ?? 'channel'}?"
  message="Vault stops sending alerts to this channel and forgets its settings."
  consequences={deleteConsequences}
  confirmLabel="Delete Channel"
  busy={deleteBusy}
  busyLabel="Deleting…"
  onconfirm={confirmDelete}
  oncancel={() => (deleting = null)}
/>
