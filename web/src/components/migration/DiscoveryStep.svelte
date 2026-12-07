<script>
  import { ICONS } from '../../lib/icons.js'
  import FileBrowser from '../FileBrowser.svelte'
  import PathBrowser from '../PathBrowser.svelte'

  const CUSTOM_VALUE = '__custom__'

  const KNOWN_CONFIG_PRESETS = [
    { path: '/boot/config/plugins/appdata.backup/config.json', label: 'AppData Backup (default)' },
    { path: '/boot/config/plugins/appdata.backup.beta/config.json', label: 'AppData Backup Beta' },
  ]

  const KNOWN_FOLDER_PRESETS = [
    { path: '/mnt/user/appdatabackups', label: 'AppData Backups (/mnt/user/appdatabackups)' },
    { path: '/mnt/user/backups/appdata', label: 'Backups AppData (/mnt/user/backups/appdata)' },
  ]

  let {
    detectResult = null,
    sessions = [],
    busy = false,
    onDiscoverAuto,
    onDiscoverManual,
    onResumeSession,
    onConvertSession = null,
  } = $props()

  let configPath = $state('')
  let sourcePath = $state('')
  let configCustomMode = $state(false)
  let folderCustomMode = $state(false)
  let validationError = $state('')
  let customToggleOverride = $state(null)
  let dismissedBanner = $state(false)
  let selectedUnfinishedId = $state(null)
  let showPastMigrations = $state(false)

  let hasDetectedSources = $derived(
    Boolean(detectResult?.detected && detectResult?.sources?.length > 0),
  )

  let showCustomLocation = $derived(
    customToggleOverride !== null ? customToggleOverride : !detectResult?.detected,
  )

  let unfinishedSessions = $derived((sessions || []).filter((s) => s.status !== 'completed'))
  let completedSessions = $derived((sessions || []).filter((s) => s.status === 'completed'))

  let bannerSession = $derived(
    unfinishedSessions.find((s) => s.id === selectedUnfinishedId) || unfinishedSessions[0] || null,
  )

  let configPresets = $derived.by(() => {
    const items = []
    for (const src of detectResult?.sources || []) {
      if (src.config_path && !items.some((item) => item.path === src.config_path)) {
        items.push({
          path: src.config_path,
          label: `${src.source_kind} (detected) — ${src.config_path}`,
        })
      }
    }
    for (const preset of KNOWN_CONFIG_PRESETS) {
      if (!items.some((item) => item.path === preset.path)) {
        items.push(preset)
      }
    }
    return items
  })

  let folderPresets = $derived.by(() => {
    const items = []
    for (const src of detectResult?.sources || []) {
      for (const sched of src.schedules || []) {
        if (sched.source_root && !items.some((item) => item.path === sched.source_root)) {
          items.push({
            path: sched.source_root,
            label: `${sched.label || sched.schedule_key} (detected) — ${sched.source_root}`,
          })
        }
      }
    }
    for (const preset of KNOWN_FOLDER_PRESETS) {
      if (!items.some((item) => item.path === preset.path)) {
        items.push(preset)
      }
    }
    return items
  })

  let configPresetValue = $derived.by(() => {
    if (configCustomMode) return CUSTOM_VALUE
    const trimmed = configPath.trim()
    if (!trimmed) return ''
    return configPresets.some((p) => p.path === trimmed) ? trimmed : CUSTOM_VALUE
  })

  let folderPresetValue = $derived.by(() => {
    if (folderCustomMode) return CUSTOM_VALUE
    const trimmed = sourcePath.trim()
    if (!trimmed) return ''
    return folderPresets.some((p) => p.path === trimmed) ? trimmed : CUSTOM_VALUE
  })

  function handleConfigPresetChange(e) {
    const val = e.currentTarget.value
    validationError = ''
    if (val === CUSTOM_VALUE) {
      configCustomMode = true
      return
    }
    configCustomMode = false
    configPath = val
  }

  function handleFolderPresetChange(e) {
    const val = e.currentTarget.value
    validationError = ''
    if (val === CUSTOM_VALUE) {
      folderCustomMode = true
      return
    }
    folderCustomMode = false
    sourcePath = val
  }

  function handleConfigPathSelected(path) {
    validationError = ''
    configCustomMode = Boolean(path) && !configPresets.some((p) => p.path === path)
  }

  function handleFolderPathSelected(path) {
    validationError = ''
    folderCustomMode = Boolean(path) && !folderPresets.some((p) => p.path === path)
  }

  function submitManual(e) {
    e.preventDefault()
    validationError = ''
    const cfg = configPath.trim()
    const src = sourcePath.trim()
    if (!cfg && !src) {
      validationError = 'Select a config.json file, a backup folder, or both.'
      return
    }
    onDiscoverManual?.({ config_path: cfg, source_path: src })
  }

  function needsVaultJobConversion(sess) {
    return Boolean(sess?.has_imported_history && !sess?.has_linked_vault_job)
  }

  function formatStatus(status) {
    switch (status) {
      case 'discovered': return 'Ready'
      case 'needs_attention': return 'Needs attention'
      case 'needs_review': return 'In progress'
      case 'ready_for_backup': return 'In progress'
      case 'source_unavailable': return 'Source unavailable'
      case 'completed': return 'Completed'
      case 'cancelled': return 'Cancelled'
      default: return status || 'Unknown'
    }
  }
