<script>
  // Settings → Notifications: the Global Dead Man's Switch (#788). Vault
  // checks in with an external monitor on a fixed interval, so the monitor
  // alerts when the server or daemon goes quiet or backups go bad.
  import { onMount } from 'svelte'
  import Switch from '../Switch.svelte'
  import InlineSpinner from '../InlineSpinner.svelte'
  import PushTarget from './PushTarget.svelte'
  import PingStatus from './PingStatus.svelte'
  import { api } from '../../lib/api.js'
  import { INTERVAL_OPTIONS, pingResult } from '../../lib/deadMansSwitch.js'
  import { ICONS } from '../../lib/icons.js'

  // Settings binds draft and saved so an unsaved edit survives switching
  // tabs. onadopt tells it when the draft matches the server again, which is
  // its baseline for unsaved changes (#719).
  /** @type {{
   *   readOnly?: boolean,
   *   ontoast?: (message: string, type: string) => void,
   *   draft?: any,
   *   saved?: any,
   *   dirty?: boolean,
   *   onadopt?: () => void,
   * }} */
  let {
    readOnly = false,
    ontoast = () => {},
    draft = $bindable(null),
    saved = $bindable(null),
    dirty = false,
    onadopt = () => {},
  } = $props()

  const uid = $props.id()
  let loading = $state(true)
  let loadError = $state('')
  let saving = $state(false)
  let testing = $state(false)
  let testOutcome = $state(/** @type {{ ok: boolean, text: string } | null} */ (null))
  let error = $state('')

  function adopt(sw) {
    saved = sw
    draft = {
      enabled: sw.enabled, mode: sw.mode, push_url: sw.push_url, interval: sw.interval || '15m',
      treat_partial_unhealthy: sw.treat_partial_unhealthy, withhold_unhealthy: sw.withhold_unhealthy,
    }
    onadopt()
  }

  onMount(async () => {
    try {
      const sw = await api.getDeadMansSwitch()
      // Back on this tab with an edit in progress: refresh the status, keep the edit.
      if (draft) saved = sw
      else adopt(sw)
    } catch (e) {
      loadError = e.message
    } finally {
      loading = false
    }
  })

  async function save() {
    saving = true
    error = ''
    try {
      adopt(await api.updateDeadMansSwitch({ ...draft }))
      ontoast('Dead Man’s Switch saved', 'success')
    } catch (e) {
      error = e.message
    } finally {
      saving = false
    }
  }

  async function test() {
    testing = true
    testOutcome = null
    try {
      const r = await api.testDeadMansSwitch({ mode: draft.mode, push_url: draft.push_url })
      testOutcome = { ok: true, text: `Test ping delivered: ${pingResult(r)}` }
    } catch (e) {
      testOutcome = { ok: false, text: e.ping ? `${e.message} (${pingResult(e.ping)})` : e.message }
    } finally {
      testing = false
    }
  }
</script>

<section data-save-model="explicit" class="bg-surface-2 border border-border rounded-xl overflow-hidden" aria-labelledby="{uid}-heading">
  <div class="px-5 py-4 border-b border-border flex flex-wrap items-start justify-between gap-3">
    <div class="min-w-0">
      <h2 id="{uid}-heading" class="text-base font-semibold text-text">Global Dead Man’s Switch</h2>
      <p class="text-xs text-text-muted mt-0.5">Vault checks in with your monitor on a schedule. If check-ins stop, or report a backup problem, the monitor alerts you, even when this server is down.</p>
    </div>
    {#if saved}<PingStatus sw={saved} />{/if}
  </div>

  {#if loading}
    <div class="px-5 py-6 flex justify-center"><InlineSpinner /></div>
  {:else if loadError}
    <p role="alert" class="px-5 py-4 text-sm text-danger">Couldn’t load the Dead Man’s Switch: {loadError}</p>
  {:else if draft}
    <form class="px-5 py-4 space-y-4" onsubmit={(e) => { e.preventDefault(); save() }}>
      <div class="flex items-center gap-3">
        <Switch size="md" native bind:checked={draft.enabled} disabled={readOnly} aria-labelledby="{uid}-enabled" />
        <span id="{uid}-enabled" class="text-sm text-text">Check in with an external monitor</span>
      </div>
      {#if saved?.credentials_locked}
        <p class="text-xs text-danger" role="status"><span class="font-medium">Credentials Locked:</span> this server’s vault.key can’t open the stored push URL. Enter it again, or restore the original vault.key.</p>
      {/if}

      <PushTarget bind:mode={draft.mode} bind:pushUrl={draft.push_url} disabled={readOnly} />

      <div>
        <label for="{uid}-interval" class="block text-sm font-medium text-text mb-1.5">Check-in interval</label>
        <select
          id="{uid}-interval"
          bind:value={draft.interval}
          disabled={readOnly}
          class="w-full sm:w-auto text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
        >
          {#each INTERVAL_OPTIONS as o (o.value)}<option value={o.value}>{o.label}</option>{/each}
        </select>
        <p class="mt-1 text-xs text-text-muted">The first check-in follows about 30 seconds after Vault starts. Set your monitor’s period to match, with some grace.</p>
      </div>

      <fieldset class="space-y-3">
        <legend class="text-sm font-medium text-text mb-1">Health policy</legend>
        <div class="flex items-start gap-3">
          <Switch native bind:checked={draft.treat_partial_unhealthy} disabled={readOnly} id="{uid}-partial-input" aria-describedby="{uid}-partial-help" />
          <div>
            <label for="{uid}-partial-input" class="text-sm text-text cursor-pointer">Treat Partial Backups as unhealthy</label>
            <p id="{uid}-partial-help" class="text-xs text-text-muted">Off: only overdue Jobs, unacknowledged failures, unhealthy Destinations and critical Anomalies count.</p>
          </div>
        </div>
        <div class="flex items-start gap-3">
          <Switch native bind:checked={draft.withhold_unhealthy} disabled={readOnly} id="{uid}-withhold-input" aria-describedby="{uid}-withhold-help" />
          <div>
            <label for="{uid}-withhold-input" class="text-sm text-text cursor-pointer">Withhold ping instead of sending explicit fail</label>
            <p id="{uid}-withhold-help" class="text-xs text-text-muted">Your monitor alerts when its grace period runs out rather than at once. Generic URL always withholds.</p>
          </div>
        </div>
      </fieldset>

      {#if error}<p role="alert" class="text-sm text-danger">{error}</p>{/if}
      {#if testOutcome}
        <p role="status" class="text-sm {testOutcome.ok ? 'text-text' : 'text-danger'}">{testOutcome.text}</p>
      {/if}

      {#if !readOnly}
        <div class="flex flex-wrap items-center gap-2">
          <button
            type="submit"
            disabled={saving}
            aria-describedby={dirty ? 'unsaved-dead-mans' : undefined}
            class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 flex items-center gap-1.5"
          >{#if saving}<InlineSpinner />{/if}Save</button>
          <button
            type="button"
            onclick={test}
            disabled={testing || !draft.push_url || saved?.credentials_locked}
            class="px-4 py-2 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-1.5"
          >{#if testing}<InlineSpinner />{/if}Send Test Ping</button>
          <span id="unsaved-dead-mans" role="status" class="text-xs font-medium text-warning flex items-center gap-1.5">
            {#if dirty}
              <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/></svg>
              Unsaved changes
            {/if}
          </span>
        </div>
      {/if}
    </form>
  {/if}
</section>
