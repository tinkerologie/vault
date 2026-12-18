<script>
  import { ICONS } from '../lib/icons.js'
  /** Anomaly severity badge: a distinct icon plus a visible word, so severity
   *  survives monochrome themes and colour-vision deficiency (#884). For
   *  aggregate counts on Jobs and History use AnomalyBadge instead. */

  /** @type {{ severity: string }} */
  let { severity = 'info' } = $props()

  const SEVERITIES = {
    critical: { label: 'Critical', icon: ICONS.error, color: 'bg-danger/15 text-danger border-danger/30' },
    warning:  { label: 'Warning', icon: ICONS.warning, color: 'bg-warning/15 text-warning border-warning/30' },
    info:     { label: 'Info', icon: ICONS.info, color: 'bg-info/15 text-info border-info/30' },
  }

  let key = $derived(Object.hasOwn(SEVERITIES, severity) ? severity : 'info')
  let s = $derived(SEVERITIES[key])
</script>

<span
  class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full border text-2xs font-semibold {s.color}"
  data-severity={key}
>
  <svg aria-hidden="true" class="w-3 h-3 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={s.icon}/>
  </svg>
  {s.label}
</span>
