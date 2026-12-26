import { describe, it, expect } from 'vitest'
import { buildRows, logEmptyState, rowEntries, renderedCount, extendWindow, renderedStart, raiseWindow, oldestWindow, trimTop, trimBottom, windowSlice, isRowExpanded, toggleRowExpanded, rowHasDetails } from './logrows.js'

const NOW = new Date('2026-08-25T12:00:00')

function entry(id, ts, level = 'info', category = 'backup', message = 'msg') {
  return { id, ts, level, category, message }
}

const opts = { now: NOW }

describe('buildRows ordering', () => {
  it('renders newest first', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'info', 'backup', 'oldest'),
      entry(2, '2026-08-25T10:00:00', 'info', 'backup', 'middle'),
      entry(3, '2026-08-25T11:00:00', 'info', 'backup', 'newest'),
    ], opts)

    const messages = rows.filter(r => r.kind === 'entry').map(r => r.entry.message)
    expect(messages).toEqual(['newest', 'middle', 'oldest'])
  })

  it('leaves the caller’s array untouched', () => {
    const entries = [
      entry(1, '2026-08-25T09:00:00'),
      entry(2, '2026-08-25T10:00:00'),
    ]
    buildRows(entries, opts)
    expect(entries.map(e => e.id)).toEqual([1, 2])
  })

  it('returns no rows for an empty or missing buffer', () => {
    expect(buildRows([], opts)).toEqual([])
    expect(buildRows(null, opts)).toEqual([])
    expect(buildRows(undefined, opts)).toEqual([])
  })
})

describe('date separators', () => {
  it('opens a separator before each calendar day, newest day first', () => {
    const rows = buildRows([
      entry(1, '2026-08-23T09:00:00'),
      entry(2, '2026-08-24T09:00:00'),
      entry(3, '2026-08-25T09:00:00'),
    ], opts)

    expect(rows.filter(r => r.kind === 'date').map(r => r.label))
      .toEqual(['Today', 'Yesterday', '2026-08-23'])
    expect(rows[0].kind).toBe('date')
  })

  it('does not repeat a separator within one day', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'info', 'backup', 'a'),
      entry(2, '2026-08-25T10:00:00', 'info', 'backup', 'b'),
      entry(3, '2026-08-25T11:00:00', 'info', 'backup', 'c'),
    ], opts)
    expect(rows.filter(r => r.kind === 'date')).toHaveLength(1)
  })

  it('counts the entries that fall under each separator', () => {
    const rows = buildRows([
      entry(1, '2026-08-24T09:00:00', 'info', 'backup', 'a'),
      entry(2, '2026-08-25T09:00:00', 'info', 'backup', 'b'),
      entry(3, '2026-08-25T10:00:00', 'info', 'backup', 'c'),
    ], opts)
    const dates = rows.filter(r => r.kind === 'date')
    expect(dates.map(d => [d.label, d.count])).toEqual([['Today', 2], ['Yesterday', 1]])
  })
})

