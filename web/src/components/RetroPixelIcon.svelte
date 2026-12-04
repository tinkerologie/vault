<script>
  /** @type {{ rects: Array<[number, number, number, number]>, class?: string }} */
  let { rects = [], class: className = 'w-5 h-5 shrink-0' } = $props()
</script>

<svg
  aria-hidden="true"
  viewBox="0 0 16 16"
  fill="currentColor"
  shape-rendering="crispEdges"
  class={className}
>
  {#each rects as [x, y, width, height], idx (idx)}
    <rect {x} {y} {width} {height} />
  {/each}
</svg>
