<script>
  import { ICONS } from '../lib/icons.js'
  // The Dashboard's one surface for a daemon it can't reach (#885), such as the
  // Unraid proxy's 502. It says what happened in plain words, how to check the
  // service on Unraid, and offers Retry instead of a raw status code.
  /** @type {{ onretry: () => unknown }} */
  let { onretry } = $props()

  let retrying = $state(false)
  async function retry() {
    retrying = true
    try { await onretry() } finally { retrying = false }
  }
</script>

<section aria-labelledby="daemon-outage-title" data-daemon-outage class="bg-danger/10 border border-danger/30 rounded-xl px-4 py-4 mb-4 flex flex-wrap items-start gap-x-4 gap-y-3">
  <div class="flex items-start gap-3 min-w-0 flex-[1_1_18rem]">
    <svg aria-hidden="true" class="w-5 h-5 shrink-0 mt-0.5 text-danger" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.error}/></svg>
    <div class="min-w-0 break-words space-y-1">
      <h2 id="daemon-outage-title" class="text-base font-semibold text-text">Vault's service isn't responding</h2>
      <p class="text-sm text-text-muted">The Dashboard can't reach the Vault service on this server, so it can't show your backup status right now.</p>
      <p class="text-sm text-text-muted">On Unraid, open <strong class="text-text">Settings → Utilities → Vault</strong> and check its status. Press <strong class="text-text">Start</strong> if it's stopped, or <strong class="text-text">Restart</strong> if it's running, then retry.</p>
    </div>
  </div>
  <button type="button" onclick={retry} disabled={retrying} class="btn btn-primary shrink-0 min-h-[44px] sm:min-h-[36px] disabled:opacity-50 disabled:cursor-not-allowed">
    {retrying ? 'Retrying…' : 'Retry'}
  </button>
</section>
