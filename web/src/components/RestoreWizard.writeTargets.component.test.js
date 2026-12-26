import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte'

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

// Step 3 lists the exact container and VM host paths as soon as it opens,
// without running the pre-flight checks (#926).
const PLEX = { item_name: 'plex', item_type: 'container', item_id: 'plex', settings: '{}' }
const HA = { item_name: 'home-assistant', item_type: 'vm', item_id: 'home-assistant', settings: '{}' }
const DOCS = { item_name: 'Documents', item_type: 'folder', item_id: 3, settings: '{"path":"/mnt/user/documents"}' }

function pointFor(item, id, created, encryption = 'none') {
  return {
    id,
    job_id: 1,
    backup_type: 'full',
    created_at: created,
    size_bytes: 1024,
    metadata: JSON.stringify({ encryption, item_types: { [item.item_name]: item.item_type }, item_sizes: { [item.item_name]: 1024 } }),
  }
}

// Answers like the daemon: a volume under the destination when one is sent.
function plexTargets(_jobId, _rpId, payload) {
  const base = payload.destination ? `${payload.destination}/plex` : '/mnt/user/appdata/plex'
  return Promise.resolve({ items: [{ name: 'plex', type: 'container', status: 'resolved', write_targets: [
    { kind: 'volume', path: base, mount: '/config', clearable: true },
    { kind: 'template', path: '/boot/config/plugins/dockerMan/templates-user/my-plex.xml' },
  ] }] })
}

async function openStep3(item, { encryption = 'none', pointId = 7 } = {}) {
  api.getRestorePoints.mockResolvedValue([
    pointFor(item, 7, '2026-12-13T02:00:00Z', encryption),
    pointFor(item, 8, '2026-12-12T02:00:00Z', encryption),
  ])
  render(RestoreWizard, { jobs: [{ id: 1, name: 'Test Job', encryption, items: [item], historical_items: [] }], initialJobId: 1 })
  await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
  await choosePoint(pointId)
}

async function choosePoint(id) {
  const points = await screen.findAllByRole('button', { pressed: false })
  await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes(`-rp-${id}`)))
  await screen.findByText('Restore Summary')
}

const targets = () => screen.getAllByTestId('restore-targets')[0]

