<script>
  import { onMount, tick } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'
  import { api, isReplicaMode } from '../lib/api.js'
  import { formatBytes, formatDate, formatInt, relTime } from '../lib/utils.js'
  import { classifyProtection, ignoredNotFoundNote, protectedPercent, protectionDot } from '../lib/protection.js'
  import { SERVER_KEY_HREF } from '../lib/backupStatus.js'
  import Spinner from '../components/Spinner.svelte'
  import LoadError from '../components/LoadError.svelte'
  import RecoveryKitExport from '../components/RecoveryKitExport.svelte'
  import OffsiteCopyWarning from '../components/OffsiteCopyWarning.svelte'
  import SetupChecklist from '../components/SetupChecklist.svelte'
  import { getSubpath, onBeforeLeave } from '../lib/router.svelte.js'
  import { guardUnload } from '../lib/unsaved.js'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import RestoreDrillsCard from '../components/RestoreDrillsCard.svelte'
  import RestoreDrillSettings from '../components/RestoreDrillSettings.svelte'
  import DrillTargets from '../components/DrillTargets.svelte'
  import { ICONS } from '../lib/icons.js'

  let loading = $state(true)
  let retrying = $state(false)
  let plan = $state(null)
  let error = $state('')
  // The health summary decides each item's protection, as on the Dashboard
  // (#708). Null when it failed: readiness is then unknown, never 100%.
  let summary = $state(null)
  let summaryFailed = $state(false)
  let containers = $state([])
  let vms = $state([])
  let folders = $state([])
  let available = $state({ containers: false, vms: false, folders: false })
  let expandedSteps = new SvelteSet()
  /** @type {Record<string, string>} */
  let settings = $state({})
  let keyAcknowledging = $state(false)
  let keyAckError = $state('')

  async function load() {
    try {
      const [p, cRes, vRes, fRes, sett, hSummary] = await Promise.all([
        api.getRecoveryPlan(),
        api.listContainers().catch(() => ({ items: [], available: false })),
        api.listVMs().catch(() => ({ items: [], available: false })),
        api.listFolders().catch(() => ({ items: [], available: false })),
        api.getSettings().catch(() => ({})),
        api.getHealthSummary().catch(() => null),
      ])
      plan = p
      containers = cRes.items || []
      vms = vRes.items || []
      folders = fRes.items || []
      available = { containers: cRes.available !== false, vms: vRes.available !== false, folders: fRes.available !== false }
      settings = sett || {}
      summary = hSummary
      summaryFailed = !hSummary
      error = ''
    } catch (e) {
      error = e.message || 'Failed to load the recovery plan'
    } finally {
      loading = false
    }
  }

  async function retry() {
    retrying = true
    try { await load() } finally { retrying = false }
  }

  // '#/recovery/setup-checklist' opens the Setup Readiness Checklist and
  // '#/recovery/dr-kit' (its kit step) goes to the Disaster Recovery Kit (#789).
  // '#/recovery/drills' (step 6) goes to the Restore Drills card (#795).
  // '#/recovery/overview' and '#/recovery/drill-settings' are the page's
  // other sections (#855).
  const RECOVERY_ANCHORS = new Set(['setup-checklist', 'dr-kit', 'drills', 'overview', 'drill-settings'])
  const anchor = RECOVERY_ANCHORS.has(getSubpath()) ? getSubpath() : ''
  let loaded = $state(false)

  async function scrollTo(id) {
    await tick()
    const reduce = window.matchMedia?.('(prefers-reduced-motion: reduce)').matches
    document.getElementById(id)?.scrollIntoView?.({ block: 'start', behavior: reduce ? 'auto' : 'smooth' })
  }

  onMount(async () => {
    await load()
    loaded = true
  })

  // The section links change the sub-route without remounting the page.
  $effect(() => {
    const sub = getSubpath()
    if (loaded && RECOVERY_ANCHORS.has(sub)) scrollTo(sub)
  })

  // The Restore Drills switch changes what the card offers and whether the
  // checklist has step 6, so both are read again without remounting the card
  // (#860).
  let drillsVersion = $state(0)
  let limitsDirty = $state(false)
  let scheduleDirty = $state(false)
  let hasUnsavedDrillChanges = $derived(!isReplicaMode() && (limitsDirty || scheduleDirty))
  let discardMessage = $derived(
    limitsDirty && scheduleDirty
      ? 'Unsaved Restore Drill limits and schedule changes will be lost.'
      : scheduleDirty
        ? 'Unsaved Restore Drill schedule changes will be lost.'
        : 'Unsaved Restore Drill limits will be lost.',
  )

  let answerLeave = $state(null)
  function confirmLeave() {
    if (!hasUnsavedDrillChanges) return true
    return new Promise((resolve) => {
      answerLeave = (ok) => {
        answerLeave = null
        resolve(ok)
      }
    })
  }
  $effect(() => {
    const stopUnload = guardUnload(() => hasUnsavedDrillChanges)
    const stopLeave = onBeforeLeave(confirmLeave)
    return () => { stopUnload(); stopLeave() }
  })

  async function afterDrillSettings(next) {
    if (next) settings = { ...settings, ...next }
    drillsVersion++
    await refreshSummary()
  }

  const enabled = $derived({
    containers: settings.container_backup_enabled !== 'false',
    vms: settings.vm_backup_enabled !== 'false',
    folders: settings.folder_backup_enabled !== 'false',
    flash: settings.flash_backup_enabled !== 'false',
  })
  const protection = $derived(classifyProtection({ summary, discovered: { containers, vms, folders }, available, enabled }))
  const counts = $derived(protection.counts)
  const readinessPct = $derived(protectedPercent(counts))
  const allProtected = $derived(protection.known && counts.total > 0 && counts.protected === counts.total)
  const unprotectedItems = $derived(protection.items.filter(it => it.state === 'unprotected'))
  const pendingItems = $derived(protection.items.filter(it => it.state === 'pending'))
  const ignoredItems = $derived(protection.ignored)
  // Ignored Items whose container or VM is gone are not counted, but Settings
  // lists them, so the Ignored section names them (#929).
  const ignoredNotFoundCount = $derived(protection.ignoredNotFound.length)
  let showIgnoredItems = $state(false)
  let unignoringKey = $state('')
  let unignoreError = $state('')
  const ringColor = $derived(!protection.known || counts.total === 0 ? 'var(--color-border)' : allProtected ? 'var(--color-success)' : readinessPct >= 50 ? 'var(--color-warning)' : 'var(--color-danger)')
  const serverKeyAtRisk = $derived(Boolean(summary?.server_key_at_risk))
  const noOffsiteCopy = $derived(Boolean(summary?.no_offsite_copy))
  const needsAttention = $derived(protection.known && (counts.unprotected + counts.pending + counts.outOfDate > 0))
  // An unprotected Flash Drive is its own "Before you need it" item (#796,
  // #918), so the generic unprotected line counts only the other items.
  const flashUnprotected = $derived(protection.known ? (protection.groups?.flash ?? []).filter((it) => it.state === 'unprotected').length : 0)
  const otherUnprotected = $derived(counts.unprotected - flashUnprotected)

  const plural = (n, one, many = `${one}s`) => `${formatInt(n)} ${n === 1 ? one : many}`

  function readinessText() {
    if (!protection.known) return "Vault couldn't load protection status, so readiness is unknown."
    if (counts.total === 0 && counts.ignored > 0) return 'No tracked workloads. All currently discovered items are ignored.'
    if (counts.total === 0) return 'No items to protect yet. Add containers, VMs, or folders to a backup job to get started.'
    if (allProtected) return 'All items are protected and up to date.'
    return `${formatInt(counts.protected)} of ${plural(counts.total, 'item')} protected and up to date.`
  }

  async function unignoreItem(it) {
    if (isReplicaMode() || unignoringKey) return
    unignoringKey = it.key
    unignoreError = ''
    try {
      await api.removeIgnoredItem(it.type, it.name)
      await refreshSummary()
    } catch (e) {
      unignoreError = e.message || `Could not un-ignore ${it.name}`
    } finally {
      unignoringKey = ''
    }
  }

  // vault.key is the only key to deduplicated backups (#714). Downloading it in
  // Settings clears this; so does confirming a copy is kept somewhere else.
  async function acknowledgeServerKey() {
    keyAcknowledging = true
    keyAckError = ''
    try {
      await api.acknowledgeServerKey()
      summary = await api.getHealthSummary()
    } catch (e) {
      keyAckError = e.message || 'Could not save'
    } finally {
      keyAcknowledging = false
    }
  }

  // An export records dr_kit_exported_at, and one with vault.key also clears
  // server_key_at_risk (#784), so both are read again.
  async function afterKitExport() {
    const [sett, hSummary] = await Promise.all([
      api.getSettings().catch(() => null),
      api.getHealthSummary().catch(() => null),
    ])
    if (sett) settings = sett
    if (hSummary) summary = hSummary
  }

  // After the No Offsite Copy acknowledgement changes (#785).
  async function refreshSummary() {
    summary = await api.getHealthSummary().catch(() => summary)
  }

  function toggleStep(step) {
    if (expandedSteps.has(step)) expandedSteps.delete(step)
    else expandedSteps.add(step)
  }

  function stepItemState(item) {
    if (!item.has_restore_point) return 'pending'
    return item.out_of_date ? 'out_of_date' : 'protected'
  }

  const STEP_STATUS = {
    ready: { label: 'Ready', cls: 'text-success', path: ICONS.check },
    warning: { label: 'Needs attention', cls: 'text-warning', path: ICONS.warning },
    not_available: { label: 'Not available', cls: 'text-danger', path: ICONS.close },
  }
  const stepStatus = (status) => STEP_STATUS[status] ?? STEP_STATUS.not_available
  const TYPE_TAGS = { container: 'Container', vm: 'VM', folder: 'Folder' }