describe('collapsing consecutive duplicates', () => {
  it('folds an identical run into one row carrying the count', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'Health check: plex'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'Health check: plex'),
      entry(3, '2026-08-25T09:00:02', 'warn', 'health', 'Health check: plex'),
    ], opts)

    const entryRows = rows.filter(r => r.kind === 'entry')
    expect(entryRows).toHaveLength(1)
    expect(entryRows[0].repeat).toBe(3)
  })

  it('shows the newest timestamp of the run, since that is the row the user reads', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T09:00:09', 'warn', 'health', 'same'),
    ], opts)
    expect(rows.find(r => r.kind === 'entry').entry.id).toBe(2)
  })

  it('keeps every folded entry reachable for copy and export', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'same'),
    ], opts)
    expect(rowEntries(rows.find(r => r.kind === 'entry')).map(e => e.id)).toEqual([2, 1])
  })

  it('folds lines that differ only in their key=value tail — they read as one line', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'info', 'backup', 'Uploaded recyclarr, file=a.tar'),
      entry(2, '2026-08-25T09:00:01', 'info', 'backup', 'Uploaded recyclarr, file=b.tar'),
      entry(3, '2026-08-25T09:00:02', 'info', 'backup', 'Uploaded recyclarr, file=c.tar'),
    ], opts)

    const entryRows = rows.filter(r => r.kind === 'entry')
    expect(entryRows).toHaveLength(1)
    expect(entryRows[0].repeat).toBe(3)
    // every original line still reachable, so nothing is lost to the fold
    expect(rowEntries(entryRows[0]).map(e => e.id)).toEqual([3, 2, 1])
  })

  it('keeps similar-but-different lines apart — the differing part is the point', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'Health check: plex'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'Health check: sonarr'),
    ], opts)
    expect(rows.filter(r => r.kind === 'entry')).toHaveLength(2)
  })

  it('does not fold across a different level or category', () => {
    const sameText = 'identical text'
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'info', 'health', sameText),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', sameText),
      entry(3, '2026-08-25T09:00:02', 'warn', 'backup', sameText),
    ], opts)
    expect(rows.filter(r => r.kind === 'entry')).toHaveLength(3)
  })

  it('does not fold across a day boundary — a separator sits between them', () => {
    const rows = buildRows([
      entry(1, '2026-08-24T23:59:59', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T00:00:01', 'warn', 'health', 'same'),
    ], opts)
    expect(rows.filter(r => r.kind === 'entry')).toHaveLength(2)
  })

  it('does not fold a run that is interrupted', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'different'),
      entry(3, '2026-08-25T09:00:02', 'warn', 'health', 'same'),
    ], opts)
    const entryRows = rows.filter(r => r.kind === 'entry')
    expect(entryRows).toHaveLength(3)
    expect(entryRows.every(r => r.repeat === 1)).toBe(true)
  })

  it('gives every entry its own row when collapsing is off', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'same'),
      entry(3, '2026-08-25T09:00:02', 'warn', 'health', 'same'),
    ], { ...opts, collapse: false })

    const entryRows = rows.filter(r => r.kind === 'entry')
    expect(entryRows).toHaveLength(3)
    expect(entryRows.every(r => r.repeat === 1)).toBe(true)
  })

  it('counts a folded run once per hidden entry under its date separator', () => {
    const rows = buildRows([
      entry(1, '2026-08-25T09:00:00', 'warn', 'health', 'same'),
      entry(2, '2026-08-25T09:00:01', 'warn', 'health', 'same'),
    ], opts)
    expect(rows.find(r => r.kind === 'date').count).toBe(2)
  })
})

describe('row keys', () => {
  it('are unique so keyed each-blocks do not collide', () => {
    const rows = buildRows([
      entry(1, '2026-08-24T09:00:00', 'info', 'backup', 'a'),
      entry('rl-7', '2026-08-25T09:00:00', 'info', 'backup', 'b'),
      entry(2, '2026-08-25T10:00:00', 'info', 'backup', 'c'),
    ], opts)
    const keys = rows.map(r => r.key)
    expect(new Set(keys).size).toBe(keys.length)
  })

  it('stringify numeric and run-log ids alike', () => {
    const rows = buildRows([entry('rl-7', '2026-08-25T09:00:00')], opts)
    expect(rows.find(r => r.kind === 'entry').key).toBe('rl-7')
  })
})

