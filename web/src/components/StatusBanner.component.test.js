// The status banner (#527): real links, and a live region that only speaks when
// the verdict changes.
import { describe, expect, it } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'
import { tick } from 'svelte'
import StatusBanner from './StatusBanner.svelte'
import { deriveBackupStatus } from '../lib/backupStatus.js'

const SUMMARY = { health_score: 100, protected_items: 7, recent_success: 5, recent_failed: 0 }
const READY = { hasStorage: true, hasJobs: true, protectedCount: 7, total: 7, summary: SUMMARY }
const live = () => screen.getByRole('status')

describe('StatusBanner', () => {
  it('shows the verdict in a named region with a heading', () => {
    render(StatusBanner, { status: deriveBackupStatus(READY) })
    const region = screen.getByRole('region', { name: 'Backup status' })
    expect(within(region).getByRole('heading', { level: 2, name: 'Backups healthy' })).toBeTruthy()
    expect(within(region).getByText('All 7 items protected.')).toBeTruthy()
    expect(region.dataset.state).toBe('healthy')
  })

  it('renders one real link per action, each with its own href', () => {
    render(StatusBanner, { status: deriveBackupStatus({ ...READY, failures: 1, unprotected: 2 }) })
    const links = screen.getAllByRole('link')
    expect(links.map((a) => [a.textContent.replace('→', '').trim(), a.getAttribute('href')])).toEqual([
      ['Review failures', '#/history?status=failed&review=outstanding'],
      ['Add to a backup job', '#/jobs'],
    ])
  })

  it('renders no links when there is nothing to do', () => {
    render(StatusBanner, { status: deriveBackupStatus(READY) })
    expect(screen.queryAllByRole('link')).toEqual([])
  })

  it('omits the detail line when there is none', () => {
    const { container } = render(StatusBanner, { status: deriveBackupStatus({ loading: true }) })
    expect(container.querySelector('h2 + p')).toBeNull()
  })

  it.each([
    ['success', READY, 'bg-success/10'],
    ['warning', { ...READY, unprotected: 1 }, 'bg-warning/10'],
    ['danger', { ...READY, failures: 1 }, 'bg-danger/10'],
    ['info', {}, 'bg-info/10'],
    ['neutral', { loading: true }, 'bg-surface-3'],
  ])('styles the %s tone', (_tone, input, expected) => {
    render(StatusBanner, { status: deriveBackupStatus(input) })
    expect(screen.getByRole('region').className).toContain(expected)
  })

  it('keeps nothing truncated', () => {
    const { container } = render(StatusBanner, { status: deriveBackupStatus({ ...READY, failures: 1 }) })
    expect(container.querySelector('.truncate')).toBeNull()
  })

  describe('one row per issue (#920)', () => {
    const FOUR = { ...READY, failures: 1, unprotected: 1, total: 26, criticalAnomalies: 4, summary: { ...SUMMARY, server_key_at_risk: true } }
    const rows = () => within(screen.getByRole('list', { name: 'Issues' })).getAllByRole('listitem')

    it('renders each issue as its own row with its summary and its link, danger first', () => {
      render(StatusBanner, { status: deriveBackupStatus(FOUR) })
      expect(rows().map((row) => [
        row.dataset.severity,
        row.querySelector('[data-issue-summary]').textContent,
        within(row).getByRole('link').getAttribute('href'),
      ])).toEqual([
        ['danger', '1 recent failure', '#/history?status=failed&review=outstanding'],
        ['danger', '4 critical anomalies open', '#/anomalies?severity=critical'],
        ['warning', '1 of 26 items unprotected', '#/jobs'],
        ['warning', 'vault.key is the only key to your deduplicated backups', '#/settings/security'],
      ])
      expect(within(rows()[1]).getByRole('link', { name: 'Review anomalies' })).toBeTruthy()
    })

    it('gives only the first danger issue the primary style', () => {
      render(StatusBanner, { status: deriveBackupStatus(FOUR) })
      const primary = screen.getAllByRole('link').filter((a) => a.classList.contains('btn-primary'))
      expect(primary.map((a) => a.getAttribute('href'))).toEqual(['#/history?status=failed&review=outstanding'])
    })

    it('has no primary link when every issue is a warning', () => {
      render(StatusBanner, { status: deriveBackupStatus({ ...READY, unprotected: 1, warnings: 1 }) })
      expect(rows()).toHaveLength(2)
      expect(screen.getAllByRole('link').some((a) => a.classList.contains('btn-primary'))).toBe(false)
    })

    it('marks each row with an icon as well as its colour', () => {
      render(StatusBanner, { status: deriveBackupStatus(FOUR) })
      for (const row of rows()) expect(row.querySelector('svg[aria-hidden="true"]')).toBeTruthy()
    })

    it('keeps every link at least 24px tall', () => {
      render(StatusBanner, { status: deriveBackupStatus(FOUR) })
      for (const link of screen.getAllByRole('link')) expect(link.className).toMatch(/hit-target|min-h-\[(2[4-9]|[3-9]\d)px\]/)
    })

    it('moves the joined sentence to the announcement only', async () => {
      const { rerender } = render(StatusBanner, { status: deriveBackupStatus(READY) })
      await tick()
      await rerender({ status: deriveBackupStatus(FOUR) })
      await tick()
      expect(live().textContent).toBe('Needs attention. 1 recent failure · 1 of 26 items unprotected · vault.key is the only key to your deduplicated backups · 4 critical anomalies open')
      expect(screen.queryByText(/ · /, { selector: 'h2 + p' })).toBeNull()
    })

    it('keeps the waiting items and the unknown-status caveat beside the rows', () => {
      render(StatusBanner, { status: deriveBackupStatus({ ...READY, failures: 1, pending: 2, incomplete: true }) })
      expect(rows()).toHaveLength(1)
      const region = screen.getByRole('region', { name: 'Backup status' })
      expect(within(region).getByText('2 items waiting for first backup')).toBeTruthy()
      expect(within(region).getByText('Some status data is unavailable')).toBeTruthy()
    })

    it('adds no note when everything loaded and nothing is waiting', () => {
      const { container } = render(StatusBanner, { status: deriveBackupStatus({ ...READY, failures: 1 }) })
      expect(container.querySelector('[data-status-notes]')).toBeNull()
    })

    it('keeps the plain action for a verdict without listed issues', () => {
      render(StatusBanner, { status: deriveBackupStatus({ ...READY, error: true }) })
      expect(screen.queryByRole('list', { name: 'Issues' })).toBeNull()
      expect(screen.getByText("Vault can't confirm your backups right now.")).toBeTruthy()
      expect(screen.getByRole('link', { name: 'Open Logs' }).getAttribute('href')).toBe('#/logs')
    })
  })

  describe('announcements', () => {
    it('is polite, and only the hidden announcer is live', () => {
      render(StatusBanner, { status: deriveBackupStatus(READY) })
      expect(live().getAttribute('aria-live')).toBe('polite')
      expect(screen.getByRole('region').getAttribute('aria-live')).toBeNull()
    })

    it('says nothing while loading or for the first verdict', async () => {
      const { rerender } = render(StatusBanner, { status: deriveBackupStatus({ loading: true }) })
      await tick()
      expect(live().textContent).toBe('')
      await rerender({ status: deriveBackupStatus(READY) })
      await tick()
      expect(live().textContent).toBe('')
    })

    it('says nothing for a verdict already there on arrival', async () => {
      render(StatusBanner, { status: deriveBackupStatus(READY) })
      await tick()
      expect(live().textContent).toBe('')
    })

    it('speaks when the verdict changes, and again when it changes back', async () => {
      const { rerender } = render(StatusBanner, { status: deriveBackupStatus(READY) })
      await tick()
      await rerender({ status: deriveBackupStatus({ ...READY, failures: 1 }) })
      await tick()
      expect(live().textContent).toBe('Needs attention. 1 recent failure')
      await rerender({ status: deriveBackupStatus(READY) })
      await tick()
      expect(live().textContent).toBe('Backups healthy. All 7 items protected.')
    })

    it('stays quiet when only a count changes or a reload repeats the verdict', async () => {
      const { rerender } = render(StatusBanner, { status: deriveBackupStatus(READY) })
      await tick()
      await rerender({ status: deriveBackupStatus({ ...READY, failures: 1 }) })
      await tick()
      await rerender({ status: deriveBackupStatus({ ...READY, failures: 2 }) })
      await tick()
      expect(live().textContent).toBe('Needs attention. 1 recent failure')
      expect(screen.getByText('2 recent failures')).toBeTruthy()
    })
  })
})
