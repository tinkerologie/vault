<script>
  // Guided Flash Restore Checklist (#797): what to check before a rebuilt or
  // restored boot drive starts the array.
  /** @type {{ disableAutostart?: boolean }} */
  let { disableAutostart = true } = $props()
  const uid = $props.id()
</script>

<section aria-labelledby="{uid}-title" class="bg-surface-1 border border-border rounded-lg p-4" data-flash-checklist>
  <h4 id="{uid}-title" class="text-sm font-semibold text-text">Guided Flash Restore Checklist</h4>
  <ol class="mt-2 space-y-2 text-xs text-text-muted list-decimal list-outside pl-4">
    <li data-check="super-dat">
      <span class="font-medium text-text">Check your disk assignments before starting the array.</span>
      <code class="font-mono">config/super.dat</code> records which drive was in each parity and data slot when the backup ran.
      If you have replaced, added or moved a drive since, it is out of date. Open Unraid's <span class="font-medium text-text">Main</span> tab and
      confirm every parity and data slot shows the right drive before you start the array. Starting with a parity drive in a data slot can
      overwrite your data.
    </li>
    <li data-check="start-array">
      <span class="font-medium text-text">Keep the array from starting on its own.</span>
      {#if disableAutostart}
        Vault sets <code class="font-mono">startArray="no"</code> in <code class="font-mono">config/disk.cfg</code> in what you download or
        extract, so the array waits for you after the first boot. Your Restore Point is not changed.
      {:else}
        The safeguard is off: <code class="font-mono">config/disk.cfg</code> is kept as backed up, so the array may start on the first boot
        with the old assignments. Turn the safeguard back on unless you are sure every drive is unchanged.
      {/if}
    </li>
    <li data-check="licence">
      <span class="font-medium text-text">Move your licence key to a new flash drive.</span>
      The Unraid licence is tied to the flash drive's GUID. On a replacement drive, go to
      <span class="font-medium text-text">Tools → Registration → Replace key</span> to transfer it.
    </li>
  </ol>
</section>