describe('render window (#507)', () => {
  const mk = (n) => Array.from({ length: n }, (_, i) => ({ kind: 'entry', key: `k${i}` }))

  it('renders the base window by default, or every row when there are fewer', () => {
    expect(renderedCount(mk(1000), null, 200)).toBe(200)
    expect(renderedCount(mk(50), null, 200)).toBe(50)
    expect(renderedCount([], null, 200)).toBe(0)
  })

  it('extends by a step and clamps at the last row', () => {
    const rows = mk(450)
    let a = extendWindow(rows, 200, 200)
    expect(a).toEqual({ key: 'k399', count: 400 })
    expect(renderedCount(rows, a, 200)).toBe(400)
    a = extendWindow(rows, 400, 200)
    expect(a).toEqual({ key: 'k449', count: 450 })
    expect(renderedCount(rows, a, 200)).toBe(450)
    expect(extendWindow([], 0, 200)).toBeNull()
    expect(extendWindow(rows, -5, 10)).toEqual({ key: 'k9', count: 10 })
  })

  it('keeps the anchored row rendered when newer rows arrive at the top', () => {
    const rows = mk(1000)
    const anchor = extendWindow(rows, 200, 200) // k399, 400 rows
    const grown = [...Array.from({ length: 30 }, (_, i) => ({ kind: 'entry', key: `new${i}` })), ...rows]
    expect(renderedCount(grown, anchor, 200)).toBe(430)
    expect(grown[429].key).toBe('k399')
  })

  it('falls back to the anchored depth when the key is gone, never below base', () => {
    const rows = mk(1000)
    expect(renderedCount(rows, { key: 'gone', count: 600 }, 200)).toBe(600)
    expect(renderedCount(rows, { key: 'gone', count: 5000 }, 200)).toBe(1000)
    expect(renderedCount(rows, { key: 'gone', count: 10 }, 200)).toBe(200)
  })
})

describe('render window top edge (#507)', () => {
  const mk = (n) => Array.from({ length: n }, (_, i) => ({ kind: 'entry', key: `k${i}` }))

  it('starts at the newest row by default', () => {
    expect(renderedStart(mk(10), null)).toBe(0)
  })

  it('jumps to the oldest base rows only', () => {
    const rows = mk(1000)
    const w = oldestWindow(rows, 200)
    expect(w.top).toEqual({ key: 'k800', index: 800 })
    expect(w.bottom).toEqual({ key: 'k999', count: 1000 })
    expect(renderedStart(rows, w.top)).toBe(800)
    expect(renderedCount(rows, w.bottom, 200)).toBe(1000)
    expect(oldestWindow(mk(50), 200)).toEqual({ top: null, bottom: { key: 'k49', count: 50 } })
    expect(oldestWindow([], 200)).toEqual({ top: null, bottom: null })
  })

  it('raises the top edge by a step and returns to the live edge at zero', () => {
    const rows = mk(1000)
    expect(raiseWindow(rows, 800, 200)).toEqual({ key: 'k600', index: 600 })
    expect(raiseWindow(rows, 150, 200)).toBeNull()
    expect(raiseWindow(rows, 200, 200)).toBeNull()
    expect(raiseWindow([], 5, 1)).toBeNull()
  })

  it('keeps the top edge on its row when newer lines arrive', () => {
    const rows = mk(1000)
    const top = { key: 'k800', index: 800 }
    const grown = [{ kind: 'entry', key: 'new' }, ...rows]
    expect(renderedStart(grown, top)).toBe(801)
    expect(renderedStart(rows, { key: 'gone', index: 700 })).toBe(700)
    // Never past the start of the oldest base window, so rows stay visible.
    expect(renderedStart(mk(10), { key: 'gone', index: 700 })).toBe(0)
    expect(renderedStart(mk(1000), { key: 'gone', index: 950 })).toBe(800)
  })
})

describe('render window cap (#507)', () => {
  const mk = (n) => Array.from({ length: n }, (_, i) => ({ kind: 'entry', key: `k${i}` }))

  it('drops the oldest-above rows when growing down past the cap', () => {
    const rows = mk(2000)
    expect(trimTop(rows, null, 0, 600, 600)).toBeNull()
    expect(trimTop(rows, null, 0, 800, 600)).toEqual({ key: 'k200', index: 200 })
    const keep = { key: 'k10', index: 10 }
    expect(trimTop(rows, keep, 10, 400, 600)).toBe(keep)
  })

  it('drops the rows below when growing up past the cap', () => {
    const rows = mk(2000)
    const bottom = { key: 'k1999', count: 2000 }
    expect(trimBottom(rows, bottom, 1400, 2000, 600)).toBe(bottom)
    expect(trimBottom(rows, bottom, 1200, 2000, 600)).toEqual({ key: 'k1799', count: 1800 })
  })
})

