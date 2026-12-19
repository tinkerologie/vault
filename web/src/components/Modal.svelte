<script>
  import { closeOnBackdropClick, modalDialog, provideModalFooter } from '../lib/dialog.js'
  import { ICONS } from '../lib/icons.js'

  // The only dialog implementation: everything modal composes this component.
  // With a `title` it renders the standard header and padded body. Without one,
  // the content owns its whole layout and names the dialog through `label` or
  // `labelledby`. A descendant marked `data-autofocus` takes initial focus.
  // An optional `footer` renders below the scroll body, so its actions stay in
  // view however long the content is (#883). Footer buttons sit outside any
  // form in the body: link a submit button with the native `form` attribute.
  // Content rendered inside the modal can supply the footer instead through
  // `modalFooter()` from lib/dialog.js; an explicit `footer` wins.
  // The panel and its body are positioned, so absolutely positioned content
  // (sr-only labels and inputs) stays inside the body's scroll box. Otherwise
  // it overflows the dialog, and scrollIntoView scrolls the dialog itself,
  // lifting the header and step tabs off screen (#948).
  /** @type {{
   *   show: boolean,
   *   title?: string,
   *   label?: string,
   *   labelledby?: string,
   *   describedby?: string,
   *   size?: 'default' | 'md' | 'lg',
   *   placement?: 'center' | 'top' | 'sheet',
   *   instant?: boolean,
   *   id?: string,
   *   onclose?: () => void,
   *   children?: import('svelte').Snippet,
   *   stepper?: import('svelte').Snippet,
   *   footer?: import('svelte').Snippet,
   * }} */
  let {
    show = false,
    title = '',
    label = undefined,
    labelledby = undefined,
    describedby = undefined,
    size = 'default',
    placement = 'center',
    instant = false,
    id = undefined,
    onclose = () => {},
    children,
    stepper,
    footer,
  } = $props()

  /** @type {import('svelte').Snippet | null} */
  let contentFooter = $state(null)
  provideModalFooter((snippet) => { contentFooter = snippet })
  const activeFooter = $derived(footer ?? contentFooter)

  const titleId = $props.id()
  const sizeClass = { default: 'max-w-lg', md: 'max-w-md', lg: 'max-w-2xl' }
  const isSheet = $derived(placement === 'sheet')
  // A sheet holds no work to lose, so tapping outside it can dismiss it.
  const backdropClose = $derived(isSheet ? () => onclose() : null)
</script>

{#if show}
  <dialog
    use:modalDialog={() => onclose()}
    use:closeOnBackdropClick={backdropClose}
    {id}
    class="vault-dialog"
    class:vault-dialog-top={placement === 'top'}
    class:vault-dialog-sheet={isSheet}
    class:vault-dialog-instant={instant}
    aria-label={label}
    aria-labelledby={title ? titleId : labelledby}
    aria-describedby={describedby}
  >
    <div class="vault-dialog-panel relative bg-surface-2 border border-border shadow-2xl w-full {sizeClass[size]} flex flex-col {instant ? '' : isSheet ? 'animate-sheet-up' : 'animate-panel-up'} {isSheet ? 'rounded-t-xl border-b-0 pb-[env(safe-area-inset-bottom)]' : 'rounded-xl mx-4'}" class:overflow-clip={!title}>
      {#if title}
        <div class="shrink-0 flex items-center justify-between px-6 py-4 border-b border-border">
          <h2 id={titleId} class="text-lg font-semibold text-text">{title}</h2>
          <button type="button" onclick={() => onclose()} class="text-text-muted hover:text-text transition-colors p-1 rounded-lg hover:bg-surface-3" aria-label="Close">
            <svg aria-hidden="true" class="w-5 h-5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.close}/></svg>
          </button>
        </div>
      {/if}
      {#if stepper}
        <div class="shrink-0 px-6 py-3 border-b border-border">
          {@render stepper()}
        </div>
      {/if}
      <div data-modal-body class={title ? 'relative min-h-0 px-6 py-4 overflow-y-auto overflow-x-hidden overscroll-contain flex-1' : 'flex flex-col min-h-0 flex-1 overscroll-contain'}>
        {@render children?.()}
      </div>
      {#if activeFooter}
        <div data-modal-footer class="shrink-0 px-6 py-4 border-t border-border bg-surface-2 {isSheet ? '' : 'rounded-b-xl'}">
          {@render activeFooter()}
        </div>
      {/if}
    </div>
  </dialog>
{/if}
