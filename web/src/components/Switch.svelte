<script>
  // The one switch (#698). Two markups share the track, thumb, boundary and
  // focus styling:
  // - button (default): a controlled `<button role="switch" aria-checked>`.
  //   The caller owns the state and saves it in `onchange(next)`.
  // - checkbox (`native`): a visually hidden `<input type="checkbox">` inside a
  //   `<label>`, bound with `bind:checked`, for switches inside forms that are
  //   labelled by a sibling `<label for>` or `aria-labelledby`.
  // The off track and its thumb carry a switch-edge ring and the on track a
  // focus-ring edge, so each part keeps a 3:1 boundary in every theme style (#684;
  // checked by src/lib/palette-contrast.test.js). Extra attributes (aria-*,
  // data-testid, title) go to the button or the input.
  // The small track is 20 px tall, so the button or label is at least 24 px
  // (WCAG 2.5.8, #891). min-h-6 rather than .hit-target, whose unlayered
  // minimums would beat a caller's larger touch size (Jobs' max-lg:min-h-11).
  let {
    checked = $bindable(false),
    onchange = undefined,
    native = false,
    size = 'sm',
    disabled = false,
    label = undefined,
    stopPropagation = false,
    title = undefined,
    class: className = '',
    ...rest
  } = $props()

  const SIZES = {
    sm: { track: 'w-9 h-5', thumb: 'w-4 h-4', on: 'translate-x-4' },
    md: { track: 'w-11 h-6', thumb: 'w-5 h-5', on: 'translate-x-5' },
  }
  let dims = $derived(SIZES[size] || SIZES.sm)
  // Sleek pill switch: the off track (switch-off) and on track (vault) both
  // clear 3:1 against card surfaces and their thumbs (switch-thumb / on-vault),
  // eliminating harsh dark outlines while keeping WCAG 2.2 AA in every theme.
  let trackClass = $derived(`switch-track relative inline-block shrink-0 ${dims.track} rounded-full transition-colors duration-200 ease-out ${checked
    ? 'bg-vault'
    : 'bg-switch-off'}`)
  let thumbClass = $derived(`absolute top-0.5 left-0.5 ${dims.thumb} rounded-full shadow-sm transition-transform duration-200 ease-[cubic-bezier(0.22,1,0.36,1)] ${checked
    ? `${dims.on} bg-on-vault`
    : 'bg-switch-thumb'}`)

  function toggle(/** @type {MouseEvent} */ e) {
    if (stopPropagation) e.stopPropagation()
    if (disabled) return
    const next = !checked
    if (onchange) onchange(next)
    else checked = next
  }
</script>

{#if native}
  <label {title} class="relative inline-flex items-center min-h-6 shrink-0 {disabled ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'} {className}">
    <input
      type="checkbox"
      bind:checked
      {disabled}
      aria-label={label}
      class="sr-only peer"
      onchange={(e) => onchange?.(e.currentTarget.checked)}
      {...rest}
    />
    <span aria-hidden="true" class={trackClass}><span class={thumbClass}></span></span>
  </label>
{:else}
  <button
    type="button"
    role="switch"
    aria-checked={checked}
    aria-label={label}
    {title}
    {disabled}
    onclick={toggle}
    class="relative inline-flex items-center min-h-6 shrink-0 cursor-pointer disabled:opacity-60 disabled:cursor-not-allowed {className}"
    {...rest}
  >
    <span aria-hidden="true" class={trackClass}><span class={thumbClass}></span></span>
  </button>
{/if}
