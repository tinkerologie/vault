<script>
  import { ICONS } from '../../lib/icons.js'

  let {
    detectResult = null,
    sessions = [],
    busy = false,
    onDiscoverAuto,
    onDiscoverManual,
    onResumeSession,
  } = $props()

  let configPath = $state('')
  let sourcePath = $state('')
  let validationError = $state('')

  function submitManual(e) {
    e.preventDefault()
    validationError = ''
    const cfg = configPath.trim()
    const src = sourcePath.trim()
    if (!cfg && !src) {
      validationError = 'Enter a config.json file path, a backup directory path, or both.'
      return
    }
    onDiscoverManual?.({ config_path: cfg, source_path: src })
  }

  function formatStatus(status) {
    switch (status) {
      case 'discovered': return 'Ready'
      case 'needs_attention': return 'Needs attention'
      case 'source_unavailable': return 'Source unavailable'
      case 'cancelled': return 'Cancelled'
      default: return status || 'Unknown'
    }
  }
</script>

<div class="space-y-6">
  <!-- Automatic discovery card -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="auto-discovery-heading">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="space-y-1">
        <h2 id="auto-discovery-heading" class="text-base font-semibold text-text">Automatic Discovery</h2>
        <p class="text-sm text-text-muted">
          Read the local AppData Backup plugin configuration in read-only mode without modifying any plugin files or backup archives.
        </p>
      </div>
      {#if detectResult?.detected}
        <button
          type="button"
          class="btn btn-primary shrink-0"
          disabled={busy}
          onclick={() => onDiscoverAuto?.()}
        >
          {busy ? 'Scanning...' : 'Scan Detected Source'}
        </button>
      {/if}
    </div>

    {#if detectResult?.detected && detectResult.sources?.length > 0}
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
        No local AppData Backup plugin configuration was detected automatically. Use manual discovery below to inspect a recovered configuration or backup directory.
      </div>
    {/if}
  </section>

  <!-- Manual discovery card -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="manual-discovery-heading">
    <h2 id="manual-discovery-heading" class="text-base font-semibold text-text">Manual Discovery</h2>
    <p class="text-sm text-text-muted mt-1">
      Provide an absolute path to a recovered <code class="font-mono text-xs">config.json</code> file, a backup directory containing <code class="font-mono text-xs">ab_YYYYMMDD_HHMMSS</code> sets, or both.
    </p>

    <form class="mt-4 space-y-4" onsubmit={submitManual}>
      <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
        <div>
          <label for="migration-config-path" class="block text-xs font-medium text-text-muted mb-1">
            Config file path (optional)
          </label>
          <input
            id="migration-config-path"
            type="text"
            bind:value={configPath}
            placeholder="/boot/config/plugins/appdata.backup/config.json"
            class="w-full px-3 py-2 rounded-lg bg-surface border border-border text-sm text-text font-mono focus:outline-none focus:border-vault"
            disabled={busy}
          />
        </div>
        <div>
          <label for="migration-source-path" class="block text-xs font-medium text-text-muted mb-1">
            Backup directory path (optional)
          </label>
          <input
            id="migration-source-path"
            type="text"
            bind:value={sourcePath}
            placeholder="/mnt/user/appdatabackups"
            class="w-full px-3 py-2 rounded-lg bg-surface border border-border text-sm text-text font-mono focus:outline-none focus:border-vault"
            disabled={busy}
          />
        </div>
      </div>

      {#if validationError}
        <p role="alert" class="text-xs text-danger">{validationError}</p>
      {/if}

      <div class="flex flex-wrap items-center gap-3">
        <button type="submit" class="btn btn-secondary" disabled={busy}>
          {busy ? 'Scanning...' : 'Scan Manual Source'}
        </button>
      </div>
    </form>
  </section>

  <!-- Existing persisted sessions -->
  {#if sessions.length > 0}
    <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="existing-sessions-heading">
      <h2 id="existing-sessions-heading" class="text-base font-semibold text-text">Resume Migration Session</h2>
      <p class="text-sm text-text-muted mt-1">
        Previous discovery sessions are persisted so you can resume or refresh them without duplicating history.
      </p>

      <div class="mt-4 space-y-2.5">
        {#each sessions as sess (sess.id)}
          <div class="flex flex-wrap items-center justify-between gap-3 bg-surface-3/50 border border-border rounded-lg p-3.5">
            <div class="min-w-0 space-y-0.5">
              <div class="flex flex-wrap items-center gap-2">
                <span class="text-sm font-semibold text-text">Session #{sess.id}</span>
                <span class="text-xs px-2 py-0.5 rounded-full bg-surface-4 text-text-muted">{sess.source_kind}</span>
                <span class="text-xs px-2 py-0.5 rounded-full {sess.needs_attention ? 'bg-warning/10 text-warning border border-warning/30' : 'bg-success/10 text-success border border-success/30'}">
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
            <button
              type="button"
              class="btn btn-secondary shrink-0"
              disabled={busy}
              onclick={() => onResumeSession?.(sess.id)}
            >
              Resume Session
            </button>
          </div>
        {/each}
      </div>
    </section>
  {/if}
</div>
