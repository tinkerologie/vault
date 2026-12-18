<script>
  // Job Editor: this Job's own Dead Man's Switch (#788). It has its own Save
  // because it is stored apart from the Job, so a new Job is saved first.
  import { onMount } from 'svelte'
  import Switch from '../Switch.svelte'
  import InlineSpinner from '../InlineSpinner.svelte'
  import PushTarget from './PushTarget.svelte'
  import PingStatus from './PingStatus.svelte'
  import { api } from '../../lib/api.js'
  import { pingResult } from '../../lib/deadMansSwitch.js'

  /** @type {{ jobId?: number | null, readOnly?: boolean }} */
  let { jobId = null, readOnly = false } = $props()

  const uid = $props.id()
  let loading = $state(false)
  let loadError = $state('')
  let saved = $state(/** @type {any} */ (null))
  let draft = $state({ enabled: true, mode: 'healthchecks', push_url: '', partial_healthy: false })
  let busy = $state('')
  let message = $state(/** @type {{ ok: boolean, text: string } | null} */ (null))

  function adopt(sw) {
    saved = sw
    draft = { enabled: sw.configured ? sw.enabled : true, mode: sw.mode, push_url: sw.push_url, partial_healthy: sw.partial_healthy }
  }

  onMount(async () => {
    if (!jobId) return
    loading = true
    try {
      adopt(await api.getJobDeadMansSwitch(jobId))
    } catch (e) {
      loadError = e.message
    } finally {
      loading = false
    }
  })

  async function save() {
    busy = 'save'
    message = null
    try {
      adopt(await api.updateJobDeadMansSwitch(jobId, { ...draft }))
      message = { ok: true, text: 'Dead Man’s Switch saved.' }
    } catch (e) {
      message = { ok: false, text: e.message }
    } finally {
      busy = ''
    }
  }

  async function remove() {
    busy = 'remove'
    message = null
    try {
      await api.deleteJobDeadMansSwitch(jobId)
      adopt({ configured: false, enabled: false, mode: 'healthchecks', push_url: '', partial_healthy: false })
      message = { ok: true, text: 'Dead Man’s Switch removed.' }
    } catch (e) {
      message = { ok: false, text: e.message }
    } finally {
      busy = ''
    }
  }

  async function test() {
    busy = 'test'
    message = null
    try {
      const r = await api.testJobDeadMansSwitch(jobId, { mode: draft.mode, push_url: draft.push_url })
      message = { ok: true, text: `Test ping delivered: ${pingResult(r)}` }
    } catch (e) {
      message = { ok: false, text: e.ping ? `${e.message} (${pingResult(e.ping)})` : e.message }
    } finally {
      busy = ''
    }
  }
</script>

<details class="group" data-testid="job-dms">
  <summary aria-describedby="{uid}-value" class="flex items-center gap-2 min-h-6 cursor-pointer text-sm font-medium text-text-muted hover:text-text">
    <svg aria-hidden="true" class="w-4 h-4 transition-transform group-open:rotate-90" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5l7 7-7 7" /></svg>
    Dead Man’s Switch
    <!-- The current value on the collapsed row (#886), as in Jobs.svelte. -->
    <span
      id="{uid}-value"
      aria-hidden="true"
      data-configured={saved?.configured ? '' : undefined}
      class="ml-auto shrink-0 text-xs px-2 py-0.5 rounded-full bg-surface-4 {saved?.configured ? 'font-semibold text-text' : 'font-medium text-text-muted'}"
    >{saved?.configured ? (saved.enabled ? 'On' : 'Off') : 'Not set'}</span>
  </summary>
  <div class="mt-3 pl-6 space-y-4">
    <p class="text-xs text-text-muted">Checks in with an external monitor after each Backup Run of this Job: healthy on success, fail on a Partial Backup or a failure once retries are used up. Cancelling a run after it starts sends nothing more, so Healthchecks.io alerts when its grace time runs out.</p>
    {#if !jobId}
      <p class="text-sm text-text-muted">Save the Job first, then add its Dead Man’s Switch here.</p>
    {:else if loading}
      <InlineSpinner />
    {:else if loadError}
      <p role="alert" class="text-sm text-danger">Couldn’t load this Job’s Dead Man’s Switch: {loadError}</p>
    {:else}
      {#if saved?.configured}<PingStatus sw={saved} />{/if}
      {#if saved?.credentials_locked}
        <p class="text-xs text-danger" role="status"><span class="font-medium">Credentials Locked:</span> enter the push URL again, or restore the original vault.key.</p>
      {/if}
      <div class="flex items-center gap-3">
        <Switch native bind:checked={draft.enabled} disabled={readOnly} aria-labelledby="{uid}-enabled" />
        <span id="{uid}-enabled" class="text-sm text-text">Enabled</span>
      </div>
      <PushTarget bind:mode={draft.mode} bind:pushUrl={draft.push_url} disabled={readOnly} />
      <div class="flex items-start gap-3">
        <Switch native bind:checked={draft.partial_healthy} disabled={readOnly} id="{uid}-partial-input" aria-describedby="{uid}-partial-help" />
        <div>
          <label for="{uid}-partial-input" class="text-sm text-text cursor-pointer">Treat Partial Backup as healthy</label>
          <p id="{uid}-partial-help" class="text-xs text-text-muted">Off: a Partial Backup reports a failure to the monitor.</p>
        </div>
      </div>
      {#if message}
        <p role={message.ok ? 'status' : 'alert'} class="text-sm {message.ok ? 'text-text' : 'text-danger'}">{message.text}</p>
      {/if}
      {#if !readOnly}
        <div class="flex flex-wrap gap-2">
          <button
            type="button"
            onclick={save}
            disabled={!!busy}
            class="px-3 py-1.5 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 flex items-center gap-1.5"
          >{#if busy === 'save'}<InlineSpinner />{/if}Save Dead Man’s Switch</button>
          <button
            type="button"
            onclick={test}
            disabled={!!busy || !draft.push_url || saved?.credentials_locked}
            class="px-3 py-1.5 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-1.5"
          >{#if busy === 'test'}<InlineSpinner />{/if}Send Test Ping</button>
          {#if saved?.configured}
            <button
              type="button"
              onclick={remove}
              disabled={!!busy}
              class="px-3 py-1.5 text-sm font-medium text-danger rounded-lg hover:bg-danger/10 transition-colors disabled:opacity-50"
            >Remove</button>
          {/if}
        </div>
      {/if}
    {/if}
  </div>
</details>