describe('window slice date header (#507)', () => {
  const rows = [
    { kind: 'date', key: 'day-2' }, { kind: 'entry', key: 'a' }, { kind: 'entry', key: 'b' },
    { kind: 'date', key: 'day-1' }, { kind: 'entry', key: 'c' }, { kind: 'entry', key: 'd' },
  ]
  const keys = (r) => r.map((x) => x.key)

  it('leads a mid-day slice with that day\'s separator', () => {
    expect(keys(windowSlice(rows, 2, 6))).toEqual(['day-2', 'b', 'day-1', 'c', 'd'])
    expect(keys(windowSlice(rows, 5, 6))).toEqual(['day-1', 'd'])
  })

  it('leaves a slice that starts on a separator, or is empty, alone', () => {
    expect(keys(windowSlice(rows, 0, 3))).toEqual(['day-2', 'a', 'b'])
    expect(keys(windowSlice(rows, 3, 5))).toEqual(['day-1', 'c'])
    expect(windowSlice(rows, 6, 6)).toEqual([])
    expect(keys(windowSlice([{ kind: 'entry', key: 'x' }], 0, 1))).toEqual(['x'])
  })
})

describe('folding warnings and errors (#534)', () => {
  const at = (id) => `2026-08-25T09:00:${String(id).padStart(2, '0')}`
  const line = (id, level, message, meta) => ({ ...entry(id, at(id), level, 'health', message), meta })
  const shape = (entries) => buildRows(entries, opts).filter((r) => r.kind === 'entry').map((r) => r.repeat)

  it('folds the same container, status and error, whatever else differs', () => {
    expect(shape([
      line(1, 'warn', 'Health check, container=plex, attempt=1, status=unhealthy, error=one'),
      line(2, 'warn', 'Health check, container=plex, attempt=2, status=unhealthy, error=one'),
    ])).toEqual([2])
  })

  it('keeps different errors apart, since a fold shows only one', () => {
    expect(shape([
      line(1, 'warn', 'Health check, container=plex, status=unhealthy, error=one'),
      line(2, 'warn', 'Health check, container=plex, status=unhealthy, error=two'),
    ])).toEqual([1, 1])
  })

  it.each([
    ['a different container', 'Health check, container=plex, status=failed', 'Health check, container=sonarr, status=failed'],
    ['a different status', 'Health check, container=plex, status=failed', 'Health check, container=plex, status=unhealthy'],
    ['a different destination', 'Storage health check, destination=a, status=failed', 'Storage health check, destination=b, status=failed'],
    ['an identifier on only one line', 'Health check, container=plex', 'Health check'],
  ])('keeps %s apart', (_name, a, b) => {
    expect(shape([line(1, 'warn', a), line(2, 'warn', b)])).toEqual([1, 1])
    expect(shape([line(1, 'error', a), line(2, 'error', b)])).toEqual([1, 1])
  })

  it('separates on structured identifiers too', () => {
    expect(shape([
      line(1, 'warn', 'Storage health check', { storage_dest_id: 1 }),
      line(2, 'warn', 'Storage health check', { storage_dest_id: 2 }),
    ])).toEqual([1, 1])
  })

  it('folds problems with no identifier at all', () => {
    expect(shape([line(1, 'warn', 'Disk low'), line(2, 'warn', 'Disk low')])).toEqual([2])
  })

  it('still folds routine rows over a differing tail', () => {
    expect(shape([
      line(1, 'info', 'Health check, container=plex, status=ok'),
      line(2, 'info', 'Health check, container=sonarr, status=running'),
    ])).toEqual([2])
  })

  it('keeps a row\'s key when a newer line folds in at the top', () => {
    const older = [line(1, 'info', 'Tick'), line(2, 'info', 'Tick')]
    const key = (entries) => buildRows(entries, opts).find((r) => r.kind === 'entry').key
    expect(key([...older, line(3, 'info', 'Tick')])).toBe(key(older))
  })
})

