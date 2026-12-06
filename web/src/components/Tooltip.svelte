<script module>
  // Shared hover-intent window across adjacent tooltips: first hover waits
  // OPEN_DELAY to avoid accidental flicker; moving to another tooltip while
  // one is open or within WARM_WINDOW opens immediately with no entrance delay.
  const OPEN_DELAY = 300
  const WARM_WINDOW = 400
  let openTooltipCount = 0
  let lastTooltipClosedAt = 0

  export function resetTooltipWarmState() {
    openTooltipCount = 0
    lastTooltipClosedAt = 0
  }
</script>

<script>
  import { floatAboveDialogs } from '../lib/dialog.js'
  /**
   * Tooltip – contextual info icon with hover/click-triggered tooltip popup.
   *
   * Uses fixed positioning so the popup is never clipped by parent overflow.
   *
   * Props:
   * - text: string – tooltip content
   * - id: string (optional) – unique ID for aria-describedby linking
   * - label: string (optional) – what the tip explains, e.g. the field or
   *   heading it sits next to. The default trigger is named "More info: {label}"
   *   so each trigger is distinct. Ignored with custom children, which name the
   *   trigger themselves.
   * - children: Snippet (optional) – custom trigger content
   *
   * Anything inside a <label>, heading or <summary> becomes part of that
   * element's accessible name ("Max retries More info"). Put the trigger beside
   * a <label>, not inside it. In a heading or summary, wrap the visible text in
   * an id'd span and point the container's aria-labelledby at it.
   */
  let { text = '', id = undefined, label = '', children } = $props()

  let visible = $state(false)
  let instant = $state(false)
  let position = $state('above')
  let popupStyle = $state('')
  let arrowOffset = $state('50%')
  let triggerEl = $state(null)
  let tooltipEl = $state(null)
  let hoverTimeout = $state(null)
  let hideTimeout = null
  let isTouch = $state(false)
  // Opened by a click or Enter: stays until Escape, a click outside or blur,
  // rather than closing when the pointer leaves (#691).
  let pinned = false

  // Time for the pointer to cross the gap between trigger and bubble (WCAG 1.4.13).
  const HIDE_DELAY = 150

  const TOOLTIP_MAX_W = 260
  const VIEWPORT_PAD = 8
  const GAP = 8

  // Generate a unique-enough id without requiring crypto.randomUUID, which is
  // only available in secure contexts (HTTPS or localhost). Unraid serves the
  // plugin over plain HTTP, so calling crypto.randomUUID() throws in Firefox
  // and breaks any view that mounts new tooltips (e.g. job wizard steps).
  // See: https://github.com/tinkerologie/vault/issues/67
  function generateTooltipId() {
    const rand =
      typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
        ? crypto.randomUUID().slice(0, 8)
        : Math.random().toString(36).slice(2, 10)
    return `tooltip-${rand}`
  }
  const _fallbackId = generateTooltipId()
  let tooltipId = $derived(id ?? _fallbackId)
  // Always in the DOM, so the trigger is described before the tip opens (#691).
  let descriptionId = $derived(`${tooltipId}-desc`)

  function updatePosition() {
    if (!triggerEl) return
    const rect = triggerEl.getBoundingClientRect()
    const vw = window.innerWidth

    // Vertical: prefer above unless too close to top
    position = rect.top < 80 ? 'below' : 'above'

    // Horizontal: centre on trigger, then clamp to viewport
    const centreX = rect.left + rect.width / 2
    let left = centreX - TOOLTIP_MAX_W / 2
    left = Math.max(VIEWPORT_PAD, Math.min(left, vw - TOOLTIP_MAX_W - VIEWPORT_PAD))

    // Arrow tracks the trigger centre relative to the clamped popup
    const arrowPx = Math.max(12, Math.min(centreX - left, TOOLTIP_MAX_W - 12))
    arrowOffset = `${arrowPx}px`

    const top = position === 'above'
      ? rect.top - GAP
      : rect.bottom + GAP

    popupStyle = `left:${left}px;top:${top}px;`
  }

  function cancelHide() {
    clearTimeout(hideTimeout)
    hideTimeout = null
  }

  function cancelShow() {
    if (hoverTimeout) clearTimeout(hoverTimeout)
    hoverTimeout = null
  }

  function markVisible(isInstant) {
    if (!visible) {
      openTooltipCount++
    }
    instant = isInstant
    visible = true
  }

  function close() {
    cancelHide()
    cancelShow()
    pinned = false
    if (visible) {
      openTooltipCount = Math.max(0, openTooltipCount - 1)
      lastTooltipClosedAt = Date.now()
      visible = false
    }
    instant = false
  }

  function show() {
    if (isTouch) return
    cancelHide()
    if (visible) return
    cancelShow()
    const isWarm = openTooltipCount > 0 || (lastTooltipClosedAt > 0 && Date.now() - lastTooltipClosedAt < WARM_WINDOW)
    if (isWarm) {
      updatePosition()
      markVisible(true)
      return
    }
    hoverTimeout = setTimeout(() => {
      hoverTimeout = null
      updatePosition()
      markVisible(false)
    }, OPEN_DELAY)
  }

  // The pointer left the trigger or the bubble: close soon, unless it arrives
  // on the other one first or the tip was opened on purpose.
  function leave() {
    cancelShow()
    if (isTouch || pinned) return
    cancelHide()
    hideTimeout = setTimeout(close, HIDE_DELAY)
  }

  function onBlur() {
    if (!isTouch) close()
  }

  // A click or Enter opens the tip and keeps it open; it never toggles it shut.
  function open(e) {
    e.preventDefault()
    e.stopPropagation()
    cancelHide()
    cancelShow()
    pinned = true
    updatePosition()
    markVisible(false)
  }

  function onKeydown(e) {
    if (e.key === 'Escape' && visible) {
      // Escape closes only the tip, not a dialog the tip sits in.
      e.preventDefault()
      e.stopPropagation()
      close()
    }
  }

  function onClickOutside(e) {
    if (visible && triggerEl && !triggerEl.contains(e.target) && tooltipEl && !tooltipEl.contains(e.target)) {
      close()
    }
  }

  function onTouchStart() {
    isTouch = true
  }

  $effect(() => {
    if (visible) {
      document.addEventListener('click', onClickOutside, true)
      document.addEventListener('keydown', onKeydown)
      window.addEventListener('scroll', updatePosition, true)
      window.addEventListener('resize', updatePosition)
      return () => {
        document.removeEventListener('click', onClickOutside, true)
        document.removeEventListener('keydown', onKeydown)
        window.removeEventListener('scroll', updatePosition, true)
        window.removeEventListener('resize', updatePosition)
      }
    }
  })

  /**
   * Teleport the popup out of the trigger's ancestors so fixed positioning isn't
   * broken by their transforms or filters. It goes to the end of <main> rather
   * than <body>, so the open tip stays inside a landmark (#608); <main> sets no
   * transform, filter or z-index, so the popup still paints above the page.
   * Inside an open modal, floatAboveDialogs moves it into the top dialog.
   */
  function portal(node) {
    ;(document.getElementById('main-content') ?? document.body).appendChild(node)
    return floatAboveDialogs(node)
  }

  $effect(() => {
    window.addEventListener('touchstart', onTouchStart, { once: true })
    return () => {
      window.removeEventListener('touchstart', onTouchStart)
      cancelHide()
      cancelShow()
      if (visible) {
        openTooltipCount = Math.max(0, openTooltipCount - 1)
        lastTooltipClosedAt = Date.now()
      }
    }
  })
