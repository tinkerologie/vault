<script>
  // Create or edit one Notification Channel (ADR 0015). Secrets arrive masked;
  // leaving the marker keeps the stored value. "Send Test" sends the form as it
  // stands, before saving.
  import Modal from '../Modal.svelte'
  import Switch from '../Switch.svelte'
  import PasswordInput from '../PasswordInput.svelte'
  import InlineSpinner from '../InlineSpinner.svelte'
  import { api } from '../../lib/api.js'
  import { PROVIDER_FIELDS, SEVERITY_OPTIONS, channelPayload, missingField } from '../../lib/notificationChannels.js'

  /** @type {{ form: any, events: { key: string, label: string, group: string }[], providerLabel?: string, onsaved?: (ch: any) => void, onclose?: () => void }} */
  let { form, events, providerLabel = '', onsaved = () => {}, onclose = () => {} } = $props()

  const uid = $props.id()
  // The editor owns its copy; the caller passes a fresh one for each open.
  // svelte-ignore state_referenced_locally
  let draft = $state($state.snapshot(form))
  let saving = $state(false)
  let testing = $state(false)
  let error = $state('')
  let testResult = $state(/** @type {{ ok: boolean, text: string } | null} */ (null))

  let fields = $derived(PROVIDER_FIELDS[draft.type] || [])
  let missing = $derived(missingField(draft))
  let groups = $derived([...new Set(events.map((e) => e.group))])
  let title = $derived(draft.id == null ? `Add ${providerLabel || draft.type} Channel` : `Edit ${draft.name || 'Channel'}`)

  function toggleEvent(key, on) {
    draft.events = on ? [...draft.events, key] : draft.events.filter((k) => k !== key)
  }

  async function save() {
    if (missing) return
    saving = true
    error = ''
    try {
      const body = channelPayload(draft)
      const saved = draft.id == null
        ? await api.createNotificationChannel(body)
        : await api.updateNotificationChannel(draft.id, body)
      onsaved(saved)
    } catch (e) {
      error = e.message
    } finally {
      saving = false
    }
  }

  async function sendTest() {
    if (missing) return
    testing = true
    testResult = null
    try {
      await api.testNotificationDraft(channelPayload(draft))
      testResult = { ok: true, text: 'Test notification sent.' }
    } catch (e) {
      testResult = { ok: false, text: e.message }
    } finally {
      testing = false
    }
  }
</script>