</script>

<div class="space-y-6">
  <!-- Compact Resume Banner (unfinished sessions only) -->
  {#if bannerSession && !dismissedBanner}
    <section
      class="bg-vault/10 border border-vault/30 rounded-xl px-4 py-3 flex flex-wrap items-center justify-between gap-3"
      aria-label="Unfinished migration session"
    >
      <div class="flex flex-wrap items-center gap-2.5 min-w-0">
        <svg aria-hidden="true" class="w-4 h-4 text-vault shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.clock}/>
        </svg>
        <div class="min-w-0 text-sm">
          <span class="font-semibold text-text">Unfinished Migration Session #{bannerSession.id}</span>
          <span class="ml-2 text-xs px-2 py-0.5 rounded-full {bannerSession.needs_attention ? 'bg-warning/10 text-warning border border-warning/30' : 'bg-surface-3 text-text-muted border border-border'}">
            {formatStatus(bannerSession.status)}
          </span>
          <span class="block sm:inline sm:ml-2 text-xs text-text-muted">
            {bannerSession.summary?.schedule_count || 0} schedule(s) · {bannerSession.summary?.set_count || 0} backup set(s)
          </span>
        </div>
        {#if unfinishedSessions.length > 1}
          <select
            aria-label="Select unfinished migration session"
            value={bannerSession.id}
            onchange={(e) => { selectedUnfinishedId = Number(e.currentTarget.value) }}
            disabled={busy}
            class="px-2 py-1 rounded-lg bg-surface border border-border text-xs text-text focus:outline-none focus:ring-2 focus:ring-vault/50"
          >
            {#each unfinishedSessions as sess (sess.id)}
              <option value={sess.id}>Session #{sess.id} ({formatStatus(sess.status)})</option>
            {/each}
          </select>
        {/if}
      </div>

      <div class="flex items-center gap-2 shrink-0">
        {#if onConvertSession && needsVaultJobConversion(bannerSession)}
          <button
            type="button"
            class="btn btn-primary"
            disabled={busy}
            onclick={() => onConvertSession?.(bannerSession.id)}
          >
            Convert to Vault Job
          </button>
        {/if}
        <button
          type="button"
          class="btn btn-secondary"
          disabled={busy}
          onclick={() => onResumeSession?.(bannerSession.id)}
        >
          Resume
        </button>
        <button
          type="button"
          class="px-3 py-1.5 text-sm text-text-muted hover:text-text rounded-lg transition-colors"
          disabled={busy}
          onclick={() => { dismissedBanner = true }}
        >
          Start Fresh
        </button>
      </div>
    </section>
  {/if}

  <!-- Auto-detected Source (Primary) -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="auto-discovery-heading">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="space-y-1">
        <h2 id="auto-discovery-heading" class="text-base font-semibold text-text">
          {hasDetectedSources ? 'Detected AppData Backup Plugin' : 'AppData Backup Detection'}
        </h2>
        <p class="text-sm text-text-muted">
          Vault inspects your AppData Backup configuration and backup archives in read-only mode without modifying plugin files.
        </p>
      </div>
      {#if detectResult?.detected}
        <button
          type="button"
          class="btn btn-primary shrink-0"
          disabled={busy}
          onclick={() => onDiscoverAuto?.()}
        >
          {busy ? 'Scanning...' : 'Scan'}
        </button>
      {/if}
    </div>

    {#if hasDetectedSources}
      <div class="mt-4 space-y-3">
        {#each detectResult.sources as src (src.config_path)}
          <div class="bg-surface-3/60 border border-border rounded-lg p-3.5 text-sm">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="font-medium text-text">{src.source_kind}</div>
              <span class="px-2 py-0.5 rounded-full text-xs font-medium {src.readable ? 'bg-success/10 text-success border border-success/30' : 'bg-danger/10 text-danger border border-danger/30'}">
                {src.readable ? 'Configuration readable' : 'Configuration unreadable'}
              </span>
            </div>
            <p class="text-xs text-text-muted font-mono mt-1 break-all">{src.config_path}</p>
            {#if src.schedules?.length > 0}
              <ul class="mt-2 space-y-1 text-xs text-text-muted">
                {#each src.schedules as sched (sched.schedule_key)}
                  <li class="flex flex-wrap items-center gap-2">
                    <span class="font-medium text-text">{sched.label || sched.schedule_key}:</span>
                    <span class="font-mono break-all">{sched.source_root || 'No destination configured'}</span>
                    {#if sched.source_root}
                      <span class="px-1.5 py-0.5 rounded text-xs {sched.accessible ? 'bg-success/10 text-success' : 'bg-warning/10 text-warning'}">
                        {sched.accessible ? 'Accessible' : 'Unavailable'}
                      </span>
                    {/if}
                  </li>
                {/each}
              </ul>
            {/if}
            {#if src.warnings?.length > 0}
              <ul class="mt-2 space-y-1">
                {#each src.warnings as w, idx (idx)}
                  <li class="text-xs text-warning flex items-start gap-1.5">
                    <svg aria-hidden="true" class="w-3.5 h-3.5 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                    <span>{w.message}</span>
                  </li>
                {/each}
              </ul>
            {/if}
          </div>
        {/each}
      </div>
    {:else}
      <div class="mt-4 bg-surface-3/50 border border-border rounded-lg p-3.5 text-sm text-text-muted">
        No local AppData Backup plugin configuration was detected automatically. Choose a config file or backup folder below to scan a custom location.
      </div>
    {/if}
  </section>

  <!-- Collapsible "Use a different location" -->
  <section class="bg-surface-2 border border-border rounded-xl overflow-hidden" aria-labelledby="custom-location-heading">
    <button
      id="custom-location-heading"
      type="button"
      aria-expanded={showCustomLocation}
      onclick={() => { customToggleOverride = !showCustomLocation }}
      class="w-full flex items-center justify-between gap-3 px-5 py-4 text-left hover:bg-surface-3/40 transition-colors"
    >
      <div>
        <span class="text-base font-semibold text-text">Use a different location</span>
        <span class="block text-xs text-text-muted mt-0.5">
          Select a recovered <code class="font-mono">config.json</code> file, a backup folder containing <code class="font-mono">ab_YYYYMMDD_HHMMSS</code> sets, or both.
        </span>
      </div>
      <svg aria-hidden="true" class="w-5 h-5 text-text-muted shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
        <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={showCustomLocation ? ICONS.chevronUp : ICONS.chevronDown}/>
      </svg>
    </button>

    {#if showCustomLocation}
      <form class="px-5 pb-5 pt-1 border-t border-border/60 space-y-4" onsubmit={submitManual}>
        <div class="grid grid-cols-1 md:grid-cols-2 gap-4 pt-3">
          <!-- Config file selector -->
          <div class="space-y-2">
            <label for="migration-config-preset" class="block text-xs font-medium text-text-muted">
              Config file (<code class="font-mono">config.json</code>)
            </label>
            <select
              id="migration-config-preset"
              aria-label="Config file preset"
              value={configPresetValue}
              onchange={handleConfigPresetChange}
              disabled={busy}
              class="w-full px-3 py-2 rounded-lg bg-surface-3 border border-border text-sm text-text focus:outline-none focus:ring-2 focus:ring-vault/50 disabled:opacity-50"
            >
              <option value="">None (backup folder only)</option>
              {#each configPresets as preset (preset.path)}
                <option value={preset.path}>{preset.label}</option>
              {/each}
              <option value={CUSTOM_VALUE}>Custom path…</option>
            </select>
            <FileBrowser
              id="migration-config-path"
              bind:value={configPath}
              onselect={handleConfigPathSelected}
              label="Config file path"
              title="Select Config File"
              placeholder="/boot/config/plugins/appdata.backup/config.json"
              ariaLabel="Browse config file"
              disabled={busy}
            />
          </div>

          <!-- Backup folder selector -->
          <div class="space-y-2">
            <label for="migration-source-preset" class="block text-xs font-medium text-text-muted">
              Backup folder
            </label>
            <select
              id="migration-source-preset"
              aria-label="Backup folder preset"
              value={folderPresetValue}
              onchange={handleFolderPresetChange}
              disabled={busy}
              class="w-full px-3 py-2 rounded-lg bg-surface-3 border border-border text-sm text-text focus:outline-none focus:ring-2 focus:ring-vault/50 disabled:opacity-50"
            >
              <option value="">None (from config.json)</option>
              {#each folderPresets as preset (preset.path)}
                <option value={preset.path}>{preset.label}</option>
              {/each}
              <option value={CUSTOM_VALUE}>Custom path…</option>
            </select>
            <PathBrowser
              id="migration-source-path"
              bind:value={sourcePath}
              onselect={handleFolderPathSelected}
              label="Backup folder path"
              placeholder="/mnt/user/appdatabackups"
              disabled={busy}
            />
          </div>
        </div>

        {#if validationError}
          <p role="alert" class="text-xs text-danger">{validationError}</p>
        {/if}

        <div class="flex flex-wrap items-center gap-3">
          <button type="submit" class="btn btn-primary" disabled={busy}>
            {busy ? 'Scanning...' : 'Scan Custom Location'}
          </button>
        </div>
      </form>
    {/if}
  </section>

  <!-- Collapsible "Past migrations" (completed sessions only, hidden by default) -->
  {#if completedSessions.length > 0}
    <section class="border border-border/70 rounded-xl bg-surface-2/60 overflow-hidden" aria-label="Past migrations">
      <button
        type="button"
        aria-expanded={showPastMigrations}
        onclick={() => { showPastMigrations = !showPastMigrations }}
        class="w-full flex items-center justify-between gap-3 px-4 py-3 text-left text-sm text-text-muted hover:text-text hover:bg-surface-3/40 transition-colors"
      >
        <span class="font-medium">Past migrations ({completedSessions.length})</span>
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={showPastMigrations ? ICONS.chevronUp : ICONS.chevronDown}/>
        </svg>
      </button>

      {#if showPastMigrations}
        <div class="px-4 pb-4 pt-2 border-t border-border/50 space-y-2">
          {#each completedSessions as sess (sess.id)}
            <div class="flex flex-wrap items-center justify-between gap-3 bg-surface-3/50 border border-border rounded-lg p-3">
              <div class="min-w-0 space-y-0.5">
                <div class="flex flex-wrap items-center gap-2">
                  <span class="text-sm font-medium text-text">Session #{sess.id}</span>
                  <span class="text-xs px-2 py-0.5 rounded-full bg-surface-4 text-text-muted">{sess.source_kind}</span>
                  <span class="text-xs px-2 py-0.5 rounded-full bg-success/10 text-success border border-success/30">
                    {formatStatus(sess.status)}
                  </span>
                </div>
                <p class="text-xs text-text-muted">
                  {sess.summary?.schedule_count || 0} schedule(s) · {sess.summary?.set_count || 0} backup set(s) · {sess.summary?.artifact_count || 0} artifact(s)
                </p>
                {#if sess.config_path}
                  <p class="text-xs text-text-dim font-mono truncate">{sess.config_path}</p>
                {/if}
              </div>
              <div class="flex items-center gap-2 shrink-0">
                {#if onConvertSession && needsVaultJobConversion(sess)}
                  <button
                    type="button"
                    class="btn btn-primary shrink-0"
                    disabled={busy}
                    onclick={() => onConvertSession?.(sess.id)}
                  >
                    Convert to Vault Job
                  </button>
                {/if}
                <button
                  type="button"
                  class="btn btn-secondary shrink-0"
                  disabled={busy}
                  onclick={() => onResumeSession?.(sess.id)}
                >
                  Open
                </button>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</div>
