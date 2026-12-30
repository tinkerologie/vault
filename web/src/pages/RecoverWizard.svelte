<script>
  import { onDestroy } from 'svelte'
  import PasswordInput from '../components/PasswordInput.svelte'
  import { api } from '../lib/api.js'
  import { createStepFocus } from '../lib/dialog.js'
  import { navigate } from '../lib/router.svelte.js'
  import { recoverReplaceSummary, recoverReplacesExisting } from '../lib/risky-actions.js'
  import { formatBytes, formatDateTime } from '../lib/utils.js'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import StorageForm from '../components/StorageForm.svelte'
  import Toast from '../components/Toast.svelte'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import { ICONS } from '../lib/icons.js'
  import { cardClass } from '../lib/selectable.js'

  const STEPS = [
    { n: 1, label: 'Connect storage' },
    { n: 2, label: 'Backup Passphrase' },
    { n: 3, label: 'Restore' },
    { n: 4, label: 'Check paths' },
    { n: 5, label: 'Done' },
  ]

  let step = $state(1)
  let wizardRoot = $state(null)
  const trackStep = createStepFocus()
  $effect(() => trackStep(step, () => wizardRoot))
  let dest = $state(null)
  let backups = $state([])
  let noBackups = $state(false)
  let selected = $state(null)
  let passphrase = $state('')
  let showPass = $state(false)
  let verifying = $state(false)
  let passError = $state('')
  let restoring = $state(false)
  let confirmRestore = $state(false)
  let audit = $state(null)
  let remapDraft = $state({})
  let remapping = $state(false)
  let remapResults = $state(null)
  let summary = $state({ jobs: 0, storage: 0 })
  let lockedCredentials = $state(0)
  // Dedup destinations this server's vault.key cannot open yet (#451).
  let dedupResults = $state([])
  let dedupPass = $state('')
  let dedupUnlocking = $state(false)
  const lockedDedup = $derived(dedupResults.filter((r) => r.status.startsWith('locked_') || r.status === 'error'))
  const unlockedDedup = $derived(dedupResults.filter((r) => r.status === 'rewrapped'))

  // Re-seal dedup destinations with this server's key using the backup
  // passphrase. With no passphrase it only reports which are still locked.
  async function unlockDedup(pass) {
    dedupUnlocking = true
    try {
      const res = await api.rewrapDedupKeys(pass)
      dedupResults = res?.destinations || []
      if (pass && lockedDedup.length > 0) showToast('Some deduplicated backups are still locked — see below.', 'warning')
    } catch (e) {
      showToast(e.message || 'Checking deduplicated backups failed.', 'error')
    } finally {
      dedupUnlocking = false
    }
  }
  let toast = $state({ message: '', type: 'info', key: 0 })
  const showToast = (message, type = 'info') => (toast = { message, type, key: toast.key + 1 })

  // What this Vault holds BEFORE the wizard touches anything (step 1 creates
  // a destination) — the restore confirmation must not claim the settings are
  // "(empty)" when the wizard was opened on an already-configured Vault.
  // Null until known: a failed check must not pass for an empty Vault (#525).
  let current = $state(null)
  Promise.all([api.listJobs(), api.listStorage()])
    .then(([jobs, storage]) => (current = { jobs: (jobs || []).length, storage: (storage || []).length }))
    .catch(() => {})
  const replacesExisting = $derived(recoverReplacesExisting(current))
  const replaceSummary = $derived(selected && dest
    ? recoverReplaceSummary({ storageName: dest.name, path: selected.path, modified: selected.timestamp ? fmtWhen(selected.timestamp) : '' }, current)
    : { source: [], consequences: [] })

  const latestEncrypted = $derived(backups.length > 0 && backups[0].encrypted)
  const anyEncrypted = $derived(backups.some((b) => b.encrypted))
  const brokenEntries = $derived(audit ? audit.entries.filter((e) => !e.exists) : [])
  const remapError = (e) =>
    remapResults?.find((r) => r.kind === e.kind && r.id === e.id && !r.applied)?.error

  // What Step 1's dedup check found, shown while choosing a backup (#900).
  let dedupNotice = $state('')

  async function onDestinationSaved(saved, { dedupNotice: notice = '' } = {}) {
    noBackups = false
    // Back from a later step, the form updates the existing connection.
    if (saved.id === dest?.id) dest = saved
    let found
    try {
      found = await api.listDBBackups(saved.id)
    } catch (e) {
      // Transport/server failure is not "no backups found" — don't show the
      // _vault guidance for a timeout or 500; let the user retry.
      showToast(e.message || 'Could not list backups on this storage.', 'error')
      await discardConnection(saved)
      return
    }
    if (found.length === 0) {
      noBackups = true
      showToast("We couldn't find a Vault backup here. Look for a folder named _vault on your backup storage.", 'warning')
      await discardConnection(saved)
      return
    }
    if (left) {
      await discardConnection(saved)
      return
    }
    dest = saved
    dedupNotice = notice
    backups = found
    selected = backups[0]
    step = latestEncrypted ? 2 : 3
  }

  // A new connection that led to no backups is removed (its files are kept),
  // and the form stays as typed. The next Connect then saves a new connection
  // that is checked for deduplicated backups again: dedup_enabled is fixed
  // once saved, so updating this one would keep it from the wrong path (#900).
  // Removal is best effort; a leftover connection is still right for its path.
  async function discardConnection(saved) {
    if (saved.id === dest?.id) return
    await api.deleteStorage(saved.id).catch(() => {})
  }

  // Leaving before a restore starts removes the connection too (#1042). Once
  // one has started, the restored database decides which Destinations exist,
  // and the id can name another one.
  let left = false
  let restoreStarted = false
  onDestroy(() => {
    left = true
    if (dest && !restoreStarted) api.deleteStorage(dest.id).catch(() => {})
  })

  async function verifyPassword() {
    passError = ''
    verifying = true
    try {
      await api.restoreDB(dest.id, selected.path, passphrase, true)
      step = 3
    } catch (e) {
      passError = e.message || "That passphrase didn't match. Check for typos — this is the Backup Passphrase you set in Settings → Security on your old server."
    } finally {
      verifying = false
    }
  }

  function startRestore() {
    // A snapshot picked by hand can be encrypted even when the latest one
    // wasn't — route through the password step instead of failing later.
    if (selected.encrypted && !passphrase) {
      step = 2
      return
    }
    confirmRestore = true
  }

  async function doRestore() {
    restoring = true
    restoreStarted = true
    try {
      const restored = await api.restoreDB(dest.id, selected.path, selected.encrypted ? passphrase : '')
      lockedCredentials = restored?.locked_credentials || 0
      const [jobs, storage] = await Promise.all([
        api.listJobs().catch(() => []),
        api.listStorage().catch(() => []),
      ])
      summary = { jobs: jobs.length, storage: storage.length }
      await unlockDedup(passphrase)
      audit = await api.pathAudit().catch(() => null)
      step = 4
      showToast('Your settings are back.', 'success')
    } catch (e) {
      // A client-side timeout doesn't mean the server stopped — don't claim
      // nothing changed.
      showToast(e.message || 'The restore did not finish — check the Dashboard before retrying.', 'error')
    } finally {
      restoring = false
      confirmRestore = false
    }
  }

  async function applyRemap() {
    const updates = brokenEntries
      .filter((e) => remapDraft[`${e.kind}-${e.id}`])
      .map((e) => ({ kind: e.kind, id: e.id, job_id: e.job_id || 0, new_path: remapDraft[`${e.kind}-${e.id}`] }))
    if (updates.length === 0) {
      step = 5
      return
    }
    remapping = true
    try {
      const res = await api.pathRemap(updates)
      remapResults = res.results
      audit = await api.pathAudit().catch(() => audit)
      const failed = res.results.filter((r) => !r.applied)
      if (failed.length === 0) showToast('Paths updated.', 'success')
      else showToast(`${failed.length} path(s) could not be updated — see the rows below.`, 'warning')
    } catch (e) {
      showToast(e.message || 'Updating paths failed.', 'error')
    } finally {
      remapping = false
    }
  }

  function goBack() {
    if (step === 2) step = 1
    // passphrase is non-empty iff the password step was actually passed —
    // accurate even when a hand-picked encrypted snapshot routed through it.
    else if (step === 3) step = passphrase ? 2 : 1
    // No Back from step 4: the restore already ran (point of no return), and
    // re-restoring would silently discard just-applied path remaps.
  }

  function fmtWhen(ts) {
    const d = new Date(ts)
    const days = Math.round((Date.now() - d.getTime()) / 86400000)
    const rel = days <= 0 ? 'today' : days === 1 ? 'yesterday' : `${days} days ago`
    return `${formatDateTime(d)} (${rel})`
  }
