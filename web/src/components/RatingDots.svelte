<script>
  /** Five-dot rating. The dots are decorative; assistive tech reads
   *  "X out of 5" instead of an empty cell (#884). */

  /** @type {{ value: number, tone?: 'success' | 'info' }} */
  let { value = 0, tone = 'success' } = $props()

  const MAX = 5
  const FILLED = { success: 'bg-success', info: 'bg-info' }
  let filled = $derived(FILLED[tone] ?? FILLED.success)
</script>

<span class="sr-only">{value} out of {MAX}</span>
<span class="flex gap-0.5" aria-hidden="true">
  {#each { length: MAX } as _, i (i)}
    <span class="w-2 h-2 rounded-full {i < value ? filled : 'bg-surface-4'}"></span>
  {/each}
</span>
