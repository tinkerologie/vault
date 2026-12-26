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

// A Deduplicated Destination made by another server opens only with the Backup
// Passphrase, whatever the Job's encryption setting (#1013).
const DOCS = { item_name: 'Documents', item_type: 'folder', item_id: 3, settings: '{"path":"/mnt/user/documents"}' }
const PLEX = { item_name: 'plex', item_type: 'container', item_id: 'plex', settings: '{}' }

const DETAILS = {
  passphrase_required: 'Enter the Backup Passphrase that was set when its backups ran.',
  passphrase_wrong: 'The Backup Passphrase is wrong.',
  no_recovery_copy: 'It has no recovery copy of its key.',
}

function answer(code) {
  const check = { id: 'decryptable', label: 'Decryptable', status: code ? 'fail' : 'ok', detail: DETAILS[code] || 'opens' }
  return { ok: !code, checks: [code ? { ...check, code } : check] }
}

// Answers like the daemon for a locked Destination that 'secret' opens.
const locked = (_jobId, _rpId, { passphrase }) =>
  Promise.resolve(answer(passphrase === 'secret' ? '' : passphrase ? 'passphrase_wrong' : 'passphrase_required'))

function pointFor(item, id, deduplicated, recorded) {
  return {
    id,
    job_id: 1,
    backup_type: 'full',
    created_at: `2026-12-${id}T02:00:00Z`,
    size_bytes: 1024,
    metadata: JSON.stringify({
      ...(recorded ? { encryption: recorded } : {}),
      item_types: { [item.item_name]: item.item_type },
      item_sizes: { [item.item_name]: 1024 },
      ...(deduplicated ? { item_manifests: { [item.item_name]: 'ab'.repeat(32) } } : {}),
    }),
  }
}

async function openStep3({ item = DOCS, encryption = 'none', deduplicated = true, recorded = encryption, props = {} } = {}) {
  api.getRestorePoints.mockResolvedValue([pointFor(item, 13, deduplicated, recorded), pointFor(item, 12, deduplicated, recorded)])
  render(RestoreWizard, { jobs: [{ id: 1, name: 'Test Job', encryption, items: [item], historical_items: [] }], initialJobId: 1, ...props })
  await fireEvent.click(await screen.findByRole('button', { name: /^Next/ }))
  await choosePoint(13)
}

async function choosePoint(id) {
  const points = await screen.findAllByRole('button', { pressed: false })
  await fireEvent.click(points.find((b) => b.getAttribute('aria-describedby')?.includes(`-rp-${id}`)))
  await screen.findByText('Restore Summary')
}

const field = () => screen.queryByLabelText(/Passphrase \(Test Job\)/)
const checkButton = () => screen.getByRole('button', { name: /Run checks|Re-check|Checking/ })
const startButton = () => screen.getAllByRole('button', { name: /Start Restore/ })[0]
const runChecks = () => fireEvent.click(checkButton())