<Modal show={true} {title} size="lg" {onclose}>
  <form class="space-y-5" onsubmit={(e) => { e.preventDefault(); save() }}>
    <div class="grid grid-cols-1 sm:grid-cols-[1fr_auto] gap-4 items-end">
      <div>
        <label for="{uid}-name" class="block text-sm font-medium text-text mb-1.5">Name</label>
        <input
          id="{uid}-name"
          type="text"
          maxlength="64"
          bind:value={draft.name}
          readonly={draft.builtin}
          required
          class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text read-only:opacity-70 max-lg:min-h-11"
        />
      </div>
      <div class="flex items-center gap-2 pb-2">
        <span id="{uid}-enabled" class="text-sm text-text">Enabled</span>
        <Switch size="md" native bind:checked={draft.enabled} aria-labelledby="{uid}-enabled" />
      </div>
    </div>

    {#each fields as f (f.key)}
      <div>
        <label for="{uid}-{f.key}" class="block text-sm font-medium text-text mb-1.5">{f.label}{#if f.required}<span class="text-text-muted"> (required)</span>{/if}</label>
        {#if f.kind === 'secret'}
          <PasswordInput
            id="{uid}-{f.key}"
            bind:value={draft.config[f.key]}
            placeholder={f.placeholder}
            toggleLabel="Show {f.label}"
            aria-describedby={f.help ? `${uid}-${f.key}-help` : undefined}
          />
        {:else if f.kind === 'select'}
          <select
            id="{uid}-{f.key}"
            bind:value={draft.config[f.key]}
            aria-describedby={f.warn && draft.config[f.key] === f.warn.value ? `${uid}-${f.key}-warn` : undefined}
            class="w-full sm:w-auto text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
          >
            {#each f.options || [] as o (o.value)}
              <option value={o.value}>{o.label}</option>
            {/each}
          </select>
        {:else}
          <input
            id="{uid}-{f.key}"
            type={f.kind === 'url' ? 'url' : 'text'}
            inputmode={f.inputmode}
            bind:value={draft.config[f.key]}
            placeholder={f.placeholder}
            aria-describedby={f.help ? `${uid}-${f.key}-help` : undefined}
            class="w-full text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text placeholder:text-text-muted max-lg:min-h-11"
          />
        {/if}
        {#if f.help}<p id="{uid}-{f.key}-help" class="mt-1 text-xs text-text-muted">{f.help}</p>{/if}
        {#if f.warn && draft.config[f.key] === f.warn.value}
          <p id="{uid}-{f.key}-warn" role="note" class="mt-1.5 text-xs text-warning"><span class="font-semibold">Warning:</span> {f.warn.text}</p>
        {/if}
      </div>
    {/each}

    <fieldset>
      <legend class="text-sm font-medium text-text mb-1">Events</legend>
      <p class="text-xs text-text-muted mb-2">Backup alerts also follow each Job’s Notify On setting.</p>
      <div class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-3">
        {#each groups as g (g)}
          <div>
            <p class="text-xs font-semibold uppercase tracking-wide text-text-dim mb-1">{g}</p>
            {#each events.filter((e) => e.group === g) as ev (ev.key)}
              <label class="flex items-center gap-2 py-1 text-sm text-text cursor-pointer">
                <input
                  type="checkbox"
                  checked={draft.events.includes(ev.key)}
                  onchange={(e) => toggleEvent(ev.key, e.currentTarget.checked)}
                  class="w-4 h-4 accent-vault"
                />
                {ev.label}
              </label>
            {/each}
          </div>
        {/each}
      </div>
    </fieldset>

    {#if draft.events.includes('anomaly')}
      <div>
        <label for="{uid}-severity" class="block text-sm font-medium text-text mb-1.5">Anomaly alerts on this channel</label>
        <select
          id="{uid}-severity"
          bind:value={draft.min_anomaly_severity}
          class="w-full sm:w-auto text-sm px-3 py-2 bg-surface-3 border border-border rounded-lg text-text max-lg:min-h-11"
        >
          {#each SEVERITY_OPTIONS as o (o.value)}
            <option value={o.value}>{o.label}</option>
          {/each}
        </select>
      </div>
    {/if}

    {#if testResult}
      <p role="status" class="text-sm {testResult.ok ? 'text-success' : 'text-danger'}">{testResult.text}</p>
    {/if}
    {#if error}
      <p role="alert" class="text-sm text-danger">{error}</p>
    {/if}

    <div class="flex flex-wrap items-center justify-end gap-3 pt-2">
      {#if missing}<p class="mr-auto text-xs text-text-muted">Enter {missing} to continue.</p>{/if}
      <button
        type="button"
        onclick={sendTest}
        disabled={testing || saving || !!missing}
        class="px-3 py-2 text-sm font-medium text-text-muted bg-surface-3 border border-border rounded-lg hover:bg-surface-4 transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-1.5"
      >
        {#if testing}<InlineSpinner />{/if}
        Send Test
      </button>
      <button
        type="button"
        onclick={onclose}
        class="px-3 py-2 text-sm font-medium text-text-muted rounded-lg hover:bg-surface-3 transition-colors"
      >Cancel</button>
      <button
        type="submit"
        disabled={saving || !!missing}
        class="px-4 py-2 text-sm font-semibold text-on-vault bg-vault rounded-lg hover:bg-vault-dark transition-colors disabled:opacity-50 disabled:cursor-not-allowed flex items-center gap-2"
      >
        {#if saving}<InlineSpinner />{/if}
        Save Channel
      </button>
    </div>
  </form>
</Modal>