describe('row expansion (#534)', () => {
  const folded = () => buildRows([
    entry(1, '2026-08-25T09:00:00', 'info', 'backup', 'Tick'),
    entry(2, '2026-08-25T09:00:01', 'info', 'backup', 'Tick'),
  ], opts).find((r) => r.kind === 'entry')

  it('opens through the representative and stays open as the row grows', () => {
    const open = toggleRowExpanded(folded(), new Set())
    expect([...open]).toEqual([2])
    const grown = buildRows([
      entry(1, '2026-08-25T09:00:00', 'info', 'backup', 'Tick'),
      entry(2, '2026-08-25T09:00:01', 'info', 'backup', 'Tick'),
      entry(3, '2026-08-25T09:00:02', 'info', 'backup', 'Tick'),
    ], opts).find((r) => r.kind === 'entry')
    expect(isRowExpanded(grown, open)).toBe(true)
    expect(toggleRowExpanded(grown, open).size).toBe(0)
  })

  it('leaves other rows alone', () => {
    const other = { id: 9 }
    const open = toggleRowExpanded(folded(), new Set([other.id]))
    expect(open.has(9)).toBe(true)
    expect(isRowExpanded(folded(), new Set([9]))).toBe(false)
    expect(isRowExpanded(folded(), new Set())).toBe(false)
  })

  it('offers details only when the row hides something', () => {
    expect(rowHasDetails({ repeat: 1 }, '')).toBe(false)
    expect(rowHasDetails({ repeat: 1 }, 'a=b')).toBe(true)
    expect(rowHasDetails({ repeat: 2 }, '')).toBe(true)
  })
})

describe('collapsing problems with different causes (#534)', () => {
  const upload = (id, tail) => entry(id, `2026-08-21T10:00:0${id}`, 'error', 'backup', `Upload failed, ${tail}`)

  it('never folds two causes into one row', () => {
    const rows = buildRows([upload(1, 'file=a.tar, error=disk full'), upload(2, 'file=b.tar, error=permission denied')], opts).filter((r) => r.kind === 'entry')
    expect(rows).toHaveLength(2)
  })

  it('still folds a repeat of the same cause', () => {
    const rows = buildRows([upload(1, 'file=a.tar, error=disk full'), upload(2, 'file=a.tar, error=disk full')], opts).filter((r) => r.kind === 'entry')
    expect(rows).toHaveLength(1)
    expect(rows[0].repeat).toBe(2)
  })
})

describe('logEmptyState', () => {
  it.each([
    [{ problemsOnly: true }, 'empty', 'No problems'],
    [{}, 'empty', 'No logs'],
    [{ filtered: true }, 'empty', 'No matching logs'],
    [{ problemsOnly: true, hasMore: true, stopped: true }, 'partial', 'No problems in the logs loaded so far'],
    [{ hasMore: true, stopped: true }, 'partial', 'No matching logs loaded so far'],
  ])('%j', (input, kind, title) => {
    expect(logEmptyState(input)).toMatchObject({ kind, title })
  })

  it.each([
    [{ problemsOnly: true, hasMore: true }, 'Checking older logs for problems…'],
    [{ hasMore: true }, 'Loading older logs…'],
  ])('never claims anything while %j loads', (input, text) => {
    expect(logEmptyState(input)).toEqual({ kind: 'loading', text })
  })
})

describe('buildRows folding entries with no level or category', () => {
  const entry = (id, fields = {}) => ({ id, ts: '2026-10-20T12:00:00Z', message: 'Same line', ...fields })
  const now = new Date('2026-10-20T13:00:00Z')
  const repeats = (entries) => buildRows(entries, { collapse: true, now }).filter((r) => r.kind === 'entry').map((r) => r.repeat)

  it('folds them together, reading a missing level as info', () => {
    expect(repeats([entry('a'), entry('b'), entry('c', { level: 'info' })])).toEqual([3])
  })

  it('keeps them apart from the same line at another level or category', () => {
    expect(repeats([entry('a'), entry('b', { level: 'error' })])).toEqual([1, 1])
    expect(repeats([entry('a'), entry('b', { category: 'backup' })])).toEqual([1, 1])
  })
})
