<script>
  // Sits beside a Settings section heading when the section's switches and
  // selects save as soon as they change, so nobody looks for a Save button
  // (#935). Neutral: it describes how the section saves, not a status.
  import { ICONS } from '../lib/icons.js'

  /** @type {{ class?: string }} */
  let { class: className = '' } = $props()
</script>

<span data-saved-automatically class="inline-flex items-center gap-1 text-xs font-medium text-text-muted whitespace-nowrap {className}">
  <svg aria-hidden="true" class="w-3.5 h-3.5 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/></svg>
  Saved automatically
</span>
