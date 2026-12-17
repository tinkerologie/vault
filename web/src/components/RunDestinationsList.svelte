<script>
  import { formatBytes, statusBadge } from '../lib/utils.js'
  import { runStatusLabel } from '../lib/statusLabels.js'
  import { runDestinationLabel } from '../lib/multi-dest.js'

  let {
    destinations = [],
    storageList = [],
    compact = false,
  } = $props()

  function roleLabel(role) {
    return role === 'secondary' ? 'Secondary' : 'Primary'
  }

  function roleClass(role) {
    return role === 'secondary'
      ? 'bg-surface-4 text-text-muted'
      : 'bg-vault/15 text-vault-text'
  }
</script>

{#if destinations.length > 0}
  {#if compact}
    <div class="flex flex-wrap gap-1.5 mt-1.5" data-run-destinations="compact">
      {#each destinations as dest, i (`${dest.storage_dest_id}-${dest.role}-${i}`)}
        <span
          class="inline-flex items-center gap-1 text-xs px-1.5 py-0.5 rounded bg-surface-3 text-text-muted"
          title={dest.error ? `${runDestinationLabel(dest, storageList)} (${roleLabel(dest.role)}): ${dest.error}` : `${runDestinationLabel(dest, storageList)} (${roleLabel(dest.role)}): ${runStatusLabel(dest.status)}`}
        >
          <span class="font-medium text-text">{runDestinationLabel(dest, storageList)}</span>
          <span class="text-2xs px-1 py-0.2 rounded {roleClass(dest.role)}">{roleLabel(dest.role)}</span>
          <span class="{statusBadge(dest.status)} text-2xs">{runStatusLabel(dest.status)}</span>
        </span>
      {/each}
    </div>
  {:else}
    <div class="mb-3" data-run-destinations="full">
      <p class="text-xs font-medium text-text-muted uppercase tracking-wider mb-2">Destinations</p>
      <div class="space-y-1.5">
        {#each destinations as dest, i (`${dest.storage_dest_id}-${dest.role}-${i}`)}
          <div class="bg-surface-3/40 border border-border/70 rounded-lg px-3 py-2 text-sm" data-run-dest-id={dest.storage_dest_id}>
            <div class="flex flex-wrap items-center gap-2">
              <span class="font-medium text-text truncate min-w-0">{runDestinationLabel(dest, storageList)}</span>
              <span class="text-2xs px-2 py-0.5 rounded-full font-medium shrink-0 {roleClass(dest.role)}">
                {roleLabel(dest.role)}
              </span>
              <span class="{statusBadge(dest.status)} text-xs shrink-0">{runStatusLabel(dest.status)}</span>
              {#if dest.size_bytes > 0}
                <span class="text-xs text-text-dim tabular-nums ml-auto shrink-0">{formatBytes(dest.size_bytes)}</span>
              {/if}
            </div>
            {#if dest.error}
              <p class="text-xs text-danger mt-1 whitespace-pre-wrap break-words" data-run-dest-error>{dest.error}</p>
            {/if}
          </div>
        {/each}
      </div>
    </div>
  {/if}
{/if}
