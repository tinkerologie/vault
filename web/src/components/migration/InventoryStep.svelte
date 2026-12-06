<script>
  import { ICONS } from '../../lib/icons.js'

  let {
    session,
    busy = false,
    onRefresh,
    onCancel,
    onBack,
  } = $props()

  let expandedSets = $state({})

  function toggleSet(id) {
    expandedSets = { ...expandedSets, [id]: !expandedSets[id] }
  }

  function formatBytes(bytes) {
    if (!bytes || bytes <= 0) return '0 B'
    const units = ['B', 'KB', 'MB', 'GB', 'TB']
    let val = bytes
    let idx = 0
    while (val >= 1024 && idx < units.length - 1) {
      val /= 1024
      idx++
    }
    return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`
  }

  function formatArtifactType(type) {
    const labels = {
      container_archive: 'Container archive',
      template: 'XML template',
      extra_files: 'Extra files',
      vm_metadata: 'VM metadata',
      flash_backup: 'Flash backup',
      config: 'Config snapshot',
      log: 'Backup log',
      debug_log: 'Debug log',
      checksums: 'Checksums manifest',
      flash_only_marker: 'Flash-only marker',
      unknown: 'Unknown / unsupported',
    }
    return labels[type] || type
  }

  function stateBadgeClass(state, available) {
    if (!available) return 'bg-danger/10 text-danger border border-danger/30'
    switch (state) {
      case 'ok': return 'bg-success/10 text-success border border-success/30'
      case 'flash_only': return 'bg-info/10 text-info border border-info/30'
      case 'failed': return 'bg-danger/10 text-danger border border-danger/30'
      case 'incomplete': return 'bg-warning/10 text-warning border border-warning/30'
      default: return 'bg-surface-3 text-text-muted border border-border'
    }
  }
</script>

<div class="space-y-6">
  <!-- Session header bar -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="inventory-session-heading">
    <div class="flex flex-wrap items-start justify-between gap-4">
      <div class="space-y-1 min-w-0">
        <div class="flex flex-wrap items-center gap-2">
          <h2 id="inventory-session-heading" class="text-lg font-semibold text-text">
            Migration Session #{session.id}
          </h2>
          <span class="px-2 py-0.5 rounded-full text-xs font-medium bg-surface-3 text-text-muted">
            {session.source_kind}
          </span>
          <span class="px-2 py-0.5 rounded-full text-xs font-medium {session.status === 'source_unavailable' ? 'bg-danger/10 text-danger border border-danger/30' : session.needs_attention ? 'bg-warning/10 text-warning border border-warning/30' : 'bg-success/10 text-success border border-success/30'}">
            {session.status === 'source_unavailable' ? 'Source unavailable' : session.needs_attention ? 'Needs attention' : 'Inventory ready'}
          </span>
        </div>
        {#if session.config_path}
          <p class="text-xs text-text-muted font-mono break-all">{session.config_path}</p>
        {/if}
        <p class="text-xs text-text-dim">
          Read-only inventory — Vault has not modified your AppData Backup configuration or legacy backup files.
        </p>
      </div>

      <div class="flex flex-wrap items-center gap-2 shrink-0">
        <button type="button" class="btn btn-secondary" onclick={() => onBack?.()} disabled={busy}>
          Back to Discovery
        </button>
        {#if busy}
          <button type="button" class="btn btn-danger" onclick={() => onCancel?.(session.id)}>
            Cancel Scan
          </button>
        {:else}
          <button type="button" class="btn btn-primary" onclick={() => onRefresh?.(session.id)}>
            Refresh Inventory
          </button>
        {/if}
      </div>
    </div>

    <!-- Summary counters -->
    <div class="grid grid-cols-2 sm:grid-cols-4 gap-3 mt-5">
      <div class="bg-surface-3/60 border border-border rounded-lg p-3">
        <div class="text-xs text-text-muted">Schedules</div>
        <div class="text-xl font-bold text-text mt-0.5">{session.summary?.schedule_count ?? 0}</div>
      </div>
      <div class="bg-surface-3/60 border border-border rounded-lg p-3">
        <div class="text-xs text-text-muted">Backup Sets</div>
        <div class="text-xl font-bold text-text mt-0.5">{session.summary?.set_count ?? 0}</div>
        <div class="text-xs text-text-dim mt-0.5">
          {session.summary?.sets_ok ?? 0} OK · {session.summary?.sets_failed ?? 0} failed · {session.summary?.sets_incomplete ?? 0} incomplete
        </div>
      </div>
      <div class="bg-surface-3/60 border border-border rounded-lg p-3">
        <div class="text-xs text-text-muted">Artifacts</div>
        <div class="text-xl font-bold text-text mt-0.5">{session.summary?.artifact_count ?? 0}</div>
        <div class="text-xs text-text-dim mt-0.5">
          {session.summary?.container_archives ?? 0} containers · {session.summary?.templates ?? 0} XML · {session.summary?.flash_backups ?? 0} flash
        </div>
      </div>
      <div class="bg-surface-3/60 border border-border rounded-lg p-3">
        <div class="text-xs text-text-muted">Total Size</div>
        <div class="text-xl font-bold text-text mt-0.5">{formatBytes(session.summary?.total_size_bytes)}</div>
        <div class="text-xs text-text-dim mt-0.5">
          {session.summary?.warning_count ?? 0} warning(s)
        </div>
      </div>
    </div>
  </section>

  <!-- Session warnings -->
  {#if session.warnings?.length > 0}
    <section class="bg-warning/10 border border-warning/30 rounded-xl p-4 space-y-2" aria-label="Session warnings">
      <div class="flex items-center gap-2 text-sm font-semibold text-warning">
        <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
        <span>Discovery Warnings ({session.warnings.length})</span>
      </div>
      <ul class="space-y-1 text-xs text-text">
        {#each session.warnings as w, idx (idx)}
          <li>
            <span class="font-medium uppercase text-warning mr-1.5">[{w.severity}]</span>
            {w.message}
          </li>
        {/each}
      </ul>
    </section>
  {/if}

  <!-- Discovered schedules -->
  {#if session.schedules?.length > 0}
    <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="schedules-heading">
      <h3 id="schedules-heading" class="text-base font-semibold text-text">Discovered Schedules</h3>
      <div class="mt-3 grid grid-cols-1 md:grid-cols-2 gap-3">
        {#each session.schedules as sched (sched.id)}
          <div class="bg-surface-3/50 border border-border rounded-lg p-3.5 space-y-1.5 text-xs">
            <div class="flex items-center justify-between gap-2">
              <span class="text-sm font-semibold text-text">{sched.label || sched.schedule_key}</span>
              <span class="px-2 py-0.5 rounded bg-surface-4 text-text-muted font-mono">{sched.schedule_key}</span>
            </div>
            <p class="text-text-muted font-mono break-all">Source: {sched.source_root || 'Not configured'}</p>
            {#if sched.settings_summary}
              <p class="text-text-dim">
                Method: {sched.settings_summary.backup_method || 'default'} · Compression: {sched.settings_summary.compression || 'default'} · Frequency: {sched.settings_summary.frequency || 'disabled'}
              </p>
              {#if sched.settings_summary.configured_hook_slots?.length > 0}
                <p class="text-warning">
                  Hook script slots present (not executed): {sched.settings_summary.configured_hook_slots.join(', ')}
                </p>
              {/if}
            {/if}
          </div>
        {/each}
      </div>
    </section>
  {/if}

  <!-- Backup sets inventory -->
  <section class="bg-surface-2 border border-border rounded-xl p-5" aria-labelledby="sets-inventory-heading">
    <h3 id="sets-inventory-heading" class="text-base font-semibold text-text">
      Backup Sets Inventory ({session.sets?.length ?? 0})
    </h3>

    {#if !session.sets || session.sets.length === 0}
      <p class="text-sm text-text-muted mt-3">No backup sets have been inventoried for this session yet.</p>
    {:else}
      <div class="mt-4 space-y-3">
        {#each session.sets as set (set.id)}
          {@const isOpen = expandedSets[set.id] ?? (session.sets.length <= 3)}
          <div class="border border-border rounded-lg overflow-hidden bg-surface">
            <button
              type="button"
              class="w-full flex flex-wrap items-center justify-between gap-3 px-4 py-3 text-left hover:bg-surface-3/40 transition-colors"
              aria-expanded={isOpen}
              onclick={() => toggleSet(set.id)}
            >
              <div class="min-w-0">
                <div class="flex flex-wrap items-center gap-2">
                  <span class="font-mono text-sm font-semibold text-text">{set.set_name}</span>
                  <span class="px-2 py-0.5 rounded-full text-xs font-medium {stateBadgeClass(set.set_state, set.available)}">
                    {set.available ? set.set_state : 'unavailable'}
                  </span>
                  <span class="text-xs text-text-dim">{set.schedule_key}</span>
                </div>
                <div class="text-xs text-text-muted mt-0.5">
                  {#if set.original_timestamp}
                    Original time: {new Date(set.original_timestamp).toLocaleString()} ·
                  {/if}
                  {set.artifacts?.length ?? 0} artifact(s) · {formatBytes(set.size_bytes)}
                </div>
              </div>
              <svg aria-hidden="true" class="w-4 h-4 text-text-muted shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={isOpen ? ICONS.chevronUp : ICONS.chevronDown}/>
              </svg>
            </button>

            {#if isOpen}
              <div class="border-t border-border px-4 py-3 space-y-3">
                {#if set.warnings?.length > 0}
                  <ul class="space-y-1 text-xs text-warning">
                    {#each set.warnings as w, idx (idx)}
                      <li class="flex items-start gap-1.5">
                        <svg aria-hidden="true" class="w-3.5 h-3.5 mt-0.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.warning}/></svg>
                        <span>{w.message}</span>
                      </li>
                    {/each}
                  </ul>
                {/if}

                <div class="overflow-x-auto">
                  <table class="w-full text-left text-xs">
                    <thead>
                      <tr class="border-b border-border text-text-muted">
                        <th class="py-2 pr-3 font-medium">Artifact</th>
                        <th class="py-2 pr-3 font-medium">Type</th>
                        <th class="py-2 pr-3 font-medium">Format</th>
                        <th class="py-2 pr-3 font-medium">Size</th>
                        <th class="py-2 font-medium">Status</th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-border/60">
                      {#each set.artifacts || [] as art (art.id)}
                        <tr>
                          <td class="py-2 pr-3 font-mono text-text break-all">
                            {art.artifact_name}
                            {#if art.container_name}
                              <span class="block text-text-dim font-sans">Container: {art.container_name}</span>
                            {/if}
                            {#if art.warnings?.length > 0}
                              <span class="block text-warning font-sans mt-0.5">{art.warnings[0].message}</span>
                            {/if}
                          </td>
                          <td class="py-2 pr-3 text-text-muted whitespace-nowrap">{formatArtifactType(art.artifact_type)}</td>
                          <td class="py-2 pr-3 text-text-muted whitespace-nowrap">{art.compression || '–'}</td>
                          <td class="py-2 pr-3 text-text-muted whitespace-nowrap">{formatBytes(art.size_bytes)}</td>
                          <td class="py-2 whitespace-nowrap">
                            {#if !art.available}
                              <span class="px-1.5 py-0.5 rounded bg-danger/10 text-danger">Missing</span>
                            {:else if !art.supported}
                              <span class="px-1.5 py-0.5 rounded bg-warning/10 text-warning">Unsupported</span>
                            {:else if art.sha256_expected}
                              <span class="px-1.5 py-0.5 rounded bg-surface-3 text-text-muted" title="Expected SHA-256 recorded from checksums.sha256">Checksum listed</span>
                            {:else}
                              <span class="px-1.5 py-0.5 rounded bg-surface-3 text-text-dim">{art.integrity_status || 'unverified'}</span>
                            {/if}
                          </td>
                        </tr>
                      {/each}
                    </tbody>
                  </table>
                </div>
              </div>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  </section>
</div>
