<script>
  /**
   * DrillTargetSelect – the Drill Target a container item's Restore Drills
   * replay its Database Dump into (#856), instead of a throwaway container.
   *
   * Props:
   * - name: container name, used in the accessible label
   * - kind: the item's database kind (postgres, mysql, ...)
   * - targets: the designated drill targets ({ container_name, db_kind })
   * - value: the stored drill_target, or ''
   * - onchange(next): the chosen container name, or null for the default
   * - loadError: why the targets could not be loaded, or ''; the stored
   *   choice is then kept untouched rather than shown as removed
   * - onretry(): loads the targets again
   */
  let { name, kind = '', targets = [], value = '', loadError = '', onretry = () => {}, onchange } = $props()

  // MySQL and MariaDB, and Redis and Valkey, replay each other's dumps.
  /** @type {Record<string, string>} */
  const FAMILY = { mariadb: 'mysql', valkey: 'redis' }
  /** @param {string} k */
  const family = (k) => FAMILY[k] || k

  const uid = $props.id()
  const usable = $derived(targets.filter((t) => !kind || family(t.db_kind) === family(kind)))
  const missing = $derived(value && !usable.some((t) => t.container_name === value))

  /** @param {Event & { currentTarget: HTMLSelectElement }} e */
  function choose(e) {
    const next = e.currentTarget.value
    onchange(next === '' ? null : next)
  }
</script>

{#if loadError}
  <div class="pl-6 space-y-1" role="alert">
    <p class="text-xs text-danger">
      The drill targets could not be loaded ({loadError}).{#if value} The drill target {value} is kept.{/if}
      <button type="button" class="underline text-text hover:text-vault-text max-lg:min-h-11" aria-label="Retry loading drill targets" onclick={() => onretry()}>Retry</button>
    </p>
  </div>
{:else if usable.length > 0 || value}
  <div class="pl-6 space-y-1">
    <label class="block text-xs text-text-muted" for="{uid}-target">Restore Drill target for {name}</label>
    <select
      id="{uid}-target"
      value={value || ''}
      onchange={choose}
      aria-describedby="{uid}-target-help"
      class="block w-full max-w-sm px-2.5 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11"
    >
      <option value="">A throwaway drill container (default)</option>
      {#each usable as t (t.container_name)}
        <option value={t.container_name}>{t.container_name}</option>
      {/each}
      {#if missing}
        <option value={value}>{value} (no longer a drill target)</option>
      {/if}
    </select>
    <p id="{uid}-target-help" class="text-xs {missing ? 'text-danger' : 'text-text-dim'}">
      {#if missing}
        {value} is no longer a drill target, so drills of this item are skipped. Choose another, or the default.
      {:else if value}
        Every Restore Drill of this item deletes the data in {value} and replays the backup into it.
      {:else}
        Drills replay the dump in a throwaway container with no network, removed afterwards.
      {/if}
    </p>
  </div>
{/if}
