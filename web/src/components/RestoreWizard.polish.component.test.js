import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'
import { formatDate } from '../lib/utils.js'

vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))

vi.mock('../lib/api.js', () => ({
  api: {
    getRestorePoints: vi.fn(),
    getRestorePointContents: vi.fn(),
    preflightRestore: vi.fn(),
    restoreWriteTargets: vi.fn(),
    getRunnerStatus: vi.fn(),
    getRun: vi.fn(),
    getRunLogs: vi.fn(),
    getJobHistory: vi.fn(),
    listStorage: vi.fn(async () => []),
    listJobDrills: vi.fn(async () => []),
  },
  isReplicaMode: () => false,
}))

import { api } from '../lib/api.js'
import RestoreWizard from './RestoreWizard.svelte'

// Step 3 wording and colour (#932). Destination is the storage a Restore
// Point lives on; where files go is the restore location. Green is for
// Verified only.
const ITEMS = {
  container: { item_name: 'plex', item_type: 'container', item_id: 'plex', settings: '{}' },
  folder: { item_name: 'Documents', item_type: 'folder', item_id: 3, settings: '{"path":"/mnt/user/documents"}' },
  flash: { item_name: 'Flash Drive', item_type: 'folder', item_id: 4, settings: '{"path":"/boot","preset":"flash"}' },
}

function pointFor(item, extra = {}, fields = {}) {
  return {
    id: 7,
    job_id: 1,
    backup_type: 'full',
    created_at: '2026-12-13T02:00:00Z',
    size_bytes: 1024,
    storage_dest_name: 'Local Pool',
    metadata: JSON.stringify({
      item_types: { [item.item_name]: item.item_type },
      item_sizes: { [item.item_name]: 1024 },
      ...extra,
    }),
    ...fields,
  }
}

async function openStep3(item, { extra = {}, fields = {}, job = {}, props = {} } = {}) {
  api.getRestorePoints.mockResolvedValue([pointFor(item, extra, fields)])
  render(RestoreWizard, {
    jobs: [{ id: 1, name: 'Test Job', encryption: 'none', items: [item], historical_items: [], ...job }],
    initialJobId: 1,
    ...props,
  })
  await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
  const points = await screen.findAllByRole('button', { pressed: false })
  await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-7')))
  await screen.findByText('Restore Summary')
}

// The summary's Destination row names storage and stays; everything else in
// step 3 must not call the restore location a destination.
function summaryDestinationRow() {
  const label = screen.getByText('Destination', { exact: true })
  return label.parentElement
}

function textOutsideSummaryDestination() {
  const clone = document.body.cloneNode(true)
  const row = summaryDestinationRow()
  const path = []
  for (let el = row; el && el !== document.body; el = el.parentElement) path.unshift([...el.parentElement.children].indexOf(el))
  let target = clone
  for (const i of path) target = target.children[i]
  target.remove()
  return clone.textContent
}

const clearing = () => screen.getByRole('checkbox', { name: /Clear the restore location first/ })

describe('RestoreWizard step 3 wording (#932)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePointContents.mockResolvedValue({
      version: 1,
      archive: 'data.tar',
      files: [
        { path: 'a.txt', size: 10, mode: '0644', is_dir: false },
        { path: 'b.txt', size: 10, mode: '0644', is_dir: false },
      ],
    })
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  it('keeps Destination for the storage row and says restore location everywhere else', async () => {
    await openStep3(ITEMS.container)
    expect(summaryDestinationRow().textContent).toContain('Local Pool')
    expect(textOutsideSummaryDestination()).not.toMatch(/destination/i)

    await fireEvent.click(screen.getByRole('radio', { name: 'Custom location' }))
    expect(screen.getByRole('textbox', { name: 'Custom restore location' })).toBeTruthy()
    expect(screen.getByText(/Restoring a container to a custom location stops it/)).toBeTruthy()
    await fireEvent.click(clearing())
    expect(clearing().closest('label').textContent).toMatch(/Anything at the restore location not in this backup is deleted/)
    expect(textOutsideSummaryDestination()).not.toMatch(/destination/i)
  })

  it('a partial restore explains clearing in restore-location terms', async () => {
    await openStep3(ITEMS.folder)
    await fireEvent.click([...document.querySelectorAll('summary')].find((el) => el.textContent.includes('/mnt/user/documents')))
    await fireEvent.click(await screen.findByRole('treeitem', { name: /a\.txt/ }))
    await screen.findByText('1 of 2 files selected')
    expect(clearing().closest('label').textContent).toMatch(/clearing the restore location would delete files you did not select/)
    expect(textOutsideSummaryDestination()).not.toMatch(/destination/i)
  })

  it('the Flash Drive note asks for a custom location', async () => {
    await openStep3(ITEMS.flash, { extra: { flash_items: { 'Flash Drive': { flash_scope: 'config', include_logs: false } } } })
    expect(document.querySelector('[data-flash-destination]').textContent).toMatch(/custom location under \/mnt or \/tmp/)
    expect(textOutsideSummaryDestination()).not.toMatch(/destination/i)
  })

  it('a folder no longer in its job asks for a custom location', async () => {
    await openStep3(ITEMS.folder, { job: { items: [], historical_items: [ITEMS.folder] } })
    expect(document.querySelector('[data-needs-destination]').textContent).toMatch(/Choose a custom location\./)
    expect(textOutsideSummaryDestination()).not.toMatch(/destination/i)
  })

  it('the Restore Anyway confirmation says restore location', async () => {
    api.preflightRestore.mockResolvedValue({ ok: false, checks: [{ name: 'Space', status: 'fail', message: 'disk full' }] })
    await openStep3(ITEMS.folder)
    await fireEvent.click(clearing())
    await fireEvent.click(screen.getByRole('button', { name: /Run checks|Re-check/ }))
    await waitFor(() => expect(api.preflightRestore).toHaveBeenCalled())
    await fireEvent.click(await screen.findByRole('button', { name: /Restore anyway/i }))
    const dialog = await screen.findByRole('dialog', { name: 'Restore Despite Failed Checks' })
    expect(within(dialog).getByText(/Existing data at the restore location is overwritten/)).toBeTruthy()
    expect(within(dialog).getByText(/Files at the restore location that are not in the backup are removed for: Test Job/)).toBeTruthy()
    expect(dialog.textContent).not.toMatch(/destination/i)
  })
})

