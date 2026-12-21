<script>
  import { onMount } from 'svelte'
  import { api } from '../lib/api.js'
  import { formatDate } from '../lib/utils.js'

  // Drill targets on the Disaster Recovery page (#856): containers whose data
  // a Restore Drill replaces with a backup's Database Dump, instead of
  // starting a throwaway container. Adding one needs an explicit
  // confirmation; the server refuses a container a Job backs up and any
  // container whose data it cannot safely replace.
  // onchange runs after a target is added or removed, so the page can
  // refresh what depends on the targets (the Restore Drills card).
  /** @type {{ readOnly?: boolean, onchange?: () => void }} */
  let { readOnly = false, onchange = () => {} } = $props()

  /** @typedef {{ id: number, container_name: string, container_id: string, db_kind: string, confirmed_at: string, created_at: string }} DrillTarget */

  /** @type {Record<string, string>} */
  const LABELS = { postgres: 'PostgreSQL', mysql: 'MySQL', mariadb: 'MariaDB', mongodb: 'MongoDB', redis: 'Redis', valkey: 'Valkey' }
  /** @typedef {{ container_name: string, db_kind: string, eligible: boolean, reason: string }} Candidate */

  const uid = $props.id()
  let targets = $state(/** @type {DrillTarget[]} */ ([]))
  let loadError = $state('')
  let name = $state('')
  let kind = $state('')
  let confirmed = $state(false)
  let saving = $state(false)
  let error = $state('')
  let removing = $state(0)
  let candidates = $state(/** @type {Candidate[]} */ ([]))
  let dockerAvailable = $state(true)
  let candidatesError = $state('')

  // The server's database containers that are not targets yet; the ones it
  // would refuse are shown disabled with its reason (#856).
  const choices = $derived(
    candidates
      .filter((c) => !targets.some((t) => t.container_name === c.container_name))
      .map((c) => ({ name: c.container_name, kind: c.db_kind, eligible: c.eligible, reason: c.reason })),
  )

  async function load() {
    try {
      const res = await api.getRecoveryDrills()
      targets = res?.drill_targets || []
      loadError = ''
    } catch (e) {
      loadError = `Could not load the drill targets: ${errorText(e) || 'request failed'}`
    }
  }

  async function loadCandidates() {
    if (readOnly) return
    try {
      const res = await api.getDrillTargetCandidates()
      dockerAvailable = res?.available !== false
      candidates = res?.candidates || []
      candidatesError = ''
    } catch (e) {
      candidatesError = `Could not list the containers: ${errorText(e) || 'request failed'}`
    }
  }
  onMount(() => {
    load()
    loadCandidates()
  })

  /** @param {unknown} e */
  function errorText(e) {
    return e instanceof Error ? e.message : ''
  }

  /** @param {Event & { currentTarget: HTMLSelectElement }} e */
  function choose(e) {
    name = e.currentTarget.value
    kind = choices.find((c) => c.name === name && c.eligible)?.kind || ''
    confirmed = false
    error = ''
  }

  /** @param {SubmitEvent} e */
  async function add(e) {
    e.preventDefault()
    if (!name || !kind || !confirmed) return
    saving = true
    error = ''
    try {
      await api.addDrillTarget(name, kind)
      name = ''
      kind = ''
      confirmed = false
      onchange()
      await load()
      await loadCandidates()
    } catch (err) {
      error = errorText(err) || 'Could not add the drill target'
    } finally {
      saving = false
    }
  }

  /** @param {DrillTarget} t */
  async function remove(t) {
    removing = t.id
    error = ''
    try {
      await api.deleteDrillTarget(t.id)
      onchange()
      await load()
      await loadCandidates()
    } catch (err) {
      error = `Could not remove ${t.container_name}: ${errorText(err) || 'request failed'}`
    } finally {
      removing = 0
    }
  }
</script>