</script>

<div>
  <div class="mb-6">
    <h1 class="text-2xl font-bold text-text">Disaster Recovery</h1>
    <p class="text-sm text-text-muted mt-1">Your disaster recovery plan – what to do if your server dies.</p>
  </div>

  <nav aria-label="On this page" class="mb-6 flex flex-wrap gap-x-4 gap-y-1 text-sm">
    <a href="#/recovery/overview" class="hit-target text-vault-text hover:underline">Overview</a>
    <a href="#/recovery/drills" class="hit-target text-vault-text hover:underline">Restore Drills</a>
    <a href="#/recovery/drill-settings" class="hit-target text-vault-text hover:underline">Drill settings</a>
  </nav>

  <div id="overview" class="scroll-mt-4"></div>

  <!-- Recover Vault is the page's one primary action, placed after the steps
       it carries out; the kit is preparation, so its button is secondary
       (#918). Both stay available while the plan loads or fails. -->
  {#snippet recoverActions()}
    <div class="bg-surface-2 border border-border rounded-xl p-4 mb-6 flex flex-col sm:flex-row sm:items-center gap-3" data-recover-vault>
      <div class="flex-1">
        <h2 class="text-sm font-medium text-text">Recovering after a server rebuild?</h2>
        <p class="text-xs text-text-muted">
          The Recover Vault wizard reconnects your backup storage and restores your settings step by step.
        </p>
      </div>
      <a href="#/recover" class="btn btn-primary shrink-0 text-center">Recover Vault</a>
    </div>

    {#if !isReplicaMode()}
      <RecoveryKitExport exportedAt={settings.dr_kit_exported_at || ''} onexported={afterKitExport} />
    {/if}
  {/snippet}

  {#if loading}
    <Spinner text="Loading recovery plan..." />
    {@render recoverActions()}
  {:else if error}
    <LoadError title="Couldn't load the recovery plan" message={error} onretry={retry} {retrying} />
    {@render recoverActions()}
  {:else if plan}
    {#if !isReplicaMode() && summary?.setup_checklist}
      <SetupChecklist checklist={summary.setup_checklist} variant="recovery" open={anchor === 'setup-checklist'} onchange={refreshSummary} />
    {/if}

    <!-- Readiness Hero -->
    <div class="bg-surface-2 border border-border rounded-xl p-6 mb-8" data-readiness>
      <div class="flex items-center gap-6">
        <div class="relative w-20 h-20 shrink-0">
          <svg aria-hidden="true" viewBox="0 0 100 100" class="w-full h-full -rotate-90">
            <circle cx="50" cy="50" r="40" fill="none" stroke="var(--color-border)" stroke-width="8" />
            <circle cx="50" cy="50" r="40" fill="none"
              stroke={ringColor}
              stroke-width="8" stroke-linecap="round"
              stroke-dasharray={2 * Math.PI * 40} stroke-dashoffset={2 * Math.PI * 40 * (1 - (protection.known ? readinessPct : 0) / 100)}
              class="transition-all duration-1000" />
          </svg>
          <div class="absolute inset-0 flex items-center justify-center">
            <span class="text-lg font-bold text-text tabular-nums">{!protection.known ? '—' : counts.total === 0 ? (counts.ignored > 0 ? '0%' : '—') : `${readinessPct}%`}</span>
          </div>
        </div>
        <div class="min-w-0">
          <h2 class="text-lg font-semibold text-text">Recovery Readiness</h2>
          <p class="text-sm text-text-muted mt-1">{readinessText()}</p>
          {#if needsAttention}
            <p class="text-sm mt-1 flex flex-wrap gap-x-3 tabular-nums">
              {#if counts.outOfDate > 0}<span class="text-warning">{formatInt(counts.outOfDate)} out of date</span>{/if}
              {#if counts.pending > 0}<span class="text-info">{formatInt(counts.pending)} pending first backup</span>{/if}
              {#if counts.unprotected > 0}<span class="text-danger">{formatInt(counts.unprotected)} unprotected</span>{/if}
            </p>
          {/if}
          <p class="text-xs text-text-dim mt-1 tabular-nums">
            {plural(counts.total, 'item')} tracked{#if plan.server_info?.vault_version}{` · Vault v${plan.server_info.vault_version}`}{/if}
          </p>
        </div>
      </div>
      {#if summaryFailed}
        <div class="mt-4"><LoadError compact title="Couldn't load protection status" onretry={retry} {retrying} /></div>
      {/if}
    </div>

    <!-- Checklist: what to fix before disaster strikes -->
    {#if serverKeyAtRisk || noOffsiteCopy || needsAttention || plan.warnings?.length > 0}
      <div class="bg-warning/10 border border-warning/30 rounded-xl p-4 mb-8" data-recovery-checklist>
        <h2 class="text-sm font-semibold text-warning mb-2">Before you need it</h2>
        <ul class="space-y-2">
          {#if serverKeyAtRisk}
            <li class="text-sm text-text" data-server-key-caution>
              <p class="font-medium">Save a copy of vault.key</p>
              <p class="text-xs text-text-muted mt-0.5">Vault has not confirmed that a Backup Passphrase opens all your deduplicated backups, so vault.key can be the only way, and it lives on the flash drive this server would lose. A Backup Passphrase counts from the next backup to each deduplicated Destination.</p>
              <div class="flex flex-wrap items-center gap-3 mt-1.5">
                <a href="#{SERVER_KEY_HREF}" class="hit-target text-xs text-vault-text hover:underline font-medium">Download vault.key in Settings →</a>
                <button type="button" onclick={acknowledgeServerKey} disabled={keyAcknowledging} class="hit-target text-xs font-medium text-text-muted hover:text-text underline disabled:opacity-50">
                  {keyAcknowledging ? 'Saving…' : 'I keep a copy elsewhere'}
                </button>
                {#if keyAckError}<span class="text-xs text-danger" role="alert">{keyAckError}</span>{/if}
              </div>
            </li>
          {/if}
          {#if noOffsiteCopy}
            <li class="text-sm text-text"><OffsiteCopyWarning {summary} onchange={refreshSummary} /></li>
          {/if}
          {#if flashUnprotected > 0}
            <li class="text-sm text-text" data-flash-unprotected>
              <p class="font-medium">Your flash drive is not backed up</p>
              <p class="text-xs text-text-muted mt-0.5">
                The USB Database Shadow keeps Vault's own database only. Your array assignments, licence key and plugin settings live in
                <code class="font-mono">/boot/config</code>, and a new flash drive needs them.
              </p>
              <a href="#/jobs" class="action-link hit-target mt-1.5 text-xs text-vault-text hover:underline font-medium">Add the Flash Drive to a backup job →</a>
            </li>
          {/if}
          {#if protection.known && otherUnprotected > 0}
            <li class="text-xs text-text-muted">• {plural(otherUnprotected, flashUnprotected > 0 ? 'other item is' : 'item is', flashUnprotected > 0 ? 'other items are' : 'items are')} not in any backup job</li>
          {/if}
          {#if protection.known && counts.pending > 0}
            <li class="text-xs text-text-muted">• {plural(counts.pending, 'item is', 'items are')} waiting for a first backup</li>
          {/if}
          {#if protection.known && counts.outOfDate > 0}
            <li class="text-xs text-text-muted">• {plural(counts.outOfDate, 'item is', 'items are')} out of date: the newest backup is older than the job's schedule allows</li>
          {/if}
          {#each (plan.warnings || []).slice(0, 10) as w, i (i)}
            <li class="text-xs text-text-muted">• {w}</li>
          {/each}
        </ul>
        {#if protection.known && otherUnprotected > 0}
          <a href="#/jobs" class="action-link hit-target mt-3 text-xs text-vault-text hover:underline font-medium">
            Configure backup jobs →
          </a>
        {/if}
      </div>
    {/if}

    {#if !noOffsiteCopy && summary?.offsite_copy?.acknowledged}
      <div class="mb-6"><OffsiteCopyWarning {summary} showAcknowledged onchange={refreshSummary} /></div>
    {/if}

    <!-- Recovery Steps: the plan itself, ahead of drills and settings (#918). -->
    {#if plan.steps?.length > 0}
      <h2 class="text-base font-semibold text-text mb-3">Recovery steps</h2>
    {/if}
    <div class="space-y-4 mb-8">
      {#each (plan.steps || []) as step (step.step)}
        {@const status = stepStatus(step.status)}
        {@const expandable = step.items?.length > 0}
        {@const expanded = expandedSteps.has(step.step)}
        <div class="bg-surface-2 border border-border rounded-xl overflow-hidden">
          <!-- A native button inside the heading keeps the step in heading
               navigation and exposes its expanded state (#692). Its ::after
               stretches over the row, so the whole row still toggles. -->
          <div class="relative px-5 py-4 flex items-center gap-4">
            <div class="w-8 h-8 rounded-full flex items-center justify-center text-sm font-bold shrink-0 tabular-nums {step.status === 'ready' ? 'bg-success/15 text-success' : 'bg-warning/15 text-warning'}" aria-hidden="true">
              {step.step}
            </div>
            <div class="flex-1 min-w-0">
              <div class="flex items-center gap-2 flex-wrap">
                <h3 class="text-sm font-semibold text-text">
                  {#if expandable}
                    <button type="button" onclick={() => toggleStep(step.step)} aria-expanded={expanded} aria-controls="recovery-step-{step.step}"
                      class="text-left after:absolute after:inset-0 after:content-['']">
                      {step.title}
                    </button>
                  {:else}
                    {step.title}
                  {/if}
                </h3>
                <span class="inline-flex items-center gap-1 text-xs {status.cls}">
                  <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={status.path}/></svg>
                  {status.label}
                </span>
              </div>
              <p class="text-xs text-text-muted mt-0.5">{step.description}</p>
            </div>
            {#if step.total_size}
              <span class="text-xs text-text-dim shrink-0 tabular-nums">{formatBytes(step.total_size)}</span>
            {/if}
            {#if expandable}
              <svg aria-hidden="true" class="w-4 h-4 text-text-muted transition-transform shrink-0 {expanded ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
            {/if}
          </div>
          {#if expandable && expanded}
            <div id="recovery-step-{step.step}" class="px-5 pb-4 border-t border-border pt-3">
              <ul class="space-y-2">
                {#each step.items as item, i (i)}
                  {@const state = stepItemState(item)}
                  <!-- Meta wraps under the name on narrow screens, so a long
                       name is never squeezed to nothing (#697). -->
                  <li class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 px-3 py-2 bg-surface-3 rounded-lg" data-protection-state={state}>
                    <div class="flex items-center gap-2 min-w-0 flex-[1_1_12rem]">
                      <div class="w-2 h-2 rounded-full shrink-0 {state === 'protected' ? 'bg-success' : state === 'out_of_date' ? 'bg-warning' : 'bg-info'}" aria-hidden="true"></div>
                      <span class="text-sm text-text break-words min-w-0">{item.name}</span>
                    </div>
                    <div class="flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-text-dim tabular-nums">
                      {#if state === 'pending'}
                        <span class="text-info">Pending first backup</span>
                      {:else if state === 'out_of_date'}
                        <span class="text-warning" title={formatDate(item.last_backup)}>Out of date · last backup {relTime(item.last_backup)}</span>
                      {:else if item.last_backup}
                        <span>{formatDate(item.last_backup)}</span>
                      {/if}
                      {#if item.size_bytes}
                        <span>{formatBytes(item.size_bytes)}</span>
                      {/if}
                      <span class="text-text-muted break-all">{item.storage_name || '–'}</span>
                    </div>
                  </li>
                {/each}
              </ul>
            </div>
          {/if}
        </div>
      {/each}
    </div>

    {@render recoverActions()}

    <!-- Restore Drills (#793): proof each database backup restores, with
         each Job's schedule (#855). Refreshes in place so an open schedule
         draft survives limits updates (#860). -->
    <div id="drills" class="scroll-mt-4">
      <RestoreDrillsCard readOnly={isReplicaMode()} refreshVersion={drillsVersion} ondirtychange={(d) => (scheduleDirty = d)} />
    </div>

    <!-- Drill settings (#855): the switch and the container limits. -->
    <div id="drill-settings" class="scroll-mt-4">
      <RestoreDrillSettings {settings} readOnly={isReplicaMode()} onsaved={afterDrillSettings} ondirtychange={(d) => (limitsDirty = d)} />
      <!-- Drill targets (#856): containers drills replay into. -->
      <DrillTargets readOnly={isReplicaMode()} onchange={() => drillsVersion++} />
    </div>

    {#snippet itemList(title, description, items, dotClass, rowClass)}
      {#if items.length > 0}
        <div class="bg-surface-2 border border-border rounded-xl mt-8">
          <div class="px-5 py-4 border-b border-border">
            <h3 class="text-base font-semibold text-text">{title} <span class="text-sm font-normal text-text-dim tabular-nums">({formatInt(items.length)})</span></h3>
            <p class="text-xs text-text-muted mt-0.5">{description}</p>
          </div>
          <ul class="p-5 space-y-2">
            {#each items as it (it.key)}
              <li class="flex items-center gap-2 px-3 py-2 rounded-lg {rowClass}">
                <div class="w-2 h-2 rounded-full shrink-0 {dotClass}" aria-hidden="true"></div>
                <span class="text-sm text-text break-words min-w-0">{it.name}</span>
                <span class="text-xs text-text-muted ml-auto shrink-0">{it.group === 'flash' ? 'Flash drive' : TYPE_TAGS[it.type] ?? it.type}</span>
              </li>
            {/each}
          </ul>
        </div>
      {/if}
    {/snippet}

    <!-- Pending and unprotected are different problems, listed apart (#694). -->
    {@render itemList('Pending first backup', 'In a backup job, but not in any restore point yet. They are backed up on the next run.', pendingItems, protectionDot('pending'), 'bg-surface-3')}
    {@render itemList('Unprotected Items', 'These items are not included in any backup job.', unprotectedItems, protectionDot('unprotected'), 'bg-surface-3')}

    {#if ignoredItems.length > 0 || ignoredNotFoundCount > 0}
      <div class="bg-surface-2 border border-border rounded-xl mt-8 overflow-hidden" data-ignored-section>
        <div class="relative px-5 py-4 flex items-center justify-between gap-3">
          <div class="min-w-0">
            <h3 class="text-base font-semibold text-text">
              {#if ignoredItems.length === 0}
                Ignored
              {:else}
              <button
                type="button"
                onclick={() => { showIgnoredItems = !showIgnoredItems }}
                aria-expanded={showIgnoredItems}
                aria-controls="recovery-ignored-items"
                class="text-left after:absolute after:inset-0 after:content-['']"
              >
                Ignored <span class="text-sm font-normal text-text-dim tabular-nums">({formatInt(ignoredItems.length)})</span>
              </button>
              {/if}
            </h3>
            <p class="text-xs text-text-muted mt-0.5">Excluded from backup protection tracking and automatic container inclusion.</p>
            {#if ignoredNotFoundCount > 0}
              <p class="relative z-10 text-xs text-text-muted mt-1">
                {ignoredNotFoundNote(ignoredNotFoundCount)}
                <a href="#/settings/general" class="hit-target text-vault-text hover:underline font-medium">Review in Settings → Ignored Items</a>
              </p>
            {/if}
          </div>
          {#if ignoredItems.length > 0}
          <svg aria-hidden="true" class="w-4 h-4 text-text-muted transition-transform shrink-0 {showIgnoredItems ? 'rotate-180' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.chevronDown}/></svg>
          {/if}
        </div>
        {#if showIgnoredItems && ignoredItems.length > 0}
          <div id="recovery-ignored-items" class="px-5 pb-5 pt-3 border-t border-border">
            {#if unignoreError}
              <p class="text-xs text-danger mb-3" role="alert">{unignoreError}</p>
            {/if}
            <ul class="space-y-2">
              {#each ignoredItems as it (it.key)}
                <li class="flex items-center gap-2 px-3 py-2 rounded-lg bg-surface-3" data-protection-state="ignored">
                  <div class="w-2 h-2 rounded-full shrink-0 {protectionDot('ignored')}" aria-hidden="true"></div>
                  <span class="text-sm text-text break-words min-w-0">{it.name}</span>
                  <span class="text-xs text-text-muted ml-auto shrink-0">{TYPE_TAGS[it.type] ?? it.type}</span>
                  {#if !isReplicaMode()}
                    <button
                      type="button"
                      onclick={() => unignoreItem(it)}
                      disabled={unignoringKey === it.key}
                      aria-label="Un-ignore {it.name}"
                      class="text-2xs px-2 py-1 rounded-md border border-border bg-surface-2 text-text-muted hover:text-text hover:border-vault/40 transition-colors disabled:opacity-50 shrink-0"
                    >
                      {unignoringKey === it.key ? 'Updating…' : 'Un-ignore'}
                    </button>
                  {/if}
                </li>
              {/each}
            </ul>
          </div>
        {/if}
      </div>
    {/if}
  {/if}
</div>

<ConfirmDialog
  show={answerLeave !== null}
  title="Discard changes?"
  message={discardMessage}
  confirmLabel="Discard"
  cancelLabel="Keep editing"
  onconfirm={() => answerLeave?.(true)}
  oncancel={() => answerLeave?.(false)}
/>