describe('RestoreWizard exact host paths on entering step 3 (#926)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.preflightRestore.mockResolvedValue({ ok: true, checks: [] })
    api.restoreWriteTargets.mockImplementation(plexTargets)
    api.getRunnerStatus.mockResolvedValue({})
  })

  it('lists the container paths without running the checks', async () => {
    await openStep3(PLEX)
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/appdata/plex'))
    expect(targets().textContent).toContain('/boot/config/plugins/dockerMan/templates-user/my-plex.xml')
    expect(screen.queryByText(/Run the pre-flight checks to see/)).toBeNull()
    expect(api.preflightRestore).not.toHaveBeenCalled()
    expect(api.restoreWriteTargets).toHaveBeenCalledTimes(1)
    expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 7, { items: ['plex'], item_types: { plex: 'container' } })
  })

  it('shows that it is checking while the lookup runs', async () => {
    let release
    api.restoreWriteTargets.mockImplementation((...args) => new Promise((resolve) => { release = () => resolve(plexTargets(...args)) }))
    await openStep3(PLEX)
    await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledTimes(1))
    expect(targets().textContent).toContain('Checking the exact host paths')
    expect(targets().textContent).not.toContain('/mnt/user/appdata/plex')
    release()
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/appdata/plex'))
  })

  it('fetches the paths again for a custom destination, sending what the restore sends', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    api.getRestorePoints.mockResolvedValue([pointFor(PLEX, 7, '2026-12-13T02:00:00Z')])
    render(RestoreWizard, { jobs: [{ id: 1, name: 'Test Job', encryption: 'none', items: [PLEX], historical_items: [] }], initialJobId: 1, onrestore })
    await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
    await choosePoint(7)
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/appdata/plex'))

    await fireEvent.click(screen.getByRole('radio', { name: 'Custom location' }))
    await fireEvent.input(screen.getByLabelText('Custom restore location'), { target: { value: ' /mnt/user/restore-copy ' } })
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/restore-copy/plex'))
    expect(api.restoreWriteTargets).toHaveBeenLastCalledWith(1, 7, { items: ['plex'], item_types: { plex: 'container' }, destination: '/mnt/user/restore-copy' })
    expect(api.preflightRestore).not.toHaveBeenCalled()

    // The restore request names the same scope the paths were read for.
    await fireEvent.click(screen.getByLabelText(/I understand the live container/))
    await fireEvent.click(screen.getByRole('button', { name: /Run checks/ }))
    await waitFor(() => expect(screen.getAllByRole('button', { name: /Start Restore/ })[0].disabled).toBe(false))
    await fireEvent.click(screen.getAllByRole('button', { name: /Start Restore/ })[0])
    await waitFor(() => expect(onrestore).toHaveBeenCalledTimes(1))
    const lastLookup = api.restoreWriteTargets.mock.calls.at(-1)[2]
    expect(onrestore.mock.calls[0][1]).toMatchObject(lastLookup)
    // Fresh paths are not fetched again by the checks.
    expect(api.restoreWriteTargets.mock.calls.filter((c) => c[2].destination === '/mnt/user/restore-copy')).toHaveLength(1)
  })

  it('fetches the paths again for another Restore Point', async () => {
    await openStep3(PLEX)
    await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 7, expect.anything()))
    await fireEvent.click(screen.getAllByRole('button', { name: /^Back/ })[0])
    await choosePoint(8)
    await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 8, expect.anything()))
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/appdata/plex'))
  })

  it('shows the fallback text when the lookup fails, and the checks try again', async () => {
    api.restoreWriteTargets.mockRejectedValueOnce(new Error('boom'))
    await openStep3(HA)
    await waitFor(() => expect(targets().textContent).toContain('Exact paths could not be checked before the restore.'))
    expect(targets().textContent).toContain('The original disk image, domain XML and NVRAM paths, read from the backup')

    api.restoreWriteTargets.mockResolvedValueOnce({ items: [{ name: 'home-assistant', type: 'vm', status: 'resolved', write_targets: [
      { kind: 'disk', path: '/mnt/user/domains/home-assistant/vdisk1.img', mount: 'vda' },
    ] }] })
    await fireEvent.click(screen.getByRole('button', { name: /Run checks/ }))
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/domains/home-assistant/vdisk1.img'))
    expect(api.restoreWriteTargets).toHaveBeenCalledTimes(2)
  })

  it('asks for the Backup Passphrase before reading the paths of an encrypted Restore Point', async () => {
    await openStep3(PLEX, { encryption: 'age' })
    expect(targets().textContent).toContain('Enter the Backup Passphrase to see the exact host paths')
    expect(targets().textContent).not.toMatch(/Run the pre-flight|Checking the exact host paths/)
    expect(api.restoreWriteTargets).not.toHaveBeenCalled()

    const field = screen.getByLabelText(/Passphrase/)
    await fireEvent.input(field, { target: { value: 'secret' } })
    await fireEvent.blur(field)
    await waitFor(() => expect(targets().textContent).toContain('/mnt/user/appdata/plex'))
    expect(api.restoreWriteTargets).toHaveBeenCalledTimes(1)
    expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 7, { items: ['plex'], item_types: { plex: 'container' }, passphrase: 'secret' })
  })

  describe('with the clock under test control', () => {
    beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }))
    afterEach(() => vi.useRealTimers())

    it('sends no passphrase while it is being typed, only once it is committed', async () => {
      await openStep3(PLEX, { encryption: 'age' })
      const field = screen.getByLabelText(/Passphrase/)
      for (const value of ['s', 'se', 'sec', 'secret']) {
        await fireEvent.input(field, { target: { value } })
        await vi.advanceTimersByTimeAsync(1000)
      }
      expect(api.restoreWriteTargets).not.toHaveBeenCalled()

      await fireEvent.keyDown(field, { key: 'Enter' })
      await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledTimes(1))
      expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 7, { items: ['plex'], item_types: { plex: 'container' }, passphrase: 'secret' })

      // Editing it again sends nothing until the next commit.
      await fireEvent.input(field, { target: { value: 'secret2' } })
      await vi.advanceTimersByTimeAsync(1000)
      expect(api.restoreWriteTargets).toHaveBeenCalledTimes(1)
      await fireEvent.blur(field)
      await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledTimes(2))
      expect(api.restoreWriteTargets).toHaveBeenLastCalledWith(1, 7, expect.objectContaining({ passphrase: 'secret2' }))
    })

    it('Run checks commits a typed passphrase for the paths too', async () => {
      await openStep3(PLEX, { encryption: 'age' })
      await fireEvent.input(screen.getByLabelText(/Passphrase/), { target: { value: 'secret' } })
      await vi.advanceTimersByTimeAsync(1000)
      expect(api.restoreWriteTargets).not.toHaveBeenCalled()
      await fireEvent.click(screen.getByRole('button', { name: /Run checks/ }))
      await waitFor(() => expect(api.restoreWriteTargets).toHaveBeenCalledWith(1, 7, expect.objectContaining({ passphrase: 'secret' })))
      expect(api.preflightRestore).toHaveBeenCalledWith(1, 7, expect.objectContaining({ passphrase: 'secret' }))
    })

    it('sends no lookup for a folder, whose location is already known', async () => {
      await openStep3(DOCS)
      expect(targets().textContent).toContain('/mnt/user/documents')
      // Past any debounce: a pending lookup would have been sent by now.
      await vi.advanceTimersByTimeAsync(1000)
      expect(api.restoreWriteTargets).not.toHaveBeenCalled()
    })
  })

  // Two folders sent to one place would replace each other's files (#1037).
  describe('several items to one custom location', () => {
    const PHOTOS = { item_name: 'Photos', item_type: 'folder', item_id: 4, settings: '{"path":"/mnt/user/photos"}' }

    async function openBoth(encryption) {
      const metadata = JSON.stringify({ encryption, item_types: { Documents: 'folder', Photos: 'folder' }, item_sizes: { Documents: 1, Photos: 1 } })
      api.getRestorePoints.mockResolvedValue([
        { ...pointFor(DOCS, 7, '2026-12-13T02:00:00Z'), metadata },
        { ...pointFor(DOCS, 8, '2026-12-12T02:00:00Z'), metadata },
      ])
      render(RestoreWizard, { jobs: [{ id: 1, name: 'Test Job', encryption: 'none', items: [DOCS, PHOTOS], historical_items: [] }], initialJobId: 1 })
      await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
      await choosePoint(7)
      await fireEvent.click(screen.getByRole('radio', { name: 'Custom location' }))
      await fireEvent.input(screen.getByLabelText('Custom restore location'), { target: { value: '/mnt/user/out' } })
    }

    it('shows the folder the daemon gives each item', async () => {
      api.restoreWriteTargets.mockImplementation((_job, _point, { items, destination }) => Promise.resolve({
        items: items.map((name) => ({ name, type: 'folder', status: 'resolved', write_targets: [{ kind: 'folder', path: `${destination}/${name}`, clearable: true }] })),
      }))
      // The folders are known without the passphrase of an encrypted backup.
      await openBoth('age')
      await waitFor(() => expect(targets().textContent).toContain('/mnt/user/out/Documents'))
      expect(targets().textContent).toContain('/mnt/user/out/Photos')
      expect(screen.getByText(/Each item gets its own folder there/)).toBeTruthy()
    })

    it('does not claim the shared path when the lookup fails', async () => {
      api.restoreWriteTargets.mockRejectedValue(new Error('offline'))
      await openBoth('none')
      await waitFor(() => expect(targets().textContent).toContain('Exact paths could not be checked'))
      expect(targets().textContent).toContain('Its own folder in /mnt/user/out')
    })
  })

  it('says the same when the daemon reports the passphrase is needed', async () => {
    api.restoreWriteTargets.mockResolvedValue({ items: [{ name: 'plex', type: 'container', status: 'unavailable', reason: 'passphrase_required', write_targets: [] }] })
    await openStep3(PLEX)
    await waitFor(() => expect(targets().textContent).toContain('Enter the Backup Passphrase to see the exact host paths'))
  })
})