</script>

<span class="inline-flex items-center" style="vertical-align: middle;">
  <button
    bind:this={triggerEl}
    type="button"
    class={children ? 'tooltip-trigger-custom' : 'tooltip-trigger hit-target hit-target-touch'}
    aria-describedby={descriptionId}
    onmouseenter={show}
    onmouseleave={leave}
    onfocus={show}
    onblur={onBlur}
    onclick={open}
  >
    {#if children}
      {@render children()}
    {:else}
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor" stroke-width="2">
        <circle cx="12" cy="12" r="10" />
        <path d="M12 16v-4M12 8h.01" />
      </svg>
      <span class="sr-only">{label ? `More info: ${label}` : 'More info'}</span>
    {/if}
  </button>
  <!-- Hidden, so it adds nothing to a surrounding label or heading, but still
       read as the trigger's description. -->
  <span id={descriptionId} hidden>{text}</span>

  {#if visible}
    <span
      use:portal
      bind:this={tooltipEl}
      id={tooltipId}
      role="tooltip"
      data-instant={instant ? 'true' : undefined}
      class="tooltip-popup {position === 'above' ? 'tooltip-above' : 'tooltip-below'}"
      style="{popupStyle} --arrow-offset: {arrowOffset};"
      onmouseenter={cancelHide}
      onmouseleave={leave}
    >
      {text}
      <span class="tooltip-arrow {position === 'above' ? 'tooltip-arrow-down' : 'tooltip-arrow-up'}"></span>
    </span>
  {/if}
</span>

<style>
  .tooltip-trigger {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    color: var(--color-text-dim);
    cursor: help;
    /* .hit-target is taller than the 18 px this used to be; keep rows the same height. */
    margin-block: -3px;
    border-radius: 9999px;
    transition: color 0.15s;
    background: none;
    border: none;
    margin-left: 4px;
  }
  .tooltip-trigger:hover,
  .tooltip-trigger:focus-visible {
    color: var(--color-vault-text);
  }
  /* An outline, not a box-shadow, so it survives forced-colors mode (#691). */
  .tooltip-trigger:focus-visible {
    outline: 2px solid var(--color-focus-ring);
    outline-offset: 2px;
  }

  .tooltip-trigger-custom {
    display: inline-flex;
    align-items: center;
    min-height: 24px;
    cursor: help;
    background: none;
    border: none;
    padding: 0;
    margin: 0;
    text-align: left;
    color: inherit;
    font: inherit;
  }
  .tooltip-trigger-custom:focus-visible {
    outline: 2px solid var(--color-focus-ring);
    outline-offset: 2px;
    border-radius: 9999px;
  }

  .tooltip-popup {
    position: fixed;
    width: max-content;
    max-width: 260px;
    padding: 6px 10px;
    font-size: 0.75rem;
    line-height: 1.4;
    color: var(--color-text);
    background: var(--color-surface-3);
    border: 1px solid var(--color-border);
    border-radius: 8px;
    box-shadow: 0 4px 12px rgba(0,0,0,0.15);
    z-index: 9999;
    animation: tooltip-in 140ms var(--ease-out, cubic-bezier(0.23, 1, 0.32, 1)) both;
    /* Force wrapping inside the bubble so long unbroken strings (e.g. URLs)
       don't overflow horizontally. `overflow-wrap: anywhere` allows breaks
       at any character when needed; `white-space: normal` ensures text wraps
       across multiple lines instead of staying on one line. */
    white-space: normal;
    overflow-wrap: anywhere;
    word-break: break-word;
  }
  .tooltip-popup[data-instant="true"] {
    animation: none;
  }
  .tooltip-above {
    transform: translateY(-100%);
    transform-origin: var(--arrow-offset, 50%) bottom;
  }
  .tooltip-below {
    transform: translateY(0);
    transform-origin: var(--arrow-offset, 50%) top;
  }

  .tooltip-arrow {
    position: absolute;
    left: var(--arrow-offset, 50%);
    transform: translateX(-50%);
    width: 0;
    height: 0;
    border-left: 5px solid transparent;
    border-right: 5px solid transparent;
  }
  .tooltip-arrow-down {
    bottom: -5px;
    border-top: 5px solid var(--color-border);
  }
  .tooltip-arrow-up {
    top: -5px;
    border-bottom: 5px solid var(--color-border);
  }

  @keyframes tooltip-in {
    from { opacity: 0; scale: 0.97; }
    to { opacity: 1; scale: 1; }
  }

  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border-width: 0;
  }
</style>
