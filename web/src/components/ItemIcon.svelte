<script module>
  import { SvelteSet } from 'svelte/reactivity'
  // Cache URLs that returned 404/error so re-renders never re-request missing icons.
  const failedIconUrls = new SvelteSet()
</script>

<script>
  import { buildApiRequest } from '../lib/runtime-config.js'
  import { isReplicaMode } from '../lib/api.js'
  import { itemTypeIcon, itemTypeColor } from '../lib/utils.js'

  /** @type {{ type: string, name?: string, size?: 'xs' | 'sm' | 'md', class?: string }} */
  let { type = '', name = '', size = 'md', class: className = '' } = $props()

  let canFetch = $derived(!isReplicaMode() && (type === 'container' || type === 'vm') && Boolean(name))
  let iconUrl = $derived(canFetch ? buildApiRequest('GET', `/icons/${encodeURIComponent(type)}/${encodeURIComponent(name)}`).url : '')
  let failed = $derived(!iconUrl || failedIconUrls.has(iconUrl))

  function handleError() {
    if (iconUrl) failedIconUrls.add(iconUrl)
  }

  const boxSize = $derived(
    size === 'xs' ? 'w-5 h-5 rounded'
      : size === 'sm' ? 'w-6 h-6 rounded-md'
      : 'w-7 h-7 rounded-lg'
  )
  const svgSize = $derived(
    size === 'xs' ? 'w-3.5 h-3.5'
      : size === 'sm' ? 'w-3.5 h-3.5'
      : 'w-4 h-4'
  )
</script>

<div class="{boxSize} bg-surface-3 flex items-center justify-center shrink-0 overflow-hidden {className}">
  {#if iconUrl && !failed}
    <img
      src={iconUrl}
      alt=""
      aria-hidden="true"
      loading="lazy"
      decoding="async"
      onerror={handleError}
      class="w-full h-full object-contain p-0.5"
    />
  {:else}
    <svg aria-hidden="true" class="{svgSize} {itemTypeColor(type)}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
      <path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={itemTypeIcon(type)} />
    </svg>
  {/if}
</div>
