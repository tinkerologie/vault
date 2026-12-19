<script module>
  import { SvelteSet } from 'svelte/reactivity'
  // Cache URLs that returned 404/error so re-renders never re-request missing icons.
  const failedIconUrls = new SvelteSet()
</script>

<script>
  import { buildApiRequest } from '../lib/runtime-config.js'
  import { getApiKey } from '../lib/auth.svelte.js'
  import { isReplicaMode } from '../lib/api.js'
  import { itemTypeIcon, itemTypeColor } from '../lib/utils.js'

  /**
   * hasIcon is the item's has_icon from the daemon's item or discovery data.
   * Only an item reported with an icon requests one, so a missing icon never
   * costs a request or logs a 404 (#939).
   * @type {{ type: string, name?: string, hasIcon?: boolean, size?: 'xs' | 'sm' | 'md', class?: string }}
   */
  let { type = '', name = '', hasIcon = false, size = 'md', class: className = '' } = $props()

  let canFetch = $derived(hasIcon === true && !isReplicaMode() && (type === 'container' || type === 'vm') && Boolean(name))
  let req = $derived(canFetch ? buildApiRequest('GET', `/icons/${encodeURIComponent(type)}/${encodeURIComponent(name)}`) : null)
  let iconUrl = $derived(req?.url || '')
  let needsAuthFetch = $derived(Boolean(req && getApiKey() && req.options?.headers?.['X-API-Key']))
  let blobUrl = $state('')
  let failed = $derived(!iconUrl || failedIconUrls.has(iconUrl))

  // When connecting directly with an API key, <img> cannot attach X-API-Key,
  // so fetch the image with req.options and display a revoked-on-cleanup blob URL.
  $effect(() => {
    if (!needsAuthFetch || !req || failedIconUrls.has(req.url)) {
      blobUrl = ''
      return
    }
    const targetUrl = req.url
    const controller = new AbortController()
    let activeBlob = ''
    fetch(targetUrl, { ...req.options, signal: controller.signal })
      .then((res) => {
        if (!res.ok) throw new Error(`HTTP ${res.status}`)
        return res.blob()
      })
      .then((blob) => {
        if (controller.signal.aborted) return
        activeBlob = URL.createObjectURL(blob)
        blobUrl = activeBlob
      })
      .catch(() => {
        if (controller.signal.aborted) return
        failedIconUrls.add(targetUrl)
        blobUrl = ''
      })
    return () => {
      controller.abort()
      if (activeBlob) URL.revokeObjectURL(activeBlob)
    }
  })

  let imgSrc = $derived(needsAuthFetch ? blobUrl : iconUrl)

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
  {#if imgSrc && !failed}
    <img
      src={imgSrc}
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
