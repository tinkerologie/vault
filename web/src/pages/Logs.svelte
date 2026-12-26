<script>
  import { onMount, tick, untrack } from 'svelte'
  import { api, isReplicaMode } from '../lib/api.js'
  import { copyText } from '../lib/clipboard.js'
  import { createFollowMarker, countNewEntries } from '../lib/followmarker.js'
  import { anchoredScrollTop } from '../lib/scrollanchor.js'
  import { nearBottom, nearOldestEdge, atTop as isAtTop } from '../lib/scrollflags.js'
  import { getLiveMode, isEmbedded } from '../lib/runtime-config.js'
  import { getVisibleArea, onVisibleAreaChange, scrollHostTo } from '../lib/embed.js'
  import { elementPort, embeddedPort } from '../lib/consoleport.js'
  import { rowTime } from '../lib/tsformat.js'
  import { buildRows, logEmptyState, rowEntries, isRowExpanded, toggleRowExpanded, rowHasDetails } from '../lib/logrows.js'
  import { createLogWindow, scrollAction } from '../lib/logwindow.svelte.js'
  import { levelStyle, levelLabel } from '../lib/loglevel.js'
  import { formatLine, logLine, problemSummary, rowDetailsLabel, rowStamp } from '../lib/logline.js'
  import { createUnifiedLogStore } from '../lib/unifiedlog.svelte.js'
  import { groupJobNames } from '../lib/logjobs.js'
  import { openLogSession } from '../lib/logsession.js'
  import Spinner from '../components/Spinner.svelte'
  import EmptyState from '../components/EmptyState.svelte'
  import ConfirmDialog from '../components/ConfirmDialog.svelte'
  import Toast from '../components/Toast.svelte'
  import LogRowDetails from '../components/LogRowDetails.svelte'
  import LoadError from '../components/LoadError.svelte'
  import { createArrivalAnnouncer } from '../lib/logannounce.js'
  import { readHashFilters, writeHashFilters } from '../lib/urlFilters.js'
  import InlineSpinner from '../components/InlineSpinner.svelte'
  import { ICONS } from '../lib/icons.js'
  import { getStyle } from '../lib/theme.svelte.js'
  import { toggleClass } from '../lib/selectable.js'
  import { purgeLogsSummary } from '../lib/risky-actions.js'

  // Filters live in the hash query (#693): level, category, job and search
  // survive a reload, a shared link and Back.
  const ROUTE = '/logs'
  const WRAP_KEY = 'vault-logs-wrap' // 'on' or 'off' once the user has toggled Wrap (#923)
  const FILTER_DEFAULTS = { level: '', category: '', job: '', q: '' }
  function urlFilters() {
    const params = readHashFilters(ROUTE)
    return {
      level: params?.get('level') ?? '',
      category: params?.get('category') ?? '',
      job: params?.get('job') ?? '',
      search: params?.get('q') ?? '',
    }
  }

  // The store outlives the page for the app session (#915): a return visit
  // tops up the history it already loaded instead of downloading it again.
  const { store, reuse } = openLogSession(createUnifiedLogStore, urlFilters())
  // The background load is still bringing in older history (critique F2).
  // "Oldest" waits for it: before then it would jump to a row that is not the
  // oldest. A load that stopped (historyStopped) offers what it has.
  const historyLoading = $derived(store.loaded && store.hasMore && !store.historyStopped && !store.error)

  // The console is not a live region (#686): live lines, and older rows the
  // window renders while the reader scrolls, would all be read out. This one
  // hidden status announces "N new log entries" for live arrivals only, at
  // most every ten seconds.
  let arrivalAnnouncement = $state('')
  const arrivals = createArrivalAnnouncer({ announce: (text) => { arrivalAnnouncement = text } })
  // The console renders NEWEST FIRST, so the scroll axis is inverted relative
  // to a classic tail: the live edge is the TOP, and scrolling DOWN reaches
  // further back in history. `follow` therefore pins to scrollTop 0.
  let follow = $state(true)
  let atOldest = $state(false) // scrolled to the bottom edge, where the oldest logs are
  let collapse = $state(true) // fold consecutive identical lines into one row with a count
  let showMeta = $state(false) // render the `key=value` tail; off by default to cut noise
  let suppressFollowPin = false // auto-follow must not fight an in-flight smooth scroll (#328)
  let box = $state(null)
  // Embedded in Unraid's page, the page scrolls rather than the console (#526):
  // `port` reads and writes the console's scroll position either way.
  const embedded = isEmbedded()
  const host = { visibleArea: () => getVisibleArea(), scrollTo: (top) => scrollHostTo(top) }
  const port = $derived(box ? (embedded ? embeddedPort(box, host) : elementPort(box)) : null)
  let copiedId = $state(null)
  let confirmPurge = $state(false)
  let purging = $state(false)
  // Entries a purge would delete (#888): null while counting or after a failed count.
  let purgeCount = $state(null)
  let purgeCountFailed = $state(false)
  let purgeCountSeq = 0
  const purgeSummary = $derived(purgeLogsSummary({ count: purgeCount, failed: purgeCountFailed }))
  let moreOpen = $state(false)
  let moreButton = $state(null)
  let newCount = $state(0)
  let followOffMarker = null
  // Phones are below Tailwind's `sm` (640 px), the breakpoint the page's
  // classes use. There Wrap starts on, because the cut lines are the long ones
  // that name the item, and Copy and Export move into the ⋮ menu (#923).
  const phoneQuery = typeof window.matchMedia === 'function' ? window.matchMedia('(max-width: 639px)') : null
  let phone = $state(phoneQuery?.matches ?? false)
  $effect(() => {
    if (!phoneQuery) return
    const onChange = (e) => { phone = e.matches }
    phoneQuery.addEventListener('change', onChange)
    return () => phoneQuery.removeEventListener('change', onChange)
  })
  // Console-wide line wrapping for message text (#328 round 2). A choice the
  // user made wins over the width default (#923).
  let wrap = $state(readWrapChoice() ?? phone)
  let focusedId = $state(null) // row highlighted to mark the user's focus (#328 r3 #7)
  let copiedAll = $state(false) // transient confirmation for copy-all (#328 r3 #14)
  let expanded = $state.raw(new Set()) // entries whose row is open inline (#534)
  let appendingOlder = false // an older batch is landing BELOW the viewport; leave scrollTop alone
  let mobileFiltersOpen = $state(false) // collapse filter controls behind a toggle on <640px (#749)
  const activeFilterCount = $derived(
    (store.levelFilter ? 1 : 0) + (store.category ? 1 : 0) + (store.jobFilter ? 1 : 0) + (store.search ? 1 : 0)
  )

  // Display rows: newest-first, with date separators and consecutive
  // duplicates folded. Pure, so the ordering and collapsing rules are tested
  // in logrows.test.js rather than through the DOM.
  // Collapsing folds over the `key=value` tail, so it is suppressed while
  // Details is on: that tail is precisely what distinguishes the folded lines,
  // and hiding it behind a count while the user has asked to see it would be
  // the wrong trade.
  const rows = $derived(buildRows(store.filtered, { collapse: collapse && !showMeta }))

  // Only a window of `rows` is on the page (#507): rendering all of them
  // (~8,600 rows, ~78,000 DOM nodes with the full history loaded) made leaving
  // the Logs page freeze the UI. logwindow.svelte.js moves the window as the
  // reader scrolls and owns every programmatic scrollTop write, so its own
  // scroll events can be told apart from the reader's (#328 r8 #4).
  const win = createLogWindow({ rows: () => rows, box: () => port, tick })
  const shownRows = $derived(win.rows)

  // atOldest is otherwise only refreshed by scroll events, but rows also
  // arrive without one: the background full-history load can turn a console
  // that fitted (or nearly fitted) the viewport into a long one, and a
  // stale atOldest would hide "Jump to oldest" until the reader scrolled.
  $effect(() => {
    shownRows
    tick().then(() => {
      if (!box) return
      const m = port.measure()
      atOldest = !win.hiddenBelow && nearBottom(m.scrollTop, m.scrollHeight, m.clientHeight)
    })
  })

  const liveMode = getLiveMode()

  const categories = [
    { value: '', label: 'All' },
    { value: 'backup', label: 'Backup' },
    { value: 'restore', label: 'Restore' },
    { value: 'health', label: 'Health' },
    { value: 'system', label: 'System' },
  ]

  const levels = [
    { value: '', label: 'All' },
    { value: 'error', label: 'Error' },
    { value: 'warn', label: 'Warn' },
    { value: 'info', label: 'Info' },
  ]
  // Problems is the button beside the dropdown (#931); `level=problems` in the
  // URL still selects it, and the dropdown then reads All.
  const levelChoice = $derived(store.levelFilter === 'problems' ? '' : store.levelFilter)

  // The Jobs that exist now ({ id, name }), so the Job filter can list
  // deleted Jobs apart by id (#931). null until known: the list then stays flat.
  let currentJobs = $state.raw(null)
  const jobGroups = $derived(groupJobNames(store.jobs, currentJobs, store.jobIds))

  onMount(() => {
    let destroyed = false
    let unsub = null
    let pollTimer = null
    // The page-level scroll's events arrive as visible-area updates.
    const unsubView = embedded ? onVisibleAreaChange(handleScroll) : null
    window.addEventListener('hashchange', applyUrlFilters)

    // Once per visit, beside the log load: the groups only label the names
    // the history already holds, so a failure just leaves one flat list.
    Promise.resolve()
      .then(() => api.listJobs())
      .then((list) => { if (!destroyed && Array.isArray(list)) currentJobs = list.map((j) => ({ id: j.id, name: j.name })) })
      .catch(() => {})

    ;(async () => {
      if (reuse) await store.catchUp()
      else await store.load()
      if (destroyed) return
      await fillViewport()
      if (destroyed) return
      // Seed the scroll flags from the real geometry. Without this, a history
      // short enough to fit the viewport (no scrollbar at all) leaves atOldest
      // false, so the "jump to oldest" overlay hovers over a console that is
      // already showing its oldest line.
      handleScroll()
      // Background full-history load: the console spans ALL logs (uniform with
      // the search view), so scrolling reaches the true end and the
      // "— End of logs —" marker shows there (#328).
      store.loadAll()
      unsub = store.setupWs((count) => arrivals.add(count))
      // Poll safety net: in poll mode the timer is the primary path (10s); in
      // live/WS mode it runs as a slower catch-up (30s) so a missed WS event
      // (e.g. a terminal summary lost across a reconnect) is still surfaced
      // instead of waiting for a reload (#328 r9 #5).
      pollTimer = setInterval(() => store.loadNewer(), liveMode === 'poll' ? 10000 : 30000)
    })()

    return () => {
      destroyed = true
      unsubView?.()
      window.removeEventListener('hashchange', applyUrlFilters)
      arrivals.dispose()
      if (unsub) unsub()
      if (pollTimer) clearInterval(pollTimer)
      store.dispose()
    }
  })

  // Track new entries arriving while follow is off. The marker snapshots the
  // buffer (newest ts + full id set) the moment follow turns off; newCount
  // counts only entries that arrived strictly AFTER that snapshot, so
  // pruning/batch merges can't skew it and same-second entries already on
  // screen are never recounted (#328 round 2).
  $effect(() => {
    if (follow) {
      followOffMarker = null
      newCount = 0
    } else if (store.entries.length) {
      if (!followOffMarker) followOffMarker = createFollowMarker(store.entries)
      newCount = countNewEntries(store.entries, followOffMarker)
    } else {
      newCount = 0
    }
  })

  // Geometry captured BEFORE the DOM updates, so the effect below can tell how
  // much content was inserted above the viewport.
  let preScrollHeight = 0
  let preScrollTop = 0
  let preAnchor = null // { id, top }: the line to hold still while rows are open
  $effect.pre(() => {
    store.filtered
    collapse
    if (box) {
      const m = port.measure()
      preScrollHeight = m.scrollHeight
      preScrollTop = m.scrollTop
      preAnchor = untrack(() => {
        if (expanded.size === 0) return null
        const id = (focusedId && entryTopOffset(focusedId) != null) ? focusedId : topmostEntryId()
        return id ? { id, top: entryTopOffset(id) } : null
      })
    }
  })

  // An open folded row grows when a new line folds into it, wherever it is, so
  // total growth no longer means "growth above the viewport". Hold the anchor
  // line in place by measuring it. It may now be represented by a newer entry.
  function anchorTopNow(id) {
    const row = rows.find((r) => r.kind === 'entry' && r.entries.some((e) => String(e.id) === id))
    return row ? entryTopOffset(row.entry.id) : null
  }

  // Auto-follow, inverted: the newest line is at the TOP, so following the
  // live tail means holding scrollTop at 0.
  //
  // When follow is OFF, newer entries still arrive and are inserted ABOVE the
  // user's reading position, which would push it down the screen. Nothing in
  // the browser compensates for that — `overflow-anchor` is disabled on this
  // container — so the growth above the viewport is added back to scrollTop by
  // hand, keeping the line the user is reading exactly where it was.
  //
  // Appending OLDER entries at the bottom needs no compensation at all:
  // content added below the viewport does not move anything above it. That is
  // the one real simplification the inversion buys, and it is why
  // `loadOlder` no longer needs the content-identity anchoring dance.
  $effect(() => {
    store.filtered
    if (!box) return
    if (follow && !store.loadingOlder && !suppressFollowPin) {
      port.scrollTop = 0
      return
    }
    if (appendingOlder) return
    if (preAnchor && !follow) {
      const after = anchorTopNow(preAnchor.id)
      if (after != null) {
        win.write(anchoredScrollTop(preScrollTop, preAnchor.top, after))
        return
      }
    }
    const grew = port.scrollHeight - preScrollHeight
    if (grew > 0 && preScrollTop > 0) {
      win.write(preScrollTop + grew)
    }
  })

  // Scroll detection: auto-load older, toggle follow, reset new count.
  // While a load is in flight (store.loadingOlder), ignore scroll events
  // entirely — loadOlderAnchored is about to adjust scrollTop by the prepend
  // delta, and a scroll event fired mid-adjustment would otherwise re-trigger
  // loadOlder or toggle follow, fighting the adjustment (scroll teleport).
  function handleScroll() {
    if (!box) return
    // Swallow the programmatic anchor write's own scroll event so it can't
    // re-trigger loadOlder or toggle follow (#328 r8 #4).
    if (win.consumeSuppressed()) return
    // One measurement for the whole update: in the embedded view each read
    // of the port measures the page.
    const { scrollTop, scrollHeight, clientHeight } = port.measure()
    atOldest = !win.hiddenBelow && nearBottom(scrollTop, scrollHeight, clientHeight)
    // Rendering rows that are already loaded needs no fetch, so it must not
    // wait for one: the background full-history load keeps loadingOlder set
    // for long stretches, and a reader reaching either edge of the window
    // would otherwise stall there until the load finished.
    const nearOldest = nearOldestEdge(scrollTop, scrollHeight, clientHeight)
    if (store.loadingOlder) {
      if (isAtTop(scrollTop) && win.hiddenAbove) win.raise()
      else if (nearOldest && win.hiddenBelow) win.grow()
      return
    }
    // The live edge is the top now: being there means following, unless
    // newer rows are hidden above the window, which then grows upwards.
    const action = scrollAction({
      atTop: isAtTop(scrollTop),
      nearOldest,
      follow,
      hiddenAbove: win.hiddenAbove,
      hiddenBelow: win.hiddenBelow,
      hasMore: store.hasMore,
      loadingOlder: store.loadingOlder,
    })
    if (action.raise) {
      win.raise()
      return
    }
    if (action.enterLive) {
      follow = true
      newCount = 0
      followOffMarker = null
      // Back at the live edge: drop the rows rendered on the way down.
      win.reset()
    } else if (action.leaveLive) {
      follow = false
      // Pin the window so lines arriving at the top stay hidden above (the
      // new-entry count on "Jump to present" reports them).
      win.pin()
    }

    // Auto-load older entries as the user approaches the BOTTOM (not only at
    // the exact edge), so the next batch is already streaming in by the time
    // they reach it. Loading older during a search is allowed: the
    // client-side filter re-applies to newly loaded entries, so deeper
    // matches surface as older batches arrive (#328 r9 #4).
    // Rows already loaded but not yet rendered come first; only once every
    // loaded row is on the page does the store fetch further back.
    if (action.grow) win.grow()
    else if (action.loadOlder) loadOlderRows()
  }

  // Older-batch load. With the console inverted, older entries append BELOW
  // the viewport, so there is nothing to compensate for: the browser keeps
  // scrollTop as content grows underneath. The previous oldest-first console
  // needed content-identity anchoring here because every older batch was
  // *prepended*, shifting the user's reading position down by the height of
  // the batch. That whole dance is gone — `appendingOlder` only tells the
  // follow effect to leave scrollTop alone while the append lands.
  async function loadOlderRows() {
    if (!box || store.loadingOlder || !store.hasMore) return
    appendingOlder = true
    try {
      await store.loadOlder()
      await tick()
    } finally {
      appendingOlder = false
    }
    // The fetched batch lands beyond the window; a reader still parked at
    // the bottom would otherwise see nothing until they scroll again.
    if (!box) return
    const m = port.measure()
    await win.afterOlderFetch(nearOldestEdge(m.scrollTop, m.scrollHeight, m.clientHeight))
  }

  function jumpToPresent() {
    follow = true
    newCount = 0
    followOffMarker = null
    win.reset()
    if (!box) return
    // Already at the top (a row opened at the live edge pauses follow there):
    // no scroll will happen, so no scrollend would ever re-arm the pin below.
    if (port.scrollTop < 1) return
    // The auto-follow effect pins scrollTop instantly on every entries
    // change — it would snap the viewport to the bottom and cancel the
    // smooth animation the moment `follow` flips true above. Suppress the
    // pin until the scroll settles (scrollend), then re-arm it (#328).
    suppressFollowPin = true
    port.smoothScrollTo(0, () => { suppressFollowPin = false })
  }

  // With the full history loaded, jump straight to the oldest log — now the
  // BOTTOM edge, where the "— End of logs —" marker sits. Only the oldest
  // rows are rendered for that (#507); scrolling up renders newer ones.
  async function jumpToOldest() {
    if (!box) return
    if (await win.jumpToOldest()) {
      follow = false
      atOldest = true // the suppressed scroll event would have set this
      return
    }
    // Everything is already rendered: just scroll there. Follow is left on
    // deliberately: the smooth scroll's first events are still inside the
    // live-edge band, and with follow off they would read as a return to the
    // live edge, snapping the console back to the top. The scroll leaving
    // the band turns follow off and pins the window (scrollAction leaveLive).
    port.smoothScrollTo(port.scrollHeight)
  }


  // Filter switches reset the view to live-tail: follow back on, new-entry
  // marker cleared, viewport pinned to the newest line — the top.
  async function snapToPresent() {
    follow = true
    newCount = 0
    followOffMarker = null
    win.reset()
    await tick()
    if (box) port.scrollTop = 0
  }

  // Return the data-entry-id of the topmost visible row, or null if none.
  function topmostEntryId() {
    if (!box) return null
    const boxTop = port.viewTop()
    for (const row of box.querySelectorAll('[data-entry-id]')) {
      if (row.getBoundingClientRect().top >= boxTop - 1) return row.dataset.entryId
    }
    return null
  }

  // Offset (px) of a row's top from the scroll container's top edge.
  function entryTopOffset(id) {
    const el = box?.querySelector(`[data-entry-id="${id}"]`)
    if (!el || !box) return null
    return el.getBoundingClientRect().top - box.getBoundingClientRect().top
  }

  // Every display toggle — wrap, collapse, details — reflows the rows and so
  // moves whatever the user was reading. They all re-anchor the same way:
  // remember which log line was where, apply the change, then put that line
  // back at the same screen position.
  //
  // Anchor on the HIGHLIGHTED row (the user's explicit focus) so the reflow
  // keeps that exact line pinned; fall back to the topmost visible row when
  // nothing is highlighted (#328 r4 #10). Anchoring on content identity rather
  // than on the total-height delta matters because these toggles reflow
  // content above AND below the viewport (#328 r3 #8).
  //
  // Collapsing can remove the anchor row outright — a folded-away duplicate
  // has no element left to measure — in which case the scroll position is
  // simply left alone rather than corrected against a row that no longer
  // exists.
  async function anchoredReflow(apply) {
    const anchorId = (focusedId && entryTopOffset(focusedId) != null) ? focusedId : topmostEntryId()
    const prevScrollTop = box ? port.scrollTop : 0
    const elTopBefore = anchorId ? entryTopOffset(anchorId) : null
    apply()
    if (!box) return
    await tick()
    if (anchorId && elTopBefore != null) {
      const elTopAfter = entryTopOffset(anchorId)
      if (elTopAfter != null) {
        win.write(anchoredScrollTop(prevScrollTop, elTopBefore, elTopAfter))
      }
    }
  }

  const toggleWrap = () => anchoredReflow(() => { wrap = !wrap; saveWrapChoice(wrap) })
  const toggleCollapse = () => anchoredReflow(() => { collapse = !collapse })
  const toggleMeta = () => anchoredReflow(() => { showMeta = !showMeta })

  // Open or close one row. Everything below the row moves and nothing above it
  // does, and the row is anchored for the case where closing it shrinks the
  // console enough to clamp scrollTop. Opening a row also pauses auto-follow:
  // new lines would otherwise push the row being read down the screen. They
  // wait above, counted on "Jump to present".
  function toggleExpanded(row) {
    focusedId = String(row.entry.id) // keyboard activation has no pointerdown
    const opening = !isRowExpanded(row, expanded)
    anchoredReflow(() => {
      expanded = toggleRowExpanded(row, expanded)
      if (opening && follow) {
        follow = false
        win.pin()
      }
    })
  }

  async function fillViewport() {
    await tick()
    let guard = 0
    const fits = () => { const m = port.measure(); return m.scrollHeight <= m.clientHeight }
    while (box && fits() && store.hasMore && !store.loadingOlder && guard < 20) {
      guard++
      await store.loadOlder()
      await tick()
    }
  }

  // Keep the URL in step with the filters, however they changed (a select, the
  // Problems toggle, Reset, or a category switch dropping the job filter).
  $effect(() => {
    writeHashFilters(ROUTE, { level: store.levelFilter, category: store.category, job: store.jobFilter, q: store.search }, FILTER_DEFAULTS)
  })

  // A link to Logs with other filters arrives as a hashchange while the page
  // is already showing.
  async function applyUrlFilters() {
    if (readHashFilters(ROUTE) === null) return
    const next = urlFilters()
    if (next.level === store.levelFilter && next.category === store.category && next.job === store.jobFilter && next.search === store.search) return
    store.setLevelFilter(next.level)
    store.setJobFilter(next.job)
    store.setSearchFilter(next.search)
    if (next.category !== store.category) await store.setCategory(next.category)
    await snapToPresent()
  }

  async function retryLoad() {
    await store.load()
    if (!store.error) store.loadAll()
  }

  async function handleCategory(v) {
    await store.setCategory(v)
    await snapToPresent()
  }

  function handleLevel(v) {
    store.setLevelFilter(v)
    snapToPresent()
  }

  function handleJob(v) {
    store.setJobFilter(v)
    snapToPresent()
  }

  // Reset every filter back to its "All" default. Category is server-side,
  // so only reload when it was actually non-default (#328 r5 #7).
  async function resetFilters() {
    store.setLevelFilter('')
    store.setJobFilter('')
    store.setSearchFilter('')
    if (store.category !== '') {
      await store.setCategory('')
    }
    await snapToPresent()
  }

  // ---- actions ----

  // Single-line log text lives in the shared logline module (message and
  // metadata split at the first `, key=` boundary and joined with ` | `),
  // so the console rows, copy button, copy-all, and export all render
  // every log line identically (#328).

  // What a folded row hides. Lines fold on their human-readable part, so the
  // `key=value` tails of the folded entries are the part that varied — a row
  // reading "Health check ×2" answers "which two?" on hover instead of forcing
  // the Details toggle. Capped, so a forty-deep fold does not produce a
  // tooltip taller than the screen.
  function repeatTitle(row) {
    const tails = rowEntries(row).map(e => formatLine(e).meta).filter(Boolean)
    const head = `${row.repeat} consecutive repeats — copy the row to get all of them`
    if (tails.length === 0) return head
    const shown = tails.slice(0, 10)
    const more = tails.length - shown.length
    return [head, '', ...shown, ...(more > 0 ? [`…and ${more} more`] : [])].join('\n')
  }

  // Copy a display row. A collapsed row stands for several entries, so copying
  // it yields every line it folded — the count badge is a display convenience,
  // never a way to lose log text.
  async function copyRow(row) {
    const lines = rowEntries(row).map(e => logLine(e))
    if (await copyText(lines.join('\n'))) {
      copiedId = row.entry.id
      setTimeout(() => { copiedId = null }, 2000)
    }
  }

  // Mark the row holding the user's attention: immediately on pointer-down (not
  // on click, which waits for mouse-up, #328 r5 #2), and when keyboard focus
  // reaches a control in the row. A tap does the same, which reveals row copy.
  function markRow(e) {
    const row = closestRow(e.target)
    if (row) focusedId = row.dataset.entryId
  }

  // Triple-click selects the whole line.
  function handleRowClick(e) {
    if (e.detail !== 3) return
    const row = closestRow(e.target)
    if (!row) return
    // Defer the selection so it overrides the browser's native triple-click
    // fragment selection after it settles.
    requestAnimationFrame(() => selectRowText(row))
  }

  // Rows are not controls: highlighting and triple-click selection are pointer
  // conveniences over plain text, and the row's real actions are its buttons.
  // One delegated set of listeners also spares every rendered row its own.
  function rowGestures(el) {
    el.addEventListener('pointerdown', markRow)
    el.addEventListener('focusin', markRow)
    el.addEventListener('click', handleRowClick)
    return {
      destroy() {
        el.removeEventListener('pointerdown', markRow)
        el.removeEventListener('focusin', markRow)
        el.removeEventListener('click', handleRowClick)
      },
    }
  }

  function selectRowText(el) {
    const range = document.createRange()
    range.selectNodeContents(el)
    const sel = window.getSelection()
    sel.removeAllRanges()
    sel.addRange(range)
  }

  // A flex row of many <span>s serializes to clipboard with a newline between
  // each span, so a manual selection copies multi-line. Intercept the copy
  // event and write a single clean line instead (#328 #3). Only override when
  // the whole selection lives inside one row; multi-row selections fall
  // through to the browser's native copy.
  function handleCopy(e) {
    const sel = window.getSelection()
    if (!sel || sel.isCollapsed || sel.rangeCount === 0) return
    const row = closestRow(sel.anchorNode)
    if (!row || row !== closestRow(sel.focusNode)) return
    // dataset.entryId is always a string; activity ids are numbers and
    // run-log ids are the "rl-<n>" strings — compare on the string form so
    // the single-line copy interception works for both row kinds (#328).
    const entry = store.filtered.find(en => String(en.id) === row.dataset.entryId)
    if (!entry) return
    e.preventDefault()
    e.clipboardData.setData('text/plain', logLine(entry))
  }

  function closestRow(node) {
    let el = node && node.nodeType === 3 ? node.parentElement : node
    while (el) {
      if (el.dataset && el.dataset.entryId) return el
      el = el.parentElement
    }
    return null
  }

  // Shared line format for Export and Copy-all — keep the two in lockstep
  // with the single-row copy (logLine from the shared logline module).
  function formatLogLines() {
    return store.filtered.map(e => logLine(e))
  }

  async function copyAllLogs() {
    if (await copyText(formatLogLines().join('\n'))) {
      copiedAll = true
      setTimeout(() => { copiedAll = false }, 2000)
    }
  }

  // From the ⋮ menu the button's own "Copied" would vanish with the menu, so
  // the result is a toast once focus is back on ⋮ (#923).
  let toast = $state({ message: '', type: 'info', key: 0 })
  async function copyFromMenu() {
    const lines = formatLogLines()
    closeMore()
    const ok = await copyText(lines.join('\n'))
    toast = ok
      ? { message: `Copied ${lines.length} ${lines.length === 1 ? 'line' : 'lines'}`, type: 'success', key: toast.key + 1 }
      : { message: 'Could not copy the logs', type: 'error', key: toast.key + 1 }
  }

  function exportFromMenu() {
    closeMore()
    exportLogs()
  }

  function closeMore() {
    moreOpen = false
    moreButton?.focus()
  }

  function exportLogs() {
    const lines = formatLogLines()
    const blob = new Blob([lines.join('\n')], { type: 'text/plain' })
    const url = URL.createObjectURL(blob)
    const a = document.createElement('a')
    a.href = url
    a.download = `vault-logs-${new Date().toISOString().slice(0, 10)}.log`
    a.click()
    URL.revokeObjectURL(url)
  }

  async function openPurge() {
    confirmPurge = true
    purgeCount = null
    purgeCountFailed = false
    const seq = ++purgeCountSeq
    try {
      const { count } = await api.countActivity()
      if (seq === purgeCountSeq) purgeCount = count
    } catch {
      if (seq === purgeCountSeq) purgeCountFailed = true
    }
  }

  async function handlePurge() {
    purging = true
    try {
      await api.purgeActivity()
      confirmPurge = false
      await store.load()
    } catch (e) {
      confirmPurge = false
      // Nothing was deleted: the log stays on screen (#1029).
      toast = { message: `Couldn't purge the logs: ${e.message || 'unknown error'}`, type: 'error', key: toast.key + 1 }
    } finally {
      purging = false
    }
  }

  // Brave Shields, Safari private mode and sandboxed iframes can throw on any
  // localStorage access (see theme.svelte.js): without storage the width
  // default applies and the toggle still works for this visit.
  function readWrapChoice() {
    try {
      const saved = localStorage.getItem(WRAP_KEY)
      return saved === 'on' ? true : saved === 'off' ? false : null
    } catch {
      return null
    }
  }

  function saveWrapChoice(on) {
    try {
      localStorage.setItem(WRAP_KEY, on ? 'on' : 'off')
    } catch { /* storage blocked: keep the choice for this visit only */ }
  }