<section class="bg-surface-2 border border-border rounded-xl p-5 mb-8 space-y-4" aria-labelledby="{uid}-title" data-drill-targets>
  <div>
    <h2 id="{uid}-title" class="text-base font-semibold text-text">Drill targets</h2>
    <p class="text-xs text-text-muted mt-0.5">
      A drill target is one of your containers that a Restore Drill replays a database backup into, instead of a throwaway
      container. Choose it for a container item in the Job editor. Every drill stops the target, disconnects it from its
      networks, deletes its data and replays the backup into it, then reconnects its networks with the same addresses and
      leaves it running or stopped as it was.
    </p>
  </div>

  {#if loadError}
    <p class="text-xs text-danger" role="alert">{loadError}</p>
  {:else if targets.length === 0}
    <p class="text-sm text-text-dim">No drill targets. Restore Drills use throwaway containers.</p>
  {:else}
    <ul class="space-y-2">
      {#each targets as t (t.id)}
        <li class="flex flex-wrap items-center gap-x-3 gap-y-1 px-3 py-2 rounded-lg bg-surface-3">
          <span class="text-sm text-text font-medium break-all">{t.container_name}</span>
          <span class="text-xs text-text-muted">{LABELS[t.db_kind] || t.db_kind}</span>
          <span class="text-xs text-text-dim">Data replaced by drills since {formatDate(t.confirmed_at)}</span>
          {#if !readOnly}
            <button
              type="button"
              class="ml-auto hit-target text-xs text-text-muted hover:text-text underline max-lg:min-h-11"
              disabled={removing === t.id}
              aria-label="Remove {t.container_name} as a drill target"
              onclick={() => remove(t)}
            >Remove</button>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}

  {#if !readOnly}
    <form class="border-t border-border pt-4 space-y-3" onsubmit={add}>
      <h3 class="text-sm font-medium text-text">Add a drill target</h3>
      {#if candidatesError}
        <p class="text-xs text-danger" role="alert">{candidatesError}</p>
      {:else if !dockerAvailable}
        <p class="text-xs text-text-dim">Docker is not available on this server, so no container can be added.</p>
      {:else if choices.length === 0}
        <p class="text-xs text-text-dim">No database container is available. Create a container of the database to drill into first; Vault never creates one.</p>
      {:else}
        <div>
          <label class="block text-xs text-text-muted" for="{uid}-container">Container</label>
          <select
            id="{uid}-container"
            value={name}
            onchange={choose}
            class="block w-full max-w-sm px-2.5 py-1.5 bg-surface-3 border border-border rounded-lg text-sm text-text max-lg:min-h-11"
          >
            <option value="">Choose a container</option>
            {#each choices as c (c.name)}
              <option value={c.name} disabled={!c.eligible}>{c.name} ({LABELS[c.kind] || c.kind}){c.eligible ? '' : `: ${c.reason}`}</option>
            {/each}
          </select>
          <p class="text-xs text-text-dim mt-1">
            Give a target its own data: a named volume, or its own folder such as <code>/mnt/user/appdata/pg-drill</code>.
            Vault refuses data that another container also mounts, including through a parent folder: a container that
            mounts all of <code>/mnt</code>, such as a file manager or code editor a Job backs up, blocks every target whose
            data is under <code>/mnt</code>, so use a named volume there.
          </p>
        </div>
        {#if name}
          <label class="flex items-start gap-2 text-sm text-text">
            <input type="checkbox" bind:checked={confirmed} class="mt-1" />
            <span>I understand that every Restore Drill into {name} deletes its {LABELS[kind]} data and replaces it with a backup's.</span>
          </label>
          <p class="text-xs text-text-dim">
            {#if kind === 'mysql' || kind === 'mariadb'}
              After a drill, {name} holds the backed-up databases with their users and passwords, as a real restore would:
              it answers to the backup's root password until the next drill sets it up again.
            {:else if kind === 'postgres' || kind === 'mongodb'}
              After a drill, {name} holds the backed-up databases and keeps its own admin login: the user and password in
              its own settings still work.
            {:else}
              After a drill, {name} holds the backed-up data and keeps its own password.
            {/if}
          </p>
        {/if}
        <button
          type="submit"
          disabled={!name || !confirmed || saving}
          class="px-3 py-1.5 rounded-lg text-sm font-medium bg-danger text-on-status hover:bg-danger/90 disabled:opacity-50 max-lg:min-h-11"
        >{saving ? 'Adding…' : 'Add drill target'}</button>
      {/if}
      {#if error}<p class="text-xs text-danger" role="alert">{error}</p>{/if}
    </form>
  {:else if error}
    <p class="text-xs text-danger" role="alert">{error}</p>
  {/if}
</section>
