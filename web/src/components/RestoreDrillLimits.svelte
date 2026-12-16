<script>
  import { onDestroy } from 'svelte'
  import { api } from '../lib/api.js'
  import { onBeforeLeave } from '../lib/router.svelte.js'
  import { guardUnload } from '../lib/unsaved.js'
  import ConfirmDialog from './ConfirmDialog.svelte'
  import InlineSpinner from './InlineSpinner.svelte'

  // Limits for the throwaway database containers Restore Drills start
  // (#794). Each container also gets 1 CPU, 256 processes, no swap and no
  // network; only memory and time can be changed here.
  /** @type {{
   *   memoryMiB?: string,
   *   timeoutMinutes?: string,
   *   readOnly?: boolean,
   *   onsaved?: (settings: Record<string, string>) => void,
   *   ondirtychange?: ((dirty: boolean) => void) | null,
   * }} */
  let { memoryMiB = '1024', timeoutMinutes = '10', readOnly = false, onsaved = () => {}, ondirtychange = null } = $props()

  const MEMORY = { min: 256, max: 8192 }
  const TIMEOUT = { min: 2, max: 60 }

  const id = $props.id()
  // Editable copies of the stored values, reset when the stored ones change.
  let memory = $derived(String(memoryMiB ?? '1024'))
  let timeout = $derived(String(timeoutMinutes ?? '10'))
  let saving = $state(false)
  let error = $state('')
  let saved = $state('')

  function whole(v, { min, max }) {
    const s = String(v).trim()
    if (!/^\d+$/.test(s)) return null
    const n = Number(s)
    return n >= min && n <= max ? n : null
  }

  let memoryValue = $derived(whole(memory, MEMORY))
  let timeoutValue = $derived(whole(timeout, TIMEOUT))
  let dirty = $derived(String(memory) !== String(memoryMiB) || String(timeout) !== String(timeoutMinutes))
  let valid = $derived(memoryValue !== null && timeoutValue !== null)

  // Unsaved limits ask before the page is left or the tab closes (#855). When
  // embedded in a page that shares one guard across sections (#860), report
  // dirtiness to the parent instead of registering a competing leave guard.
  let answerLeave = $state(null)
  function confirmLeave() {
    if (readOnly || !dirty) return true
    return new Promise((resolve) => {
      answerLeave = (ok) => {
        answerLeave = null
        resolve(ok)
      }
    })
  }
  $effect(() => {
    if (ondirtychange) {
      ondirtychange(!readOnly && dirty)
      return
    }
    const stopUnload = guardUnload(() => !readOnly && dirty)
    const stopLeave = onBeforeLeave(confirmLeave)
    return () => { stopUnload(); stopLeave() }
  })
  onDestroy(() => {
    ondirtychange?.(false)
  })

  async function save() {
    if (!valid) return
    saving = true
    error = ''
    saved = ''
    try {
      const settings = await api.updateSettings({
        drill_container_memory_mib: String(memoryValue),
        drill_container_timeout_minutes: String(timeoutValue),
      })
      saved = 'Restore Drill limits saved'
      onsaved(settings)
    } catch (e) {
      error = e?.message || 'Could not save the Restore Drill limits'
    } finally {
      saving = false
    }
  }
</script>

<div class="space-y-3" data-restore-drill-limits>
  <p class="text-xs text-text-muted">
    Restore Drills replay PostgreSQL, MySQL, MariaDB, MongoDB, Redis and Valkey Database Dumps in a throwaway container with no network. Each container gets 1 CPU, 256 processes and no swap.
  </p>
  <div class="flex flex-wrap items-end gap-3">
    <label class="text-xs text-text-muted" for="{id}-memory">
      Memory per container (MiB)
      <input id="{id}-memory" type="number" inputmode="numeric" min={MEMORY.min} max={MEMORY.max} step="1"
        bind:value={memory} disabled={readOnly} aria-invalid={memoryValue === null} aria-describedby="{id}-memory-hint"
        class="mt-1 block w-32 px-2.5 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text tabular-nums max-lg:min-h-11" />
    </label>
    <label class="text-xs text-text-muted" for="{id}-timeout">
      Time per database (minutes)
      <input id="{id}-timeout" type="number" inputmode="numeric" min={TIMEOUT.min} max={TIMEOUT.max} step="1"
        bind:value={timeout} disabled={readOnly} aria-invalid={timeoutValue === null} aria-describedby="{id}-timeout-hint"
        class="mt-1 block w-32 px-2.5 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text tabular-nums max-lg:min-h-11" />
    </label>
    {#if !readOnly}
      <button type="button" onclick={save} disabled={saving || !dirty || !valid}
        class="px-3 py-2 max-lg:min-h-11 bg-vault text-on-vault text-sm rounded-lg hover:bg-vault-dark disabled:opacity-50 transition-colors flex items-center gap-2">
        {#if saving}<InlineSpinner />{/if}
        Save
      </button>
    {/if}
  </div>
  <p id="{id}-memory-hint" class="text-xs {memoryValue === null ? 'text-danger' : 'text-text-dim'}">Memory: {MEMORY.min} to {MEMORY.max} MiB. A database that runs out fails its drill with an out-of-memory note.</p>
  <p id="{id}-timeout-hint" class="text-xs {timeoutValue === null ? 'text-danger' : 'text-text-dim'}">Time: {TIMEOUT.min} to {TIMEOUT.max} minutes for each database, from start to the last check.</p>
  {#if error}<p class="text-xs text-danger" role="alert">{error}</p>{/if}
  {#if saved}<p class="text-xs text-success" role="status">{saved}</p>{/if}
</div>

<ConfirmDialog
  show={answerLeave !== null}
  title="Discard changes?"
  message="Unsaved Restore Drill limits will be lost."
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={() => answerLeave?.(true)}
  oncancel={() => answerLeave?.(false)}
/>