</script>

<Toast message={toast.message} type={toast.type} key={toast.key} />

<div>
  <!-- Header -->
  <div class="flex flex-col gap-3 mb-5 sm:flex-row sm:items-center sm:justify-between">
    <div class="shrink-0">
      <h1 class="text-2xl font-bold text-text">Logs</h1>
      <!-- On a phone the console needs the height more than the page needs a subtitle (#923). -->
      <p class="text-sm text-text-muted mt-1 max-sm:hidden">Unified activity and run-log output</p>
      <!-- Always rendered, so the header keeps its height when the load ends.
           Screen readers get this from the status at the end of the page. -->
      <p class="min-h-4 mt-0.5 text-xs leading-4 text-text-muted" data-history-loading aria-hidden="true">{historyLoading ? 'Loading older history…' : ''}</p>
    </div>
    <div role="group" aria-label="Log actions" class="flex flex-wrap items-center gap-2 sm:justify-end">
      <div class="inline-flex rounded-lg border border-border overflow-hidden bg-surface-3">
        <button onclick={toggleWrap} aria-pressed={wrap}
          class="px-3 py-2 text-sm transition-colors flex items-center gap-1.5 {toggleClass(wrap)}" title="Toggle line wrapping">
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 6h16M4 12h10m-10 6h10M17 15l3-3-3-3"/></svg>
          <!-- One flex item, so the accessible name stays "Wrap: on" from sm up. -->
          <span>Wrap<span class="max-sm:hidden" data-toggle-state>: {wrap ? 'on' : 'off'}</span></span>
        </button>
        <button onclick={toggleCollapse} aria-pressed={collapse}
          class="px-3 py-2 border-l border-border text-sm transition-colors flex items-center gap-1.5 {toggleClass(collapse)}" title="Fold consecutive repeats of the same line into one row (off while Details is on)">
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 6h16M4 12h16M4 18h16"/></svg>
          <!-- One flex item, so the accessible name stays "Collapse: on" from sm up. -->
          <span>Collapse<span class="max-sm:hidden" data-toggle-state>: {collapse ? 'on' : 'off'}</span></span>
        </button>
        <button onclick={toggleMeta} aria-pressed={showMeta}
          class="px-3 py-2 border-l border-border text-sm transition-colors flex items-center gap-1.5 {toggleClass(showMeta)}" title="Show the key=value metadata tail on each line">
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.info}/></svg>
          <!-- One flex item, so the accessible name stays "Details: on" from sm up. -->
          <span>Details<span class="max-sm:hidden" data-toggle-state>: {showMeta ? 'on' : 'off'}</span></span>
        </button>
      </div>
      {#if !phone}
      <button onclick={copyAllLogs} disabled={store.filtered.length === 0}
        class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text transition-colors flex items-center gap-1.5 disabled:opacity-40" title="Copy all filtered logs">
        {#if copiedAll}
          <svg aria-hidden="true" class="w-4 h-4 text-success" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/></svg>
          Copied
        {:else}
          <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.copy}/></svg>
          Copy
        {/if}
      </button>
      <button onclick={exportLogs} disabled={store.filtered.length === 0}
        class="px-3 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text transition-colors flex items-center gap-1.5 disabled:opacity-40" title="Export logs">
        <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.fileDownload}/></svg>
        Export
      </button>
      {/if}
      <!-- A replica can't purge, so at sm and up it has nothing to put here. -->
      {#if phone || !isReplicaMode()}
        <!-- svelte-ignore a11y_no_static_element_interactions -->
        <div
          class="relative"
          onkeydown={(e) => { if (e.key === 'Escape' && moreOpen) { e.preventDefault(); moreOpen = false; moreButton?.focus() } }}
          onfocusout={(e) => { if (moreOpen && !confirmPurge && !e.currentTarget.contains(e.relatedTarget)) moreOpen = false }}
        >
          <button
            bind:this={moreButton}
            type="button"
            onclick={() => { moreOpen = !moreOpen }}
            aria-haspopup="menu"
            aria-expanded={moreOpen}
            aria-label="More log actions"
            title="More actions"
            class="px-2.5 py-2 bg-surface-3 border border-border rounded-lg text-sm text-text-muted hover:text-text transition-colors inline-flex items-center justify-center"
          >
            <svg aria-hidden="true" class="w-4 h-4" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 5v.01M12 12v.01M12 19v.01"/></svg>
          </button>
          {#if moreOpen}
            <div role="menu" aria-label="More log actions" class="absolute right-0 mt-1.5 w-44 rounded-lg bg-surface-2 border border-border shadow-lg py-1 z-30">
              {#if phone}
                <button
                  type="button"
                  role="menuitem"
                  onclick={copyFromMenu}
                  disabled={store.filtered.length === 0}
                  class="w-full px-3 py-2 min-h-11 text-left text-sm text-text hover:bg-surface-3 transition-colors flex items-center gap-2 disabled:opacity-40"
                >
                  <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.copy}/></svg>
                  Copy all
                </button>
                <button
                  type="button"
                  role="menuitem"
                  onclick={exportFromMenu}
                  disabled={store.filtered.length === 0}
                  class="w-full px-3 py-2 min-h-11 text-left text-sm text-text hover:bg-surface-3 transition-colors flex items-center gap-2 disabled:opacity-40"
                >
                  <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.fileDownload}/></svg>
                  Export
                </button>
              {/if}
              {#if phone && !isReplicaMode()}
                <div role="separator" class="my-1 h-px bg-border"></div>
              {/if}
              {#if !isReplicaMode()}
              <button
                type="button"
                role="menuitem"
                onclick={openPurge}
                disabled={store.entries.length === 0}
                class="w-full px-3 py-2 text-left text-sm text-danger hover:bg-danger/10 transition-colors flex items-center gap-2 disabled:opacity-40"
              >
                <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.trash}/></svg>
                Purge all logs…
              </button>
              {/if}
            </div>
          {/if}
        </div>
      {/if}
    </div>
  </div>

  {#if isReplicaMode()}
    <div class="flex items-center gap-2.5 bg-surface-3 border border-border rounded-xl px-4 py-2.5 mb-4 text-sm text-text-muted">
      <svg aria-hidden="true" class="w-4 h-4 shrink-0" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.lock}/></svg>
      <span>Read-only replica — write actions are disabled.</span>
    </div>
  {/if}

  <!-- Filter bar: secondary filters collapse behind Filters on <640px (#749) -->
  <div data-log-filters class="flex flex-wrap items-center gap-x-3 gap-y-2 mb-4">
    <button type="button" aria-pressed={store.levelFilter === 'problems'}
      onclick={() => handleLevel(store.levelFilter === 'problems' ? '' : 'problems')}
      class="px-2.5 max-sm:px-3 py-1 max-sm:py-2 min-h-6 max-sm:min-h-11 text-xs rounded-md max-sm:rounded-lg border transition-colors {store.levelFilter === 'problems' ? 'bg-vault border-vault text-on-vault font-medium' : 'bg-surface-3 border-border text-text-muted hover:text-text'}"
      title="Show only warnings and errors">
      Problems
    </button>
    <button type="button"
      aria-expanded={mobileFiltersOpen}
      aria-controls="logs-filter-bar"
      onclick={() => { mobileFiltersOpen = !mobileFiltersOpen }}
      class="sm:hidden px-3 py-2 min-h-11 text-xs font-medium rounded-lg bg-surface-3 border transition-colors inline-flex items-center gap-1.5 {mobileFiltersOpen || activeFilterCount > 0 ? 'border-vault text-text' : 'border-border text-text-muted hover:text-text'}">
      <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M3 4a1 1 0 011-1h16a1 1 0 011 1v2.586a1 1 0 01-.293.707l-6.414 6.414a1 1 0 00-.293.707V17l-4 4v-6.586a1 1 0 00-.293-.707L3.293 7.293A1 1 0 013 6.586V4z"/></svg>
      <span>Filters{#if activeFilterCount > 0} ({activeFilterCount}){/if}</span>
    </button>
    <div id="logs-filter-bar" class="{mobileFiltersOpen ? 'contents' : 'hidden sm:contents'}">
      <div class="hidden sm:block w-px h-4 bg-border" aria-hidden="true"></div>
      <label class="flex items-center gap-1.5">
        <span class="text-2xs font-semibold uppercase tracking-wide text-text-dim">Level</span>
        <select
          value={levelChoice}
          onchange={(e) => handleLevel(e.target.value)}
          class="px-2 py-1 text-xs rounded-md bg-surface-3 border border-border text-text-muted focus:outline-none focus:ring-1 focus:ring-vault/50 {levelChoice ? 'border-vault text-text' : ''} max-lg:min-h-11"
        >
          {#each levels as lev (lev.value)}
            <option value={lev.value}>{lev.label}</option>
          {/each}
        </select>
      </label>
      <div class="hidden sm:block w-px h-4 bg-border" aria-hidden="true"></div>
      <label class="flex items-center gap-1.5">
        <span class="text-2xs font-semibold uppercase tracking-wide text-text-dim">Category</span>
        <select
          value={store.category}
          onchange={(e) => handleCategory(e.target.value)}
          class="px-2 py-1 text-xs rounded-md bg-surface-3 border border-border text-text-muted focus:outline-none focus:ring-1 focus:ring-vault/50 {store.category ? 'border-vault text-text' : ''} max-lg:min-h-11"
        >
          {#each categories as cat (cat.value)}
            <option value={cat.value}>{cat.label}</option>
          {/each}
        </select>
      </label>
      <div class="hidden sm:block w-px h-4 bg-border" aria-hidden="true"></div>
      <!-- A fixed width: the Job names grow as older history loads, and a
           dropdown sized to the longest one pushed the row sideways (#931). -->
      <label class="flex items-center gap-1.5">
        <span class="text-2xs font-semibold uppercase tracking-wide text-text-dim">Job</span>
        <select
          value={store.jobFilter}
          onchange={(e) => handleJob(e.target.value)}
          title={store.jobFilter || undefined}
          class="w-40 truncate px-2 py-1 text-xs rounded-md bg-surface-3 border border-border text-text-muted focus:outline-none focus:ring-1 focus:ring-vault/50 {store.jobFilter ? 'border-vault text-text' : ''} max-lg:min-h-11"
        >
          <option value="">All</option>
          {#if jobGroups}
            {#if jobGroups.current.length}
              <optgroup label="Current Jobs">
                {#each jobGroups.current as jobName (jobName)}
                  <option value={jobName}>{jobName}</option>
                {/each}
              </optgroup>
            {/if}
            {#if jobGroups.deleted.length}
              <optgroup label="Deleted Jobs">
                {#each jobGroups.deleted as jobName (jobName)}
                  <option value={jobName}>{jobName}</option>
                {/each}
              </optgroup>
            {/if}
          {:else}
            {#each store.jobs as jobName (jobName)}
              <option value={jobName}>{jobName}</option>
            {/each}
          {/if}
        </select>
      </label>
      <div class="hidden sm:block w-px h-4 bg-border" aria-hidden="true"></div>
      <label class="flex items-center gap-1.5">
        <span class="text-2xs font-semibold uppercase tracking-wide text-text-dim">Search</span>
        <div class="relative">
          <input
            type="text"
            value={store.search}
            oninput={(e) => { store.setSearchFilter(e.target.value); snapToPresent() }}
            placeholder="Filter logs…"
            class="px-2 py-1 pr-6 max-lg:min-h-11 text-xs rounded-md bg-surface-3 border border-border text-text-muted focus:outline-none focus:ring-1 focus:ring-vault/50 w-44 placeholder:text-text-muted {store.search ? 'border-vault text-text' : ''}"
          />
          {#if store.search}
            <button type="button" onclick={() => { store.setSearchFilter(''); snapToPresent() }}
              class="hit-target absolute right-0.5 top-1/2 -translate-y-1/2 min-w-6 min-h-6 flex items-center justify-center text-text-dim hover:text-text text-xs leading-none" title="Clear search" aria-label="Clear search">×</button>
          {/if}
        </div>
      </label>
    </div>
    {#if activeFilterCount > 0}
      <div class="hidden sm:block w-px h-4 bg-border" aria-hidden="true"></div>
      <button type="button" onclick={resetFilters}
        class="px-2 max-sm:px-3 py-1 max-sm:py-2 max-sm:min-h-11 text-xs rounded-md max-sm:rounded-lg bg-surface-3 border border-border text-text-muted hover:text-text transition-colors" title="Reset all filters">
        Reset filters
      </button>
    {/if}
  </div>

  {#if store.failedRunLogs > 0 && !store.error}
    <div class="mb-3">
      <LoadError compact title="Some run logs couldn't be loaded" onretry={retryLoad} retrying={store.loading}
        message={`${store.failedRunLogs === 1 ? '1 run shows' : `${store.failedRunLogs} runs show`} only a summary line.`} />
    </div>
  {/if}

  <!-- Console -->
  {#if store.loading && !store.loaded}
    <Spinner text="Loading logs..." />
  {:else if store.error}
    <LoadError title="Couldn't load logs" message={store.error} onretry={retryLoad} retrying={store.loading} />
  {:else if store.search && store.filtered.length === 0 && (store.searching || store.loadingOlder || store.loading)}
    <div class="py-4 text-center text-sm text-text-dim flex items-center justify-center gap-2" aria-live="polite">
      <InlineSpinner class="text-vault" />
      <span>searching older logs…</span>
    </div>
  {:else if store.filtered.length === 0}
    {@const empty = logEmptyState({ problemsOnly: store.levelFilter === 'problems', filtered: activeFilterCount > 0, hasMore: store.hasMore && store.entries.length > 0, stopped: store.historyStopped })}
    {#if empty.kind === 'loading'}
      <div class="py-4 text-center text-sm text-text-dim flex items-center justify-center gap-2" aria-live="polite">
        <InlineSpinner class="text-vault" />
        <span>{empty.text}</span>
      </div>
    {:else}
      <EmptyState title={empty.title} subtitle={empty.subtitle} description={empty.description ?? ''}
        actionLabel={empty.kind === 'partial' ? 'Try again' : ''} onaction={empty.kind === 'partial' ? () => store.loadAll() : null}>
        {#snippet iconSlot()}
          <svg aria-hidden="true" class="w-12 h-12 text-text-dim" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="1.5" d={ICONS.terminal}/></svg>
        {/snippet}
      </EmptyState>
    {/if}
  {:else}
    {#snippet presentButton()}
      <button onclick={jumpToPresent}
        class="absolute bottom-3 right-3 z-10 px-3 py-1.5 bg-vault hover:bg-vault-dark text-on-vault text-xs font-medium rounded-lg shadow-lg transition-all flex items-center gap-1.5"
        title="Jump to present">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 10l7-7m0 0l7 7m-7-7v18"/></svg>
        {#if newCount > 0}{newCount} new {newCount === 1 ? 'entry' : 'entries'}{:else}Jump to present{/if}
      </button>
    {/snippet}
    {#snippet oldestButton()}
      <button onclick={jumpToOldest} disabled={historyLoading}
        class="absolute top-1 right-3 z-10 h-6 px-2 flex items-center gap-1 text-xs bg-surface-3 border border-border rounded-md text-text-muted hover:text-text shadow-lg transition-colors disabled:opacity-40 disabled:hover:text-text-muted disabled:cursor-not-allowed"
        title={historyLoading ? 'Available once older history has loaded' : 'Jump to oldest log'} aria-label="Jump to oldest log">
        <svg aria-hidden="true" class="w-3.5 h-3.5" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M5 14l7 7m0 0l7-7m-7 7V3"/></svg>
        Oldest
      </button>
    {/snippet}
    {#if getStyle() === 'retro'}
      <div class="retro-terminal-bar" aria-hidden="true">
        <span>VAULT://LOGS</span>
        <span class="font-mono text-xs text-text-muted tabular-nums">{follow ? 'LIVE' : 'PAUSED'} · {store.filtered.length}</span>
      </div>
    {/if}
    <!-- Console wrapper: scroll container + fixed overlay buttons -->
    <div class="relative vault-console-frame" class:retro-terminal={getStyle() === 'retro'} style="max-height: 72vh">
      {#if embedded}
        <!-- Embedded, the page scrolls past a console at its natural height, so
             the buttons ride zero-height sticky rails at the top and bottom of
             the visible part instead of the console's own corners (#526). -->
        <div class="sticky z-10 h-0" style="top: var(--vault-visible-top)">
          {#if !atOldest || win.hiddenBelow}{@render oldestButton()}{/if}
        </div>
      {:else}
        {#if !atOldest || win.hiddenBelow}{@render oldestButton()}{/if}
      {/if}

      <!-- Older-batch loading spinner removed: the console now loads the
           ENTIRE history in the background (loadAll), so there is no
           user-facing "reaching further back" phase to signal — the fill is
           fast and silent, and scroll-triggered loads no longer happen once
           the buffer spans the true end (#328). -->

      <!-- Scroll container -->
      <div bind:this={box} use:rowGestures onscroll={handleScroll} oncopy={handleCopy}
        class="console-scroll bg-surface border border-border rounded-xl overflow-y-auto font-mono text-xs leading-tight h-[72vh]"
        style="overflow-anchor: none;"
        role="region" aria-label="Log console" data-log-console
      >
        {#each shownRows as row (row.key)}
          {#if row.kind === 'date'}
            <!-- Day separator. Sticky, so the day you are reading stays named
                 while you scroll through it; every row below can then drop the
                 date and show a bare time. -->
            <div class="sticky top-0 z-[2] flex items-center gap-2 pl-3 pr-24 min-h-8 bg-surface-2/95 backdrop-blur-sm border-y border-border select-none">
              <span class="text-2xs font-semibold uppercase tracking-wider text-text-muted">{row.label}</span>
              <span class="h-px flex-1 bg-border" aria-hidden="true"></span>
              <span class="text-2xs text-text-dim tabular-nums">{row.count}</span>
            </div>
          {:else}
            {@const entry = row.entry}
            {@const st = levelStyle(entry.level)}
            {@const line = formatLine(entry)}
            {@const summary = showMeta ? null : problemSummary(entry)}
            {@const text = summary ?? line.message}
            {@const open = isRowExpanded(row, expanded)}
            {@const detailsId = `log-details-${row.key}`}
            <div class={`flex max-sm:flex-wrap items-start leading-6 gap-x-2 pr-2 border-l-2 ${st.border} ${focusedId === String(entry.id) ? 'bg-vault/15' : st.row} group hover:bg-surface-2/50`} data-entry-id={entry.id}>
              <!-- One row's details, without the console-wide Details toggle. 24 px
                   controls set the row height: WCAG 2.5.8, on rows stacked tightly. -->
              {#if rowHasDetails(row, line.meta)}
                <button type="button" onclick={() => toggleExpanded(row)} aria-expanded={open} aria-controls={open ? detailsId : undefined}
                  aria-label={rowDetailsLabel(entry, rowStamp(entry.ts), row.repeat)} title={open ? 'Hide details' : 'Show details'}
                  class="w-6 h-6 shrink-0 flex items-center justify-center text-text-muted hover:text-text cursor-pointer">
                  <svg aria-hidden="true" class="w-3 h-3 transition-transform {open ? 'rotate-90' : ''}" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2.5" d={ICONS.chevronRight}/></svg>
                </button>
              {:else}
                <span class="w-6 h-6 shrink-0" aria-hidden="true"></span>
              {/if}
              <!-- Time only; the full date is on the day separator above and in
                   the tooltip, which is most of the width this row used to spend.
                   Text, tooltip and the button's name share one clock (#928). -->
              <span class="shrink-0 text-text-muted tabular-nums" title={rowStamp(entry.ts)}>{rowTime(entry.ts)}</span>
              <!-- Level pill. Colour AND text, so the console still reads in
                   the monochrome themes where every hue collapses to one ink. The
                   highlighted row's tint is too strong for the level's own colour. -->
              <span class={`shrink-0 w-[3.5rem] mt-1 leading-4 text-center rounded px-1 text-2xs uppercase tracking-wide ${st.pill} ${focusedId === String(entry.id) ? '!text-text' : ''}`} title={entry.level}>{levelLabel(entry.level)}</span>
              <span class="shrink-0 w-[7ch] truncate text-text-muted" title={entry.category}>{entry.category}</span>
              <span class="min-w-0 flex-1 flex items-center gap-1.5 max-sm:order-last max-sm:basis-full max-sm:pl-8 max-sm:pb-1">
                <!-- On a phone the cause is the reason the row exists, so it wraps there. -->
                <span data-log-message class={`${wrap ? 'whitespace-pre-wrap break-words' : 'whitespace-nowrap overflow-hidden text-ellipsis'} ${summary ? 'max-sm:whitespace-pre-wrap max-sm:break-words' : ''} shrink-0 max-w-full ${st.text} ${entry.type === 'summary' ? 'font-medium' : ''}`} title={text}>
                  {text}
                </span>
                {#if row.repeat > 1}
                  <span class="shrink-0 rounded px-1 leading-4 text-2xs tabular-nums bg-surface-3 text-text-muted" title={repeatTitle(row)}>{`×${row.repeat}`}</span>
                {/if}
                {#if showMeta && line.meta}<span class="{st.meta} min-w-0 overflow-hidden text-ellipsis whitespace-nowrap" title={line.meta}>{line.meta}</span>{/if}
              </span>
              <button type="button" onclick={() => copyRow(row)} aria-label={row.repeat > 1 ? `Copy ${row.repeat} log lines` : 'Copy log line'}
                class={`log-row-copy ${copiedId === entry.id || focusedId === String(entry.id) ? 'opacity-100' : 'opacity-0 group-hover:opacity-100 group-focus-within:opacity-100'} w-6 h-6 max-sm:ml-auto shrink-0 flex items-center justify-center text-text-muted hover:text-text transition-all cursor-pointer`} title="Copy">
                {#if copiedId === entry.id}
                  <svg aria-hidden="true" class="w-3 h-3 text-success" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.check}/></svg>
                {:else}
                  <svg aria-hidden="true" class="w-3 h-3" fill="none" viewBox="0 0 24 24" stroke="currentColor"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d={ICONS.copy}/></svg>
                {/if}
              </button>
            </div>
            {#if open}
              <LogRowDetails id={detailsId} {row} border={st.border} />
            {/if}
          {/if}
        {/each}
        <!-- End-of-history marker now sits at the BOTTOM: with newest first,
             the oldest log is the last row on the page. -->
        {#if !win.hiddenBelow && !store.hasMore && !store.pruned}
          <div data-end-marker class="min-h-8 py-1 flex flex-wrap items-center justify-center gap-x-2 text-center text-2xs text-text-dim select-none">
            <span>— End of logs —</span>
            <!-- Activity, and with it a run's log, is trimmed at startup (internal/cli/daemon.go, #1029). -->
            <span>Vault shows logs for 90 days. Older runs are in <a href="#/history" class="text-vault-text underline">History</a>.</span>
          </div>
        {/if}
      </div>
      {#if embedded}
        <div class="sticky z-10 h-0" style="bottom: var(--vault-visible-bottom)">
          {#if !follow}{@render presentButton()}{/if}
        </div>
      {:else if !follow}
        <!-- Jump to present / new-entries indicator (bottom-right whenever follow
             is off). After the console in the DOM: Tabbing into the rows scrolls
             them and turns follow off, so the button must come later in the Tab
             order to be reachable (#914). -->
        {@render presentButton()}
      {/if}
    </div>
  {/if}
</div>

<p class="sr-only" role="status" aria-live="polite" aria-atomic="true" data-log-announcer>{arrivalAnnouncement}{#if historyLoading}<span> Loading older history…</span>{/if}</p>

<ConfirmDialog
  show={confirmPurge}
  title="Purge All Logs"
  message="Permanently delete every entry in Vault's activity log?"
  confirmLabel="Purge All"
  busy={purging}
  busyLabel="Purging…"
  variant="danger"
  confirmWord="PURGE"
  confirmDisabled={purgeCount === null && !purgeCountFailed}
  source={purgeSummary.source}
  consequences={purgeSummary.consequences}
  onconfirm={handlePurge}
  oncancel={() => confirmPurge = false}
/>

<style>
  /* No hover to reveal row copy on a touch screen, so it is simply there. */
  @media (hover: none), (pointer: coarse) {
    .log-row-copy { opacity: 1; }
  }
</style>
