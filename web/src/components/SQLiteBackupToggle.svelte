<script>
  /**
   * SQLiteBackupToggle – per-item SQLite Online Backup switch (#791).
   *
   * On by default for a container that is kept running while it is backed up;
   * an opt-in for stopped containers and folder items.
   *
   * Props:
   * - name: item name, used in the accessible label
   * - itemType: 'container' or 'folder'
   * - settings: the item's parsed settings object
   * - onchange(value): true or false when it differs from the default, null to
   *   return to the default
   */
  let { name, itemType, settings = {}, onchange } = $props()

  let byDefault = $derived(itemType === 'container' && settings?.no_stop === true)
  let enabled = $derived(typeof settings?.sqlite_online_backup === 'boolean' ? settings.sqlite_online_backup : byDefault)

  /** @param {Event & { currentTarget: HTMLInputElement }} e */
  function toggle(e) {
    const value = e.currentTarget.checked
    onchange(value === byDefault ? null : value)
  }
</script>

<label class="flex items-start gap-2.5 py-1 cursor-pointer">
  <input
    type="checkbox"
    checked={enabled}
    onchange={toggle}
    aria-label="SQLite Online Backup for {name}"
    class="mt-0.5 w-4 h-4 rounded border-border bg-surface-3 text-vault-text focus:ring-2 focus:ring-vault/50"
  />
  <span class="text-xs">
    <span class="font-medium text-text">SQLite Online Backup</span>
    {#if byDefault}
      <span class="ml-1 text-text-dim">(on by default while the container keeps running)</span>
    {/if}
    <span class="block text-text-dim mt-0.5">
      Copies each SQLite database (.db, .sqlite, .sqlite3, .db3) with SQLite's own online backup, checks the copy with
      integrity_check, and stores that clean copy instead of the live files and their -wal and -shm companions. A
      database that cannot be copied or fails the check is backed up as-is and the run is marked as a Partial Backup.
    </span>
  </span>
</label>