describe('RestoreWizard step 3 colour (#932)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePointContents.mockResolvedValue({ version: 1, archive: 'data.tar', files: [] })
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  it('shows a Standalone chain in neutral ink, never green', async () => {
    await openStep3(ITEMS.folder)
    const standalone = screen.getByText('Standalone')
    expect(standalone.className).not.toMatch(/success|emerald/)
    expect(standalone.className).toMatch(/\btext-text\b/)
  })

  it('keeps the info tone for a chain that needs earlier backups', async () => {
    await openStep3(ITEMS.folder, { fields: { chain_depth: 3 } })
    expect(screen.getByText('Needs 2 earlier backups').className).toMatch(/\btext-info\b/)
  })

  it('shows a full file selection in neutral ink', async () => {
    api.getRestorePointContents.mockResolvedValue({
      version: 1,
      archive: 'data.tar',
      files: [
        { path: 'a.txt', size: 10, mode: '0644', is_dir: false },
        { path: 'b.txt', size: 10, mode: '0644', is_dir: false },
      ],
    })
    await openStep3(ITEMS.folder)
    await fireEvent.click([...document.querySelectorAll('summary')].find((el) => el.textContent.includes('/mnt/user/documents')))
    const all = await screen.findByText('All 2 files selected')
    expect(all.className).not.toMatch(/success|emerald/)
    expect(all.className).toMatch(/\btext-text\b/)
  })
})

describe('RestoreWizard step 2 colour (#932)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePointContents.mockResolvedValue({ version: 1, archive: 'data.tar', files: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  it('shows an item covered by the chosen Restore Point in neutral ink', async () => {
    const other = { item_name: 'Photos', item_type: 'folder', item_id: 5, settings: '{"path":"/mnt/user/photos"}' }
    api.getRestorePoints.mockResolvedValue([pointFor(ITEMS.folder)])
    render(RestoreWizard, {
      jobs: [{ id: 1, name: 'Test Job', encryption: 'none', items: [ITEMS.folder, other], historical_items: [] }],
      initialJobId: 1,
    })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    const points = await screen.findAllByRole('button', { pressed: false })
    await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-7')))
    await screen.findByText('Restore Plan Coverage')
    // Build the expected text with the app's formatter so the test doesn't depend on the runner's locale.
    const assigned = screen.getByText(`Test Job · ${formatDate('2026-12-13T02:00:00Z')}`)
    expect(assigned.className).not.toMatch(/success|emerald/)
    expect(assigned.className).toMatch(/\btext-text\b/)
    expect(screen.getByText('Not covered yet').className).toMatch(/\btext-hue-amber\b/)
  })

  it('says Plan complete in neutral ink with its icon, never green', async () => {
    api.getRestorePoints.mockImplementation(async (jobId) => [pointFor(ITEMS.folder, {}, { id: 6 + jobId, job_id: jobId })])
    render(RestoreWizard, {
      jobs: [
        { id: 1, name: 'Test Job', encryption: 'none', items: [ITEMS.folder], historical_items: [] },
        { id: 2, name: 'Other Job', encryption: 'none', items: [ITEMS.folder], historical_items: [] },
      ],
      initialJobId: 1,
    })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    await screen.findByText('Restore Plan Coverage')
    const points = await screen.findAllByRole('button', { pressed: false })
    await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes('-rp-7')))
    const badge = await screen.findByText('Plan complete')
    expect(badge.className).not.toMatch(/success|emerald/)
    expect(badge.className).toMatch(/\btext-text\b/)
    expect(badge.querySelector('svg')).not.toBeNull()
  })
})
