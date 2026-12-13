<script>
  // Flash Drive Backup options for one Flash Drive item in the Job Editor
  // (#796): which part of the boot drive to back up, the opt-in logs folder,
  // and the safety exclusions the engine always applies, shown read-only next
  // to the editable exclusions. The list comes from GET /presets/flash so it
  // is the same list the engine enforces.
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { FLASH_SCOPE_CONFIG, FLASH_SCOPE_FULL, flashOptions, withFlashOptions } from '../lib/flash.js'
  import Switch from './Switch.svelte'

  /** @type {{ item: any, onchange: (item: any) => void }} */
  let { item, onchange } = $props()

  const uid = $props.id()
  let rules = $state([])
  let logsPattern = $state('logs')
  let loadFailed = $state(false)

  let opts = $derived(flashOptions(item))

  onMount(async () => {
    try {
      const preset = await api.getFlashPreset()
      rules = Array.isArray(preset?.safety_exclusions) ? preset.safety_exclusions : []
      if (typeof preset?.logs_pattern === 'string' && preset.logs_pattern) logsPattern = preset.logs_pattern
    } catch {
      loadFailed = true
    }
  })

  const LOGS_REASON = 'Excluded unless you include the logs folder'

  const SCOPES = [
    { id: FLASH_SCOPE_FULL, label: 'Whole flash drive', path: '/boot', hint: 'A bootable copy: Unraid OS files, boot loader and your configuration.' },
    { id: FLASH_SCOPE_CONFIG, label: 'Configuration only', path: '/boot/config', hint: 'Smaller, and restores onto any Unraid version.' },
  ]
</script>

<div class="space-y-3" data-flash-options>
  <fieldset>
    <legend class="text-xs font-medium text-text-muted mb-1.5">Flash Drive scope</legend>
    <div class="space-y-1.5">
      {#each SCOPES as scope (scope.id)}
        <label class="flex items-start gap-2 cursor-pointer text-sm text-text">
          <input
            type="radio"
            name="{uid}-scope"
            value={scope.id}
            checked={opts.scope === scope.id}
            onchange={() => onchange(withFlashOptions(item, { scope: scope.id }))}
            class="mt-1 accent-vault"
          />
          <span>
            {scope.label} <code class="font-mono text-xs text-text-muted">{scope.path}</code>
            <span class="block text-xs text-text-dim">{scope.hint}</span>
          </span>
        </label>
      {/each}
    </div>
  </fieldset>

  {#if opts.scope === FLASH_SCOPE_FULL}
    <div class="flex items-center justify-between gap-3">
      <span class="text-sm text-text" aria-hidden="true">Include the <code class="font-mono text-xs">logs</code> folder</span>
      <Switch
        checked={opts.includeLogs}
        label="Include the logs folder"
        onchange={(next) => onchange(withFlashOptions(item, { includeLogs: next }))}
      />
    </div>
  {/if}

  <div>
    <p id="{uid}-safety" class="text-xs font-medium text-text-muted mb-1.5">Always excluded for safety</p>
    {#if loadFailed}
      <p class="text-xs text-text-dim">Couldn't load the safety exclusions. They still apply to every Flash Drive Backup.</p>
    {:else}
      <ul aria-labelledby="{uid}-safety" class="flex flex-wrap gap-1.5">
        {#each rules as rule (rule.pattern)}
          <li class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-surface-4 text-xs text-text-muted" title={rule.reason}>
            <code class="font-mono">{rule.pattern}</code><span class="sr-only">{` – ${rule.reason}`}</span>
          </li>
        {/each}
        {#if rules.length > 0 && opts.scope === FLASH_SCOPE_FULL && !opts.includeLogs}
          <li class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md bg-surface-4 text-xs text-text-muted" title={LOGS_REASON}>
            <code class="font-mono">{logsPattern}</code><span class="sr-only">{` – ${LOGS_REASON}`}</span>
          </li>
        {/if}
      </ul>
    {/if}
  </div>
</div>