describe('RestoreWizard with a locked Deduplicated Destination (#1013)', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.preflightRestore.mockImplementation(locked)
    api.restoreWriteTargets.mockResolvedValue({ items: [] })
    api.getRunnerStatus.mockResolvedValue({})
  })

  it('asks for the passphrase of a Job without encryption, checks again and sends it with the restore', async () => {
    const onrestore = vi.fn(async () => ({ ok: true }))
    await openStep3({ props: { onrestore } })
    expect(field()).toBeNull()

    await runChecks()
    await waitFor(() => expect(field()).not.toBeNull())
    expect(startButton().disabled).toBe(true)

    await fireEvent.input(field(), { target: { value: 'wrong' } })
    await fireEvent.blur(field())
    await screen.findByText(/The Backup Passphrase is wrong/)
    expect(field().value).toBe('wrong')

    await fireEvent.input(field(), { target: { value: 'secret' } })
    await fireEvent.keyDown(field(), { key: 'Enter' })
    await waitFor(() => expect(startButton().disabled).toBe(false))
    // It stays, so the passphrase can still be changed.
    expect(field().value).toBe('secret')
    expect(api.preflightRestore.mock.calls.map((c) => c[2].passphrase)).toEqual([undefined, 'wrong', 'secret'])

    await fireEvent.click(startButton())
    await waitFor(() => expect(onrestore).toHaveBeenCalledWith(1, expect.objectContaining({ passphrase: 'secret' })))
  })

  it('does not ask when no passphrase can help', async () => {
    api.preflightRestore.mockResolvedValue(answer('no_recovery_copy'))
    await openStep3()
    await runChecks()
    await screen.findByText(/no recovery copy/)
    expect(field()).toBeNull()
    expect(startButton().disabled).toBe(true)
  })

  it('stops asking for an encrypted Job when no passphrase can help', async () => {
    api.preflightRestore.mockResolvedValue(answer('no_recovery_copy'))
    api.restoreWriteTargets.mockResolvedValue({ items: [{ name: 'plex', type: 'container', status: 'unavailable', reason: 'no_recovery_copy', write_targets: [] }] })
    await openStep3({ item: PLEX, encryption: 'age' })
    expect(field()).not.toBeNull()
    await runChecks()
    await screen.findByText(/no recovery copy/)
    expect(field()).toBeNull()
    await waitFor(() => expect(screen.getAllByTestId('restore-targets')[0].textContent).toContain('only the original vault.key opens this Destination'))
    expect(screen.getAllByTestId('restore-targets')[0].textContent).not.toContain('Enter the Backup Passphrase')
  })

  it('needs no passphrase for an encrypted Job when the Server Key opens the Destination', async () => {
    api.preflightRestore.mockResolvedValue(answer(''))
    await openStep3({ encryption: 'age' })
    expect(field()).not.toBeNull()
    await runChecks()
    await waitFor(() => expect(startButton().disabled).toBe(false))
  })

  it('still requires the passphrase of an encrypted classic Restore Point', async () => {
    await openStep3({ encryption: 'age', deduplicated: false })
    expect(field()).not.toBeNull()
    expect(checkButton().disabled).toBe(true)
  })

  // The Job's encryption can have changed since the backup (#1038).
  it('requires the passphrase of an encrypted backup after encryption was turned off', async () => {
    await openStep3({ encryption: 'none', deduplicated: false, recorded: 'age' })
    expect(field()).not.toBeNull()
    expect(checkButton().disabled).toBe(true)
  })

  it('asks for no passphrase for a plain backup after encryption was turned on', async () => {
    api.preflightRestore.mockResolvedValue(answer(''))
    await openStep3({ encryption: 'age', deduplicated: false, recorded: 'none' })
    expect(field()).toBeNull()
    await runChecks()
    await waitFor(() => expect(startButton().disabled).toBe(false))
  })

  it('lets the checks decide for an older backup that did not record it', async () => {
    await openStep3({ encryption: 'age', deduplicated: false, recorded: '' })
    expect(screen.getByText(/Needed only if this backup is encrypted/)).toBeTruthy()
    await runChecks()
    await screen.findByText(/This backup is encrypted. Its Backup Passphrase is required/)
    expect(startButton().disabled).toBe(true)
  })

  it('offers the field when the checks find an encrypted backup nothing pointed to', async () => {
    await openStep3({ encryption: 'none', deduplicated: false, recorded: '' })
    expect(field()).toBeNull()
    await runChecks()
    await waitFor(() => expect(field()).not.toBeNull())
  })

  it('forgets the answer when another Restore Point is chosen', async () => {
    await openStep3()
    await runChecks()
    await waitFor(() => expect(field()).not.toBeNull())
    await fireEvent.click(screen.getAllByRole('button', { name: /^Back/ })[0])
    await choosePoint(12)
    expect(field()).toBeNull()
  })

  it('keeps the field when the next check cannot run', async () => {
    await openStep3()
    await runChecks()
    await waitFor(() => expect(field()).not.toBeNull())
    api.preflightRestore.mockRejectedValueOnce(new Error('offline'))
    await runChecks()
    await screen.findByText(/offline/)
    expect(field()).not.toBeNull()
  })

  describe('with the clock under test control', () => {
    beforeEach(() => vi.useFakeTimers({ shouldAdvanceTime: true }))
    afterEach(() => vi.useRealTimers())

    it('starts no check while the passphrase is typed', async () => {
      await openStep3()
      await runChecks()
      await waitFor(() => expect(field()).not.toBeNull())
      for (const value of ['s', 'se', 'sec', 'secret']) {
        await fireEvent.input(field(), { target: { value } })
        await vi.advanceTimersByTimeAsync(1000)
      }
      expect(api.preflightRestore).toHaveBeenCalledTimes(1)
      await fireEvent.keyDown(field(), { key: 'Enter' })
      await fireEvent.blur(field())
      await waitFor(() => expect(startButton().disabled).toBe(false))
      expect(api.preflightRestore).toHaveBeenCalledTimes(2)
    })
  })
})