</script>

<!-- The shared page frame supplies the padding, so the heading lines up with
     every other page (#699); only the reading width is capped here. -->
<div bind:this={wizardRoot} class="max-w-3xl">
  <h1 class="text-2xl font-bold text-text">Recover Vault</h1>
  <p class="text-sm text-text-muted mt-1 mb-6">
    Bring back your jobs, storage and history from a backup. You'll need access to your backup storage
    and your Backup Passphrase — nothing from the old server.
  </p>

  <!-- Step indicator -->
  <div class="flex items-center gap-2 mb-6">
    {#each STEPS as s (s.n)}
      <div class="flex items-center gap-2" aria-current={s.n === step ? 'step' : undefined}>
        <div class="w-7 h-7 rounded-full flex items-center justify-center text-xs font-bold transition-colors {s.n <= step ? 'bg-vault text-on-vault' : 'bg-surface-3 text-text-muted'}">
          {#if s.n < step}
            <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="3" d={ICONS.check}/></svg>
          {:else}
            {s.n}
          {/if}
        </div>
        <span class="text-xs font-medium {s.n === step ? 'text-text' : 'text-text-muted'} hidden sm:inline">{s.label}</span>
      </div>
      {#if s.n < 5}
        <div class="flex-1 h-px {s.n < step ? 'bg-vault' : 'bg-border'}"></div>
      {/if}
    {/each}
  </div>

  {#if dedupNotice && (step === 2 || step === 3)}
    <p class="text-sm text-text-muted mb-4" data-testid="recover-dedup-notice">{dedupNotice}</p>
  {/if}

  {#if step === 1}
    <div class="bg-surface-2 border border-border rounded-xl p-5">
      <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-1 outline-none">Connect the storage that holds your backups</h2>
      <p class="text-sm text-text-muted mb-4">
        Point Vault at the place your old server sent its backups — the same share, server or bucket
        you used before. Use "Test connection" to make sure it works before continuing.
      </p>
      <p class="text-sm text-text-muted mb-4" data-testid="recover-pbs-hint">
        Backups on a Proxmox Backup Server? It holds no Vault settings backup, so this wizard cannot use it. Add it on the
        <a href="#/storage" class="action-link text-vault-text hover:underline font-medium">Storage page</a>, with its keyfile if you used one, and choose Import there.
      </p>
      {#if noBackups}
        <div class="bg-warning/10 border border-warning/30 rounded-lg p-3 mb-4 text-sm text-text">
          We couldn't find a Vault backup on this storage. Look for a folder named
          <code class="font-mono">_vault</code> on your backup storage — that's where your settings
          backups live. Check the connection details below (especially the path) and press Connect again.
        </div>
      {/if}
      <!-- Remount the form once a destination exists so re-submitting updates it
           instead of creating a duplicate (StorageForm reads `initial` at mount). -->
      {#key dest?.id}
        <StorageForm
          initial={dest}
          recovery
          submitLabel="Connect"
          onsaved={onDestinationSaved}
          oncancel={() => navigate('/recovery')}
          ontoast={showToast}
        />
      {/key}
    </div>

  {:else if step === 2}
    <div class="bg-surface-2 border border-border rounded-xl p-5">
      <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-1 outline-none">Enter your Backup Passphrase</h2>
      <p class="text-sm text-text-muted mb-4">
        This is the Backup Passphrase you set when you turned on encryption on your old server
        (Settings → Security). It's the only thing you need from before.
      </p>
      <form onsubmit={(e) => { e.preventDefault(); if (passphrase && !verifying) verifyPassword() }}>
        <label for="recover-pass" class="block text-sm font-medium text-text-muted mb-1.5">Your Backup Passphrase</label>
        <PasswordInput id="recover-pass" bind:value={passphrase} bind:show={showPass}
          aria-invalid={passError ? 'true' : undefined}
          aria-describedby={passError ? 'recover-pass-error' : undefined}
          class="w-full px-3 py-2 bg-surface-3 border {passError ? 'border-danger' : 'border-border'} rounded-lg text-sm text-text placeholder-text-muted max-lg:min-h-11" />
        {#if passError}
          <p id="recover-pass-error" class="text-sm text-danger mt-2">{passError}</p>
        {/if}
        {#if verifying}
          <p class="text-sm text-text-muted mt-2">Checking your passphrase — this takes a few seconds by design.</p>
        {/if}
        <div class="flex items-center justify-between mt-5 pt-4 border-t border-border">
          <button type="button" class="btn btn-ghost" onclick={goBack}>Back</button>
          <button type="submit" class="btn btn-primary" disabled={!passphrase || verifying}>
            {#if verifying}<InlineSpinner /> Checking…{:else}Continue{/if}
          </button>
        </div>
      </form>
    </div>

  {:else if step === 3}
    <div class="bg-surface-2 border border-border rounded-xl p-5">
      <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-1 outline-none">Choose which backup to restore</h2>
      <p class="text-sm text-text-muted mb-4">
        The most recent backup is already selected — that's the right choice for almost everyone.
      </p>
      {#if !anyEncrypted}
        <p class="text-xs text-text-dim mb-4">
          These backups aren't encrypted, so no passphrase is needed. To encrypt future
          backups, set a Backup Passphrase in Settings → Security after you finish.
        </p>
      {/if}
      <fieldset class="space-y-2">
        <legend class="sr-only">Backups found on your storage</legend>
        {#each backups as b, i (b.path)}
          <label class="flex items-start gap-3 p-3 rounded-lg border cursor-pointer transition-colors
            {cardClass(selected === b)}">
            <input type="radio" name="recover-snapshot" class="accent-vault mt-1" value={b} bind:group={selected} />
            <span class="min-w-0">
              <span class="block text-sm font-medium text-text">{i === 0 ? 'Most recent backup' : fmtWhen(b.timestamp)}</span>
              <span class="block text-xs text-text-muted mt-0.5 truncate">{b.name} · {formatBytes(b.size)}{b.encrypted ? ' · encrypted' : ''}</span>
            </span>
          </label>
        {/each}
      </fieldset>

      {#if confirmRestore && !replacesExisting}
        <div class="bg-warning/10 border border-warning/30 rounded-lg p-4 mt-4">
          <p class="text-sm text-text mb-3">
            This replaces this Vault's current (empty) settings
            with the backup
            {selected === backups[0] ? 'from your most recent backup' : `from ${formatDateTime(selected.timestamp)}`}.
            Your backed-up files on storage are not touched.
          </p>
          <div class="flex items-center gap-3">
            <button type="button" class="btn btn-primary" disabled={restoring} onclick={doRestore}>
              {#if restoring}<InlineSpinner /> Restoring…{:else}Yes, restore my settings{/if}
            </button>
            <button type="button" class="btn btn-ghost" disabled={restoring} onclick={() => (confirmRestore = false)}>Cancel</button>
          </div>
        </div>
      {/if}

      <div class="flex items-center justify-between mt-5 pt-4 border-t border-border">
        <button type="button" class="btn btn-ghost" onclick={goBack}>Back</button>
        {#if !confirmRestore || replacesExisting}
          <button type="button" class="btn btn-primary" disabled={!selected} onclick={startRestore}>Restore this backup</button>
        {/if}
      </div>
    </div>

  {:else if step === 4}
    {#if unlockedDedup.length > 0 || lockedDedup.length > 0}
      <div class="bg-surface-2 border border-border rounded-xl p-5 mb-4">
        <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-1 outline-none">Deduplicated backups</h2>
        {#each unlockedDedup as r (r.storage_id)}
          <p class="text-sm text-success">✓ {r.name}: unlocked with your Backup Passphrase.</p>
        {/each}
        {#if lockedDedup.length > 0}
          <p class="text-sm text-text-muted mt-2 mb-2">
            These were made by a server with a different vault.key. Enter the Backup Passphrase that was set when they ran,
            or copy the original vault.key to /boot/config/plugins/vault/ and restart Vault.
          </p>
          <ul class="text-sm mb-3">
            {#each lockedDedup as r (r.storage_id)}
              <li><span class="text-text font-medium">{r.name}</span> <span class="text-text-muted">— {r.error || r.status}</span></li>
            {/each}
          </ul>
          <form class="flex items-center gap-2" onsubmit={(e) => { e.preventDefault(); if (dedupPass && !dedupUnlocking) unlockDedup(dedupPass) }}>
            <label class="sr-only" for="dedup-pass">Backup Passphrase</label>
            <div class="flex-1 min-w-0">
              <PasswordInput id="dedup-pass" bind:value={dedupPass}
                class="w-full px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11" />
            </div>
            <button type="submit" class="btn btn-primary" disabled={!dedupPass || dedupUnlocking}>
              {#if dedupUnlocking}<InlineSpinner />{/if} Unlock
            </button>
          </form>
        {/if}
      </div>
    {/if}
    <div class="bg-surface-2 border border-border rounded-xl p-5">
      <h2 data-step-heading tabindex="-1" class="text-base font-semibold text-text mb-1 outline-none">Check your folder paths</h2>
      {#if audit === null}
        <p class="text-sm text-text-muted mb-4">
          We couldn't check your paths automatically. If a backup fails later, review the paths in
          Jobs and Storage.
        </p>
        <div class="flex items-center justify-end pt-4 border-t border-border">
          <button type="button" class="btn btn-primary" onclick={() => (step = 5)}>Continue</button>
        </div>
      {:else if brokenEntries.length === 0}
        <p class="text-sm text-success mb-4">✓ All your configured paths exist on this server. Nothing to fix.</p>
        <div class="flex items-center justify-end pt-4 border-t border-border">
          <button type="button" class="btn btn-primary" onclick={() => (step = 5)}>Continue</button>
        </div>
      {:else}
        <p class="text-sm text-text-muted mb-4">
          Your old server had different drives or shares. These paths from your backup don't exist
          here — pick where they live now, or skip and fix them later in Jobs/Storage.
        </p>
        <datalist id="path-candidates">
          {#each audit.candidates as c (c)}
            <option value={c}></option>
          {/each}
        </datalist>
        <div class="space-y-3">
          {#each brokenEntries as e (`${e.kind}-${e.id}`)}
            <div class="bg-surface-3 border border-border rounded-lg p-4">
              <div class="text-xs font-medium text-text-muted">{e.kind === 'storage' ? 'Storage destination' : 'Backup folder'}</div>
              <div class="text-sm font-medium text-text">{e.name}</div>
              <div class="text-xs text-text-dim line-through font-mono mt-1">{e.path}</div>
              <label class="sr-only" for={`remap-${e.kind}-${e.id}`}>New path for {e.name}</label>
              <input id={`remap-${e.kind}-${e.id}`} type="text" list="path-candidates"
                bind:value={remapDraft[`${e.kind}-${e.id}`]}
                placeholder="New path, e.g. /mnt/user/…"
                class="w-full mt-2 px-3 py-2 bg-surface-2 border border-border rounded-lg text-sm text-text font-mono placeholder-text-muted max-lg:min-h-11" />
              {#if remapError(e)}
                <p class="text-xs text-danger mt-1">{remapError(e)}</p>
              {/if}
            </div>
          {/each}
        </div>
        <div class="flex items-center justify-end gap-3 mt-5 pt-4 border-t border-border">
          <button type="button" class="btn btn-secondary" disabled={remapping} onclick={() => (step = 5)}>Skip for now</button>
          <button type="button" class="btn btn-primary" disabled={remapping} onclick={applyRemap}>
            {#if remapping}<InlineSpinner /> Updating…{:else}Update paths{/if}
          </button>
        </div>
      {/if}
    </div>

  {:else if step === 5}
    <div class="bg-surface-2 border border-border rounded-xl p-8 text-center">
      <div class="text-4xl mb-3" aria-hidden="true">🎉</div>
      <h2 data-step-heading tabindex="-1" class="text-xl font-bold text-text mb-2 outline-none">Vault is back</h2>
      <p class="text-sm text-text-muted max-w-md mx-auto mb-6">
        Recovered {summary.jobs} job(s) and {summary.storage} storage destination(s).
        To bring files, containers or VMs back, use the normal Restore page. And store your Backup
        Passphrase somewhere safe off this server — it's the one thing recovery always needs.
      </p>
      {#if lockedCredentials > 0}
        <p class="text-sm text-warning max-w-md mx-auto mb-6" role="alert">
          {lockedCredentials} destination(s) or replication source(s) were sealed with the old server's vault.key.
          Restore that file and restart Vault, or enter their credentials again on the Storage and Replication pages.
        </p>
      {/if}
      <div class="flex items-center justify-center gap-3">
        <a href="#/restore" class="btn btn-primary">Go to Restore</a>
        <a href="#/" class="btn btn-secondary">Go to Dashboard</a>
      </div>
    </div>
  {/if}
</div>

<ConfirmDialog
  show={confirmRestore && replacesExisting}
  title="Replace Vault Database"
  message="This replaces this Vault's current settings with the selected backup."
  source={replaceSummary.source}
  consequences={replaceSummary.consequences}
  confirmWord="REPLACE"
  confirmLabel="Replace Database"
  busyLabel="Replacing…"
  busy={restoring}
  onconfirm={doRestore}
  oncancel={() => (confirmRestore = false)}
/>

<Toast message={toast.message} type={toast.type} key={toast.key} />
