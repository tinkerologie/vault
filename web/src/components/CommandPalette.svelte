<script>
  import { api, isReplicaMode } from '../lib/api.js'
  import { navigate } from '../lib/router.svelte.js'
  import { newestAvailable } from '../lib/supports.js'
  import { formatDate } from '../lib/utils.js'
  import { tick, untrack } from 'svelte'
  import ConfirmDialog from './ConfirmDialog.svelte'
  import Modal from './Modal.svelte'
  import Toast from './Toast.svelte'
  import { shortcutModifier } from '../lib/shortcuts.js'
  import { ICONS, ITEM_TYPE_ICONS, PAGE_ICONS } from '../lib/icons.js'

  /** @typedef {{ path: string, label: string, icon: string, external?: boolean, href?: string }} Page */
  /** @type {{ show?: boolean, onclose?: () => void, pages?: Page[] }} */
  let { show = $bindable(false), onclose = () => {}, pages = [] } = $props()

  const uid = $props.id()
  const listboxId = `${uid}-listbox`
  const optionId = (i) => `${uid}-option-${i}`
  const mod = shortcutModifier()

  let query = $state('')
  let selectedIndex = $state(0)
  let jobs = $state([])
  let storages = $state([])
  let containers = $state([])
  let vms = $state([])
  let folders = $state([])
  /** @type {Array<{ jobId: number, jobName: string, date: string }>} */
  let latestPoints = $state([])
  // Jobs whose latest Restore Point was looked up.
  /** @type {Record<number, boolean>} */
  const indexedJobs = {}
  let loading = false
  // The Job waiting for a yes in the confirmation (#1066).
  /** @type {{ id: number, name: string } | null} */
  let jobToRun = $state(null)
  let startingJob = $state(false)
  let toastMessage = $state('')
  let toastType = $state('info')
  let toastKey = $state(0)

  function showToast(message, type = 'info') {
    toastMessage = message
    toastType = type
    toastKey++
  }


  // Page commands come from the shell's own navigation (#691), so the palette
  // offers exactly the pages the sidebar shows, with the same icons, and
  // respects replica mode and feature flags the same way.
  let navCommands = $derived(pages.map((page) => ({
    id: `nav-${page.path.replace(/^\//, '') || 'dashboard'}`,
    label: page.external ? `Open ${page.label}` : `Go to ${page.label}`,
    category: 'Pages',
    icon: page.icon,
    action: page.external
      ? () => window.open(page.href, '_blank', 'noopener')
      : () => navigate(page.path),
  })))

  // Shown as written: the type is a word, and a time keeps the locale's own
  // "pm" or "PM" (#715).
  const TYPE_LABELS = { container: 'Container', vm: 'VM', folder: 'Folder' }

  // Load the lists each time the palette opens, so it offers what exists now
  // (#1031). The previous lists stay until the new ones arrive.
  $effect(() => {
    if (show) untrack(loadData)
  })

  $effect(() => {
    if (show) {
      query = ''
      selectedIndex = 0
    }
  })

  async function loadData() {
    if (loading) return
    loading = true
    try {
      const [j, s, c, v, f] = await Promise.all([
        api.listJobs().catch((err) => { console.error('CommandPalette: listJobs failed', err); return jobs }),
        api.listStorage().catch((err) => { console.error('CommandPalette: listStorage failed', err); return storages }),
        api.listContainers().catch(() => []),
        api.listVMs().catch(() => []),
        api.listFolders().catch(() => []),
      ])
      jobs = j || []
      storages = s || []
      // /containers, /vms, /folders return { available, items } — not bare arrays.
      containers = c?.items || []
      vms = v?.items || []
      folders = f?.items || []
      latestPoints = latestPoints.flatMap((point) => {
        const job = jobs.find((j) => j.id === point.jobId)
        return job ? [{ ...point, jobName: job.name }] : []
      })
      // Restore-point index: the single most-recent point per job (looked up once
      // per job and cached). getRestorePoints returns points newest-first. Capped at a small concurrency so opening the palette on an
      // install with many jobs can't burst one request per job at once.
      const points = []
      const missing = jobs.filter((job) => !indexedJobs[job.id])
      const CONCURRENCY = 4
      for (let i = 0; i < missing.length; i += CONCURRENCY) {
        const chunk = await Promise.all(
          missing.slice(i, i + CONCURRENCY).map(job =>
            api.getRestorePoints(job.id)
              .then(rps => {
                if (!rps?.[0]) return null
                indexedJobs[job.id] = true
                const newest = newestAvailable(rps)
                return { jobId: job.id, jobName: job.name, date: newest?.created_at, lost: !newest }
              })
              .catch(() => null)
          )
        )
        points.push(...chunk)
      }
      latestPoints = [...latestPoints, ...points.filter(Boolean)]
    } catch (err) { console.error('CommandPalette: loadData failed', err) } finally { loading = false }
  }

  // Ctrl+K also works over the confirmation. A new search drops the open
  // question, so the next Job gets its own dialog with the focus on Cancel.
  $effect(() => {
    if (show && !untrack(() => startingJob)) jobToRun = null
  })

  function askToRun(job) {
    if (startingJob) showToast(`Still starting ${jobToRun?.name}. Try again in a moment.`, 'info')
    else jobToRun = { id: job.id, name: job.name }
  }

  async function runConfirmedJob() {
    const job = jobToRun
    if (!job || startingJob) return
    startingJob = true
    try {
      await api.runJob(job.id)
      showToast(`Started job: ${job.name}`, 'success')
    } catch (err) {
      console.error('CommandPalette: runJob failed', err)
      showToast(`Failed to start ${job.name}: ${err?.message || err}`, 'error')
    } finally {
      startingJob = false
      jobToRun = null
    }
  }

  let dynamicCommands = $derived.by(() => {
    const cmds = []
    // Backup items — jump straight to the item's restore view (issue #210 / E9).
    const items = [
      ...containers.map(c => ({ name: c.name, type: 'container', icon: ITEM_TYPE_ICONS.container })),
      ...vms.map(v => ({ name: v.name, type: 'vm', icon: ITEM_TYPE_ICONS.vm })),
      ...folders.map(f => ({ name: f.name, type: 'folder', icon: ITEM_TYPE_ICONS.folder })),
    ]
    for (const it of items) {
      if (!it.name) continue
      cmds.push({
        id: `item-${it.type}-${it.name}`,
        label: it.name,
        meta: TYPE_LABELS[it.type] ?? it.type,
        icon: it.icon,
        category: 'Items',
        action: () => navigate(`/restore?type=${it.type}&name=${encodeURIComponent(it.name)}`),
      })
    }
    // Latest restore point per job — open the job's restore view.
    for (const p of latestPoints) {
      cmds.push({
        id: `rp-${p.jobId}`,
        label: `Restore: ${p.jobName}`,
        meta: p.lost ? 'backup not found' : p.date ? formatDate(p.date) : 'latest',
        icon: PAGE_ICONS['/restore'],
        category: 'Restore Points',
        action: () => navigate(`/restore?job=${p.jobId}`),
      })
    }
    for (const job of jobs) {
      cmds.push({
        id: `job-${job.id}`,
        label: `Run Job: ${job.name}`,
        icon: ICONS.play,
        category: 'Jobs',
        action: () => askToRun(job),
      })
    }
    for (const s of storages) {
      cmds.push({
        id: `storage-${s.id}`,
        label: `Test Storage: ${s.name}`,
        icon: ICONS.bolt,
        category: 'Storage',
        action: async () => {
          try {
            const result = await api.testStorage(s.id)
            if (result?.success) {
              showToast(`${s.name}: connection successful`, 'success')
            } else {
              showToast(`${s.name}: ${result?.error || 'connection failed'}`, 'error')
            }
          } catch (err) {
            console.error('CommandPalette: testStorage failed', err)
            showToast(`${s.name}: ${err?.message || err}`, 'error')
          }
        },
      })
    }
    return cmds
  })

  let allCommands = $derived.by(() => {
    const cmds = [...navCommands, ...dynamicCommands]
    if (!isReplicaMode()) return cmds
    // Replica mode: the shell already leaves daemon-only pages out of `pages`.
    // Hide item and restore-point deep-links (they go to /restore) and write
    // actions (Run Job). Read-only entries (Test Storage, pages) stay.
    return cmds.filter(c =>
      c.category !== 'Items' && c.category !== 'Restore Points' && c.category !== 'Jobs'
    )
  })

  let filteredCommands = $derived.by(() => {
    if (!query.trim()) return allCommands
    const q = query.toLowerCase()
    return allCommands.filter(c =>
      c.label.toLowerCase().includes(q) || (c.meta && c.meta.toLowerCase().includes(q))
    )
  })

  // Contiguous runs of one category, each rendered as a labelled group.
  let groups = $derived.by(() => {
    /** @type {Array<{ category: string, items: Array<{ cmd: any, index: number }> }>} */
    const out = []
    filteredCommands.forEach((cmd, index) => {
      const last = out.at(-1)
      if (last && last.category === cmd.category) last.items.push({ cmd, index })
      else out.push({ category: cmd.category, items: [{ cmd, index }] })
    })
    return out
  })

  // A new search starts at the top. Items that finish loading are added after
  // the pages, so they leave the active option where it was; a shorter list
  // only pulls the selection back inside it.
  $effect(() => {
    query
    selectedIndex = 0
  })
  $effect(() => {
    const last = Math.max(0, filteredCommands.length - 1)
    if (untrack(() => selectedIndex) > last) selectedIndex = last
  })

  // The listbox scrolls on its own, so keep the active option in view.
  $effect(() => {
    if (!show || filteredCommands.length === 0) return
    const id = optionId(selectedIndex)
    tick().then(() => document.getElementById(id)?.scrollIntoView?.({ block: 'nearest' }))
  })

  // How many results match, for screen readers. Waits for typing to pause so
  // each keystroke doesn't interrupt the last announcement.
  let resultCount = $state('')
  $effect(() => {
    if (!show) {
      resultCount = ''
      return
    }
    const n = filteredCommands.length
    const text = n === 0 ? 'No results' : n === 1 ? '1 result' : `${n} results`
    const timer = setTimeout(() => { resultCount = text }, 400)
    return () => clearTimeout(timer)
  })

  function handleKeydown(e) {
    if (e.key === 'ArrowDown') {
      e.preventDefault()
      selectedIndex = Math.min(selectedIndex + 1, filteredCommands.length - 1)
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      selectedIndex = Math.max(selectedIndex - 1, 0)
    } else if (e.key === 'Enter') {
      e.preventDefault()
      if (filteredCommands[selectedIndex]) {
        executeCommand(filteredCommands[selectedIndex])
      }
    }
  }

  function executeCommand(cmd) {
    onclose()
    cmd.action()
  }
