<script>
  /**
   * DrillImageInput – a container item's custom Restore Drill image (#855).
   *
   * Empty means the drill uses the image the backup recorded. A chosen image
   * must already be on the server (Vault never downloads one) and be an
   * image of the dump's database; the drill checks both and says why when it
   * cannot use it.
   *
   * Props:
   * - name: container name, used in the accessible label
   * - kind: the database kind (postgres, mysql, ...)
   * - value: the stored drill_image, or ''
   * - onchange(next): the trimmed image name, or null to clear it
   * - onvalidity(valid): told as the text is typed whether it is an image
   *   name, so the Job can refuse to save while it is not
   */
  import { onDestroy, onMount } from 'svelte'
  let { name, kind = '', value = '', onchange, onvalidity } = $props()

  const LABELS = { postgres: 'PostgreSQL', mysql: 'MySQL', mariadb: 'MariaDB', mongodb: 'MongoDB', redis: 'Redis', valkey: 'Valkey' }
  // The same shape the server accepts (engine.ValidateDrillImageRef).
  const REF = /^[A-Za-z0-9][A-Za-z0-9._\-/:@]{0,254}$/

  const uid = $props.id()
  let text = $derived(value || '')
  const trimmed = $derived(text.trim())
  const valid = $derived(trimmed === '' || REF.test(trimmed))
  const engine = $derived(LABELS[kind] || 'database')

  onMount(() => {
    onvalidity?.(valid)
  })
  onDestroy(() => {
    onvalidity?.(true)
  })

  function check(e) {
    const next = e.currentTarget.value.trim()
    onvalidity?.(next === '' || REF.test(next))
  }

  function commit(e) {
    const next = e.currentTarget.value.trim()
    if (next !== '' && !REF.test(next)) return
    onchange(next === '' ? null : next)
  }
</script>

<div class="pl-6 space-y-1">
  <label class="block text-xs text-text-muted" for="{uid}-image">Restore Drill image for {name} (optional)</label>
  <input
    id="{uid}-image"
    type="text"
    autocomplete="off"
    spellcheck="false"
    placeholder="Image the backup recorded"
    bind:value={text}
    oninput={check}
    onchange={commit}
    aria-invalid={!valid}
    aria-describedby="{uid}-image-help"
    class="block w-full max-w-sm px-2.5 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text font-mono max-lg:min-h-11"
  />
  <p id="{uid}-image-help" class="text-xs {valid ? 'text-text-dim' : 'text-danger'}">
    {#if valid}
      A Restore Drill replays this item's dump in this image instead of the one the backup recorded. It must already be on this server, as Vault never downloads one, and be a {engine} image. It runs with no network, like every drill.
    {:else}
      Use an image name such as postgres:16, or an image ID.
    {/if}
  </p>
</div>
