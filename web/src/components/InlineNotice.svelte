<script>
  // A one-line status message that never relies on colour alone: a decorative
  // icon sits before the text, so the tone still reads in the 1-Bit style and
  // without colour vision (Status Speaks Twice, #930). Screen readers get the
  // text; the icon is aria-hidden.
  import { ICONS } from '../lib/icons.js'

  /** @type {{ tone?: 'warning' | 'danger' | 'info', class?: string, children: import('svelte').Snippet, [key: string]: unknown }} */
  let { tone = 'warning', class: extra = '', children, ...rest } = $props()

  const TONES = {
    warning: { text: 'text-warning', icon: ICONS.warning },
    danger: { text: 'text-danger', icon: ICONS.error },
    info: { text: 'text-info', icon: ICONS.info },
  }
  const style = $derived(TONES[tone] ?? TONES.warning)
</script>

<p data-inline-notice={tone} class="flex items-start gap-1.5 text-xs {style.text} {extra}" {...rest}>
  <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={style.icon}/></svg>
  <span>{@render children()}</span>
</p>