</script>

<ConfirmDialog
  show={jobToRun !== null}
  title="Run this Job now?"
  message="The backup starts right away. It can stop containers and shut down VMs, as set in the Job."
  source={jobToRun ? [{ label: 'Job', value: jobToRun.name }] : []}
  confirmLabel="Run Job"
  variant="vault"
  busy={startingJob}
  busyLabel="Starting…"
  onconfirm={runConfirmedJob}
  oncancel={() => { jobToRun = null }}
/>

<Modal {show} label="Command palette" placement="top" instant={true} {onclose}>
    <div role="presentation" onkeydown={handleKeydown}>
      <!-- Search input -->
      <div class="flex items-center gap-3 px-4 py-3 border-b border-border">
        <svg aria-hidden="true" class="w-5 h-5 text-text-dim shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor">
          <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.search}/>
        </svg>
        <input
          data-autofocus
          aria-label="Search commands"
          type="text"
          role="combobox"
          aria-expanded="true"
          aria-controls={listboxId}
          aria-autocomplete="list"
          aria-activedescendant={filteredCommands.length > 0 ? optionId(selectedIndex) : undefined}
          autocomplete="off"
          spellcheck="false"
          bind:value={query}
          placeholder="Type a command or search..."
          class="flex-1 bg-transparent text-sm text-text placeholder:text-text-muted focus:outline-none max-lg:min-h-11"
        />
        <kbd class="text-xs text-text-muted bg-surface-3 px-1.5 py-0.5 rounded border border-border font-mono">Esc</kbd>
      </div>
      <div role="status" class="sr-only">{resultCount}</div>

      <!-- Results -->
      <div id={listboxId} role="listbox" aria-label="Commands" class="max-h-80 overflow-y-auto py-2">
        {#if filteredCommands.length === 0}
          <div class="px-4 py-6 text-center">
            <p class="text-sm text-text-muted">No matching commands</p>
          </div>
        {:else}
          {#each groups as group, g (`${g}-${group.category}`)}
            <div role="group" aria-labelledby="{uid}-group-{g}">
              <div id="{uid}-group-{g}" role="presentation" class="px-4 pt-2 pb-1 text-xs font-semibold uppercase tracking-wider text-text-dim select-none">{group.category}</div>
              {#each group.items as { cmd, index } (cmd.id)}
                <!-- Focus stays in the input (aria-activedescendant); the pointer can still pick an option. -->
                <!-- svelte-ignore a11y_click_events_have_key_events -->
                <div
                  id={optionId(index)}
                  role="option"
                  tabindex="-1"
                  aria-selected={index === selectedIndex}
                  class="w-full flex items-center gap-3 px-4 py-2.5 text-left cursor-pointer transition-colors
                    {index === selectedIndex ? 'bg-vault/10 text-text' : 'text-text-muted hover:bg-surface-3'}"
                  onmouseenter={() => selectedIndex = index}
                  onclick={() => executeCommand(cmd)}
                >
                  <svg aria-hidden="true" class="w-4 h-4 shrink-0 {index === selectedIndex ? 'text-vault-text' : 'text-text-dim'}" fill="none" viewBox="0 0 24 24" stroke="currentColor">
                    <path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={cmd.icon}/>
                  </svg>
                  <span class="text-sm flex-1 truncate">{cmd.label}</span>
                  {#if cmd.meta}
                    <span class="text-xs text-text-muted shrink-0">{cmd.meta}</span>
                  {/if}
                  {#if index === selectedIndex}
                    <kbd aria-hidden="true" class="text-xs text-text-muted bg-surface-3 px-1.5 py-0.5 rounded border border-border font-mono">↵</kbd>
                  {/if}
                </div>
              {/each}
            </div>
          {/each}
        {/if}
      </div>

      <!-- Footer -->
      <div class="px-4 py-2 border-t border-border flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-text-muted">
        <span class="flex items-center gap-1"><kbd class="bg-surface-3 px-1 py-0.5 rounded border border-border font-mono">↑↓</kbd> Navigate</span>
        <span class="flex items-center gap-1"><kbd class="bg-surface-3 px-1 py-0.5 rounded border border-border font-mono">↵</kbd> Run</span>
        <span class="flex items-center gap-1"><kbd class="bg-surface-3 px-1 py-0.5 rounded border border-border font-mono">Esc</kbd> Close</span>
        <span class="flex items-center gap-1"><kbd class="bg-surface-3 px-1 py-0.5 rounded border border-border font-mono">{mod}K</kbd> Open or close</span>
        <span class="flex items-center gap-1"><kbd class="bg-surface-3 px-1 py-0.5 rounded border border-border font-mono">{mod}Shift+L</kbd> Colour mode</span>
      </div>
    </div>
</Modal>

<Toast message={toastMessage} type={toastType} key={toastKey} />
