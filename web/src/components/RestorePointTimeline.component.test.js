import { afterEach, describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

const embedded = vi.hoisted(() => ({ value: false }))
const scrollHostTo = vi.hoisted(() => vi.fn())
vi.mock('../lib/runtime-config.js', async (original) => ({ ...(await original()), isEmbedded: () => embedded.value }))
vi.mock('../lib/embed.js', async (original) => ({ ...(await original()), scrollHostTo }))

import RestorePointTimeline from './RestorePointTimeline.svelte'

const point = (id, created_at) => ({ id, created_at, size_bytes: 1024, backup_type: 'full', job_name: 'Job', metadata: '{}' })
const POINTS = [point(1, '2026-10-30T10:00:00Z'), point(2, '2026-11-01T10:00:00Z')]

describe('RestorePointTimeline day jumps', () => {
  beforeEach(() => {
    scrollHostTo.mockClear()
    Element.prototype.scrollIntoView = vi.fn()
  })

  it('scrolls the host page when embedded', async () => {
    embedded.value = true
    render(RestorePointTimeline, { points: POINTS })
    const [day] = screen.getByRole('group', { name: 'Backup activity by day' }).querySelectorAll('button')
    await fireEvent.click(day)
    expect(scrollHostTo).toHaveBeenCalledTimes(1)
    expect(Element.prototype.scrollIntoView).not.toHaveBeenCalled()
  })

  it('scrolls the element itself when standalone', async () => {
    embedded.value = false
    render(RestorePointTimeline, { points: POINTS })
    const [day] = screen.getByRole('group', { name: 'Backup activity by day' }).querySelectorAll('button')
    await fireEvent.click(day)
    expect(Element.prototype.scrollIntoView).toHaveBeenCalledTimes(1)
    expect(scrollHostTo).not.toHaveBeenCalled()
  })
})

describe('RestorePointTimeline on a Destination that supports less (#1123)', () => {
  it('offers no drill and no deletion there', () => {
    const drills = { canDrill: () => true, isRunning: () => false, badgeFor: () => null, start: () => {} }
    const storageList = [{ id: 1, name: 'Full' }, { id: 2, name: 'Bare', supports: { restore_drills: false, delete_backups: false } }]
    const points = POINTS.map((p) => ({ ...p, storage_dest_id: p.id }))
    render(RestorePointTimeline, { points, drills, storageList, onDelete: () => {} })
    expect(screen.getAllByRole('button', { name: /^Delete restore point/ })).toHaveLength(1)
    expect(screen.getAllByRole('button', { name: /[Dd]rill/ })).toHaveLength(1)
  })
})

describe('RestorePointTimeline and a backup that was not found (#1128)', () => {
  it('marks it and says why', () => {
    render(RestorePointTimeline, { points: [POINTS[0], { ...POINTS[1], unavailable_reason: 'The server shows no backup of this Job.' }] })
    expect(screen.getAllByText('Unavailable')).toHaveLength(1)
    expect(screen.getByText('The server shows no backup of this Job.')).toBeTruthy()
  })
})

describe('RestorePointTimeline points (#704)', () => {
  const job = (id, created_at, extra = {}) => ({ ...point(id, created_at), jobId: 7, jobName: 'Docker & Appdata', ...extra })

  it('exposes the chosen point as pressed and keeps actions outside the point button', async () => {
    const onSelect = vi.fn()
    const onDelete = vi.fn()
    render(RestorePointTimeline, { points: [job(1, '2026-11-01T10:00:00Z')], selectedId: 1, onSelect, onDelete })
    const choose = screen.getByRole('button', { name: /^Restore point .*Docker & Appdata/ })
    expect(choose.getAttribute('aria-pressed')).toBe('true')
    const del = screen.getByRole('button', { name: /^Delete restore point/ })
    expect(choose.contains(del)).toBe(false)
    expect(choose.querySelector('button, input, a')).toBeNull()

    await fireEvent.click(del)
    expect(onDelete).toHaveBeenCalledTimes(1)
    expect(onSelect).not.toHaveBeenCalled()

    await fireEvent.click(choose)
    expect(onSelect).toHaveBeenCalledTimes(1)
  })

  it('shows a point as plain content, not a pressable choice, when nothing can be chosen (#936)', () => {
    const onDelete = vi.fn()
    render(RestorePointTimeline, { points: [job(1, '2026-11-01T10:00:00Z')], onDelete })
    expect(screen.queryByRole('button', { name: /^Restore point / })).toBeNull()
    expect(document.querySelector('[aria-pressed]')).toBeNull()
    expect(screen.getByText(/Docker & Appdata/).closest('li')).toBeTruthy()
    expect(screen.getByRole('button', { name: /^Delete restore point/ })).toBeTruthy()
  })

  it('labels a day with h3 and names the backup types and count in the strip', () => {
    render(RestorePointTimeline, {
      points: [
        job(3, '2026-11-01T12:00:00Z', { backup_type: 'incremental' }),
        job(2, '2026-11-01T10:00:00Z'),
        job(1, '2026-10-30T10:00:00Z', { backup_type: 'incremental' }),
      ],
    })
    expect(screen.getAllByRole('heading', { level: 3 })).toHaveLength(2)
    expect(screen.queryAllByRole('heading', { level: 4 })).toHaveLength(0)
    const bars = screen.getByRole('group', { name: 'Backup activity by day' }).querySelectorAll('button')
    expect(bars[0].getAttribute('aria-label')).toMatch(/1 restore point \(incremental\)/)
    expect(bars[1].getAttribute('aria-label')).toMatch(/2 restore points \(1 full, 1 incremental\)/)
  })

  it('pluralises the coverage count', () => {
    const item = { name: 'plex', jobs: [{ id: 7 }] }
    render(RestorePointTimeline, {
      points: [job(1, '2026-11-01T10:00:00Z', { metadata: JSON.stringify({ item_sizes: { plex: 1 } }) })],
      selectedItems: [item],
    })
    expect(screen.getByText('Contains the selected item')).toBeTruthy()
  })

  // Green means Verified only (#932): full coverage is neutral ink.
  it('shows full coverage in neutral ink and keeps green for Verified', () => {
    const item = { name: 'plex', jobs: [{ id: 7 }] }
    render(RestorePointTimeline, {
      points: [job(1, '2026-11-01T10:00:00Z', { metadata: JSON.stringify({ item_sizes: { plex: 1 }, verified: true }) })],
      selectedItems: [item],
    })
    const coverage = screen.getByText('Contains the selected item')
    expect(coverage.className).not.toMatch(/success|emerald/)
    expect(coverage.className).toMatch(/\btext-text\b/)
    expect(screen.getByText('Verified').className).toMatch(/\btext-success\b/)
  })
})

describe('RestorePointTimeline Restore Drills (#793)', () => {
  const rp = (id) => ({ ...point(id, '2026-11-01T10:00:00Z'), job_id: 3, jobName: 'Apps' })
  function tracker(over = {}) {
    return {
      error: '',
      running: null,
      startingId: null,
      canDrill: () => true,
      badgeFor: (p) => (p.id === 1 ? { label: 'Drilled', tone: 'bg-success/15 text-success', icon: 'M0 0' } : p.id === 2 ? { label: 'Drill Failed', tone: 'bg-danger/15 text-danger', icon: 'M0 0' } : null),
      isRunning: () => false,
      start: vi.fn(),
      ...over,
    }
  }

  it('shows Drilled and Drill Failed badges in words and a separate drill action', async () => {
    const drills = tracker()
    render(RestorePointTimeline, { points: [rp(1), rp(2), rp(3)], drills, onSelect: vi.fn() })
    expect(screen.getByText('Drilled')).toBeTruthy()
    expect(screen.getByText('Drill Failed')).toBeTruthy()
    const actions = screen.getAllByRole('button', { name: /^Run Restore Drill on restore point/ })
    expect(actions).toHaveLength(3)
    const choose = screen.getAllByRole('button', { name: /^Restore point / })[0]
    expect(choose.contains(actions[0])).toBe(false)
    await fireEvent.click(actions[0])
    expect(drills.start).toHaveBeenCalledTimes(1)
  })

  it('disables the action while a drill runs and shows start errors', () => {
    render(RestorePointTimeline, {
      points: [rp(1), rp(2)],
      drills: tracker({ running: { id: 9, restore_point_id: 1 }, isRunning: (p) => p.id === 1, error: 'Another Restore Drill is running. Try again when it finishes.' }),
    })
    expect(screen.getByRole('button', { name: /^Restore Drill running on/ }).disabled).toBe(true)
    expect(screen.getByRole('button', { name: /^Run Restore Drill on/ }).disabled).toBe(true)
    expect(screen.getByRole('alert').textContent).toMatch(/Another Restore Drill/)
  })

  it('offers no drill action when the Job has no Database Dumps', () => {
    render(RestorePointTimeline, { points: [rp(3)], drills: tracker({ canDrill: () => false }) })
    expect(screen.queryByRole('button', { name: /Restore Drill/ })).toBeNull()
  })
})

describe('RestorePointTimeline Digest-Only Container Backups (#665 / #878)', () => {
  const digestWeb = 'docker.io/library/nginx@sha256:' + 'a'.repeat(64)
  const digestApi = 'ghcr.io/org/api@sha256:' + 'b'.repeat(64)

  const digestPoint = {
    ...point(10, '2026-12-10T10:00:00Z'),
    jobId: 7,
    jobName: 'Classic Containers',
    metadata: JSON.stringify({
      item_sizes: { web: 2048, api: 4096, local: 8192 },
      item_types: { web: 'container', api: 'container', local: 'container' },
      item_image_formats: { web: 'digest', api: 'digest', local: 'archive' },
      item_image_digests: { web: digestWeb, api: digestApi },
    }),
  }

  const archivePoint = {
    ...point(11, '2026-12-09T10:00:00Z'),
    jobId: 7,
    jobName: 'Classic Containers',
    metadata: JSON.stringify({
      item_sizes: { web: 74_000_000 },
      item_types: { web: 'container' },
      item_image_formats: { web: 'archive' },
    }),
  }

  it('displays the Digest-only badge and recorded digest for digest-only container points and omits them on archive points', () => {
    render(RestorePointTimeline, {
      points: [digestPoint, archivePoint],
      selectedItems: [{ type: 'container', name: 'web', jobs: [{ id: 7 }] }],
    })
    const badges = document.querySelectorAll('[data-digest-only-badge]')
    expect(badges).toHaveLength(1)
    expect(badges[0].textContent?.trim()).toBe('Digest-only')
    expect(screen.getByText(digestWeb)).toBeTruthy()
    expect(screen.queryByText(digestApi)).toBeNull()
  })

  it('lists each digest when multiple digest-only containers are selected and hides the badge when only an archive container is selected', () => {
    const { unmount } = render(RestorePointTimeline, {
      points: [digestPoint],
      selectedItems: [
        { type: 'container', name: 'web', jobs: [{ id: 7 }] },
        { type: 'container', name: 'api', jobs: [{ id: 7 }] },
      ],
    })
    expect(document.querySelectorAll('[data-digest-only-badge]')).toHaveLength(1)
    expect(screen.getByText(digestWeb)).toBeTruthy()
    expect(screen.getByText(digestApi)).toBeTruthy()
    unmount()

    render(RestorePointTimeline, {
      points: [digestPoint],
      selectedItems: [{ type: 'container', name: 'local', jobs: [{ id: 7 }] }],
    })
    expect(document.querySelectorAll('[data-digest-only-badge]')).toHaveLength(0)
    expect(screen.queryByText(digestWeb)).toBeNull()
  })
})

describe('RestorePointTimeline colours (#937)', () => {
  const typed = (id, created_at, backup_type) => ({ ...point(id, created_at), backup_type })
  const POINTS3 = [typed(1, '2026-10-30T10:00:00Z', 'incremental'), typed(2, '2026-11-01T10:00:00Z', 'full'), typed(3, '2026-11-01T11:00:00Z', 'differential')]

  it('draws density bars in a neutral ink, filled for a full backup and outlined otherwise', () => {
    render(RestorePointTimeline, { points: POINTS3 })
    const buttons = [...screen.getByRole('group', { name: 'Backup activity by day' }).querySelectorAll('button')]
    expect(buttons).toHaveLength(2)
    const barFor = (re) => /** @type {Element} */ (buttons.find((b) => re.test(b.getAttribute('aria-label') ?? ''))?.querySelector('span'))
    const incrementalOnly = barFor(/\(incremental\)/)
    const withFull = barFor(/1 full/)
    expect(incrementalOnly.className).toMatch(/\bborder-text-dim\b/)
    expect(incrementalOnly.className).toMatch(/\bbg-transparent\b/)
    expect(withFull.className).toMatch(/\bbg-text-dim\b/)
    for (const bar of [incrementalOnly, withFull]) expect(bar.className).not.toMatch(/vault|warning|success/)
  })

  it('marks each backup type with a hue, not a status colour', () => {
    const { container } = render(RestorePointTimeline, { points: POINTS3 })
    const markers = Object.fromEntries([...container.querySelectorAll('[data-backup-type-marker]')]
      .map((el) => [el.getAttribute('data-backup-type-marker'), el.className]))
    expect(markers.full).toMatch(/\bbg-hue-blue-bg\b/)
    expect(markers.differential).toMatch(/\bbg-hue-purple-bg\b/)
    expect(markers.incremental).toMatch(/\bbg-transparent\b.*\bborder-hue-blue-bg\b/)
    for (const cls of Object.values(markers)) expect(cls).not.toMatch(/vault|warning|success/)
  })
})

describe('RestorePointTimeline times follow the Unraid time format (#928)', () => {
  // A local-time timestamp, so the expected hour is the same in every timezone.
  const afternoon = new Date(2026, 10, 1, 13, 5, 0).toISOString()

  afterEach(() => {
    delete window.__VAULT_RUNTIME_CONFIG__
  })

  it('shows am/pm with 12h', () => {
    window.__VAULT_RUNTIME_CONFIG__ = { timeFormat: '12h' }
    render(RestorePointTimeline, { points: [point(1, afternoon)], onSelect: vi.fn() })
    const time = screen.getByText(/^01:05\s(am|pm)$/i)
    expect(time).toBeTruthy()
    expect(screen.getByRole('button', { name: /01:05\s(am|pm)/i })).toBeTruthy()
  })

  it('shows a 24-hour clock with 24h', () => {
    window.__VAULT_RUNTIME_CONFIG__ = { timeFormat: '24h' }
    render(RestorePointTimeline, { points: [point(1, afternoon)] })
    expect(screen.getByText('13:05')).toBeTruthy()
    expect(screen.queryByText(/\b(am|pm)\b/i)).toBeNull()
  })
})
