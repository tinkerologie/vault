import { beforeEach, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, within } from '@testing-library/svelte'
import RestoreRequestList from './RestoreRequestList.svelte'
import RestoreRequestReview from './RestoreRequestReview.svelte'

const api = vi.hoisted(() => ({
  listRestoreRequests: vi.fn(),
  listAssistantKeys: vi.fn(),
  getRestoreRequest: vi.fn(),
}))
vi.mock('../lib/api.js', () => ({ api }))

const timestamp = '2026-11-11T01:00:00Z'
const request = {
  id: 'first',
  status: 'pending',
  requester_name: 'Recovery advisor',
  job_name: 'Folder backups',
  item: { item_name: 'Documents', item_type: 'folder' },
  restore_point: { id: 5, created_at: timestamp },
  membership: 'confirmed',
  expires_at: '2026-11-12T01:00:00Z',
  target_choice: 'original',
  resolved_path: '/mnt/user/documents',
  verification: { status: 'passed', mode: 'deep', completed_at: timestamp },
  chain: { status: 'confirmed', steps: [
    { restore_point_id: 4, backup_type: 'full', membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
    { restore_point_id: 5, backup_type: 'incremental', membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
  ] },
  effective_write_mode: 'merge',
  effects: ['overwrite_matching_entries', 'keep_unrelated_entries', 'prune_replayed_entries'],
  warnings: ['target_too_shallow_to_clear'],
  eligible_for_approval: true,
}

beforeEach(() => {
  vi.resetAllMocks()
  api.listAssistantKeys.mockResolvedValue([{ id: 1, name: 'Recovery advisor' }])
})

it('hides the panel when no assistant keys or requests exist (#749)', async () => {
  api.listAssistantKeys.mockResolvedValue([])
  api.listRestoreRequests.mockResolvedValue({ requests: [] })
  render(RestoreRequestList)
  await vi.waitFor(() => expect(api.listAssistantKeys).toHaveBeenCalled())
  expect(screen.queryByRole('region', { name: 'Pending Restore Requests' })).toBeNull()
})

it('shows an empty pending state and refreshes the review links', async () => {
  api.listRestoreRequests.mockResolvedValueOnce({ requests: [] })
    .mockResolvedValue({ requests: [request] })
  render(RestoreRequestList)
  await screen.findByText('No pending Restore Requests.')
  const panel = screen.getByRole('region', { name: 'Pending Restore Requests' })
  expect(panel.dataset.compact).toBe('true')
  const refresh = screen.getByRole('button', { name: 'Refresh requests' })
  await fireEvent.click(refresh)
  const link = await screen.findByRole('link', { name: 'Documents · Folder backups' })
  expect(link.getAttribute('href')).toBe('#/restore?request=first')
  expect(panel.dataset.compact).toBeUndefined()
  expect(screen.getByRole('button', { name: 'Refresh requests' })).toBe(refresh)
})

it('shows expired request history, retries an error, and loads the next cursor', async () => {
  const expired = { ...request, status: 'expired', terminal_at: timestamp }
  const withdrawn = { ...request, id: 'second', status: 'withdrawn', item: { ...request.item, item_name: 'Pictures' } }
  api.listRestoreRequests.mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ requests: [expired], next_before: 'first' })
    .mockResolvedValueOnce({ requests: [withdrawn] })
  render(RestoreRequestList, { history: true })
  await screen.findByText('Could not load Restore Requests.')
  await fireEvent.click(screen.getByRole('button', { name: 'Refresh requests' }))
  // History requests collapse by default behind a count disclosure (#749).
  const toggle = await screen.findByRole('button', { name: /Request history/i })
  expect(toggle.getAttribute('aria-expanded')).toBe('false')
  expect(screen.queryByText('expired')).toBeNull()
  await fireEvent.click(toggle)
  expect(toggle.getAttribute('aria-expanded')).toBe('true')
  await screen.findByText('expired')
  await fireEvent.click(screen.getByRole('button', { name: 'Load more requests' }))
  await screen.findByText('withdrawn')
  expect(api.listRestoreRequests).toHaveBeenLastCalledWith({ status: 'withdrawn,expired,invalidated,running,completed,failed,partial,interrupted,cancelled', before: 'first' })
  expect(screen.getByRole('link', { name: 'Documents · Folder backups' })).toBeTruthy()
  expect(screen.getByRole('link', { name: 'Pictures · Folder backups' })).toBeTruthy()
})

it('shows the exact review effects and Backup Chain without starting a restore', async () => {
  api.getRestoreRequest.mockResolvedValue(request)
  render(RestoreRequestReview, { requestId: 'first' })
  const review = screen.getByRole('region', { name: 'Restore Request review' })
  await within(review).findByText('/mnt/user/documents')
  expect(within(review).getByText('Recovery advisor')).toBeTruthy()
  expect(within(review).getByText(/Overwrite matching entries/)).toBeTruthy()
  expect(within(review).getByText(/Keep existing entries/)).toBeTruthy()
  expect(within(review).getByText(/If Vault can read the final file listing and the earlier Backup Chain indexes/)).toBeTruthy()
  expect(within(review).getByText(/Vault would use merge/)).toBeTruthy()
  expect(within(review).getByText('passed')).toBeTruthy()
  expect(within(review).getByText(/#4 · full/)).toBeTruthy()
  expect(within(review).queryByRole('button')).toBeNull()
})

it('shows evidence gaps, write effects and the retained terminal reason', async () => {
  api.getRestoreRequest.mockResolvedValue({
    ...request,
    status: 'expired',
    terminal_reason: 'approval_window_elapsed',
    target_choice: 'alternate',
    resolved_path: undefined,
    verification: { status: 'none' },
    effective_write_mode: 'replace',
    effects: ['clear_target_contents', 'write_backed_up_entries'],
    warnings: ['unverified_backup'],
    eligible_for_approval: false,
    ineligibility_reasons: ['chain_unconfirmed'],
  })
  render(RestoreRequestReview, { requestId: 'expired' })
  await screen.findByText('Ineligible for approval')
  expect(screen.getByText('Alternate location')).toBeTruthy()
  expect(screen.getByText('Unavailable')).toBeTruthy()
  expect(screen.getByText(/Clear all existing target contents/)).toBeTruthy()
  expect(screen.getByText(/no recorded Verification/)).toBeTruthy()
  expect(screen.getByText(/Backup Chain could not be confirmed/)).toBeTruthy()
  expect(screen.getByText('The 24-hour review window elapsed.')).toBeTruthy()
})

it('explains a refused Flash Drive boot-drive restore and the startArray safeguard', async () => {
  api.getRestoreRequest.mockResolvedValue({
    ...request,
    status: 'ineligible',
    warnings: ['flash_start_array_disabled'],
    eligible_for_approval: false,
    ineligibility_reasons: ['flash_boot_overwrite', 'boot_drive_target'],
  })
  render(RestoreRequestReview, { requestId: 'flash' })
  await screen.findByText('Ineligible for approval')
  expect(screen.getByText(/cannot be restored onto the running boot drive/)).toBeTruthy()
  expect(screen.getByText(/would write over the boot drive, its config folder/)).toBeTruthy()
  expect(screen.getByText(/sets startArray="no" in config\/disk.cfg/)).toBeTruthy()
})

it.each([
  [403, 'Operator access required to review this Restore Request.'],
  [404, 'Restore Request not found.'],
  [502, 'Could not load this Restore Request.'],
])('reports a failed request lookup with status %d', async (status, expected) => {
  api.getRestoreRequest.mockRejectedValue(Object.assign(new Error('unavailable'), { status }))
  render(RestoreRequestReview, { requestId: 'unavailable' })
  expect((await screen.findByRole('alert')).textContent).toBe(expected)
})

it('shows the reviewed VM disks and measured readiness for the linked run', async () => {
  const vm = {
    ...request,
    item: { item_name: 'test-vm', item_type: 'vm' },
    vm: {
      name: 'test-vm', uuid: '22222222-3333-4444-aaaa-555555555555',
      disks: [{ target: 'vda', format: 'qcow2', destination: '/mnt/user/domains/test-vm/disk.img', replace: true }],
      nvram: { destination: '/mnt/user/domains/test-vm/vars.fd', replace: true },
      domain: { state: 'running', replace: true, stop: true },
      start_after_restore: true, readiness_mode: 'guest_agent', readiness_timeout_seconds: 30,
    },
    status: 'completed',
    run_id: 54,
    run: {
      status: 'completed', items_done: 1, items_total: 1, application_health: 'unchecked',
      vm_readiness: { startup: 'passed', running: 'passed', guest_check: 'guest_agent', guest_outcome: 'passed', cleanup_stop: 'not_attempted' },
    },
    effects: ['vm_define_saved_domain'],
  }
  api.getRestoreRequest.mockResolvedValue(vm)
  render(RestoreRequestReview, { requestId: 'vm' })
  expect(await screen.findByRole('table', { name: 'VM disk and NVRAM targets' })).toBeTruthy()
  expect(screen.getByText('/mnt/user/domains/test-vm/disk.img')).toBeTruthy()
  expect(screen.getByText('/mnt/user/domains/test-vm/vars.fd')).toBeTruthy()
  expect(screen.getByText(/may force-stop/)).toBeTruthy()
  expect(screen.getByText('Restore Run #54')).toBeTruthy()
  const readiness = screen.getByRole('group', { name: 'VM readiness' })
  expect(within(readiness).getByText('QEMU guest agent').nextElementSibling.textContent).toBe('Passed')
  expect(within(readiness).getByText('Application health').nextElementSibling.textContent).toBe('Unchecked')
})

it('badges digest-only container Restore Requests and chain steps and displays the recorded digest (#665 / #878)', async () => {
  const digestRef = 'docker.io/library/nginx@sha256:' + 'c'.repeat(64)
  api.getRestoreRequest.mockResolvedValue({
    ...request,
    id: 'ctr-digest',
    job_name: 'Classic Docker',
    item: { item_name: 'nginx', item_type: 'container' },
    chain: {
      status: 'confirmed',
      steps: [
        { restore_point_id: 10, backup_type: 'full', image_format: 'digest', image_digest: digestRef, membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
        { restore_point_id: 11, backup_type: 'incremental', image_format: 'digest', image_digest: digestRef, membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
      ],
    },
    container: {
      name: 'nginx',
      image: 'nginx:1.27',
      image_format: 'digest',
      image_digest: digestRef,
      start: true,
      template: true,
      database_dump: false,
      database_replay: false,
      volumes: [{ mount: '/etc/nginx', target: '/mnt/user/appdata/nginx', write_mode: 'replace' }],
    },
    effects: ['stop_existing_container', 'remove_existing_container', 'recreate_container', 'pin_saved_image', 'start_container'],
    warnings: [],
    eligible_for_approval: true,
  })
  render(RestoreRequestReview, { requestId: 'ctr-digest' })
  const review = screen.getByRole('region', { name: 'Restore Request review' })
  await within(review).findByText('Docker container')
  const badges = review.querySelectorAll('[data-digest-only-badge]')
  expect(badges.length).toBeGreaterThanOrEqual(2)
  expect(within(review).getByText(digestRef)).toBeTruthy()
  expect(within(review).getByText('Use the recorded backup-time image digest.')).toBeTruthy()
})

it('shows Recovery Evidence digest-only info even before encrypted container metadata is unlocked (#665 / #878)', async () => {
  const digestRef = 'ghcr.io/org/app@sha256:' + 'd'.repeat(64)
  api.getRestoreRequest.mockResolvedValue({
    ...request,
    id: 'ctr-locked',
    job_name: 'Encrypted Docker',
    item: { item_name: 'app', item_type: 'container' },
    requires_metadata_review: true,
    requires_passphrase: true,
    eligible_for_approval: false,
    ineligibility_reasons: ['backup_metadata_locked'],
    chain: {
      status: 'confirmed',
      steps: [
        { restore_point_id: 21, backup_type: 'full', image_format: 'digest', image_digest: digestRef, membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
      ],
    },
    effects: [],
    warnings: [],
  })
  render(RestoreRequestReview, { requestId: 'ctr-locked' })
  const review = screen.getByRole('region', { name: 'Restore Request review' })
  await within(review).findByText(digestRef)
  expect(review.querySelectorAll('[data-digest-only-badge]').length).toBeGreaterThanOrEqual(1)
})

it('does not show Digest-only badges for archive container Restore Requests (#665 / #878)', async () => {
  api.getRestoreRequest.mockResolvedValue({
    ...request,
    id: 'ctr-archive',
    job_name: 'Archive Docker',
    item: { item_name: 'legacy', item_type: 'container' },
    chain: {
      status: 'confirmed',
      steps: [
        { restore_point_id: 30, backup_type: 'full', image_format: 'archive', membership: 'confirmed', data_required: true, artifacts: 'confirmed' },
      ],
    },
    container: {
      name: 'legacy',
      image: 'my-local:dev',
      image_id: 'sha256:' + 'e'.repeat(64),
      image_format: 'archive',
      start: true,
      template: false,
      database_dump: false,
      database_replay: false,
      volumes: [],
    },
    effects: ['stop_existing_container', 'remove_existing_container', 'recreate_container', 'load_saved_image'],
    warnings: [],
    eligible_for_approval: true,
  })
  render(RestoreRequestReview, { requestId: 'ctr-archive' })
  const review = screen.getByRole('region', { name: 'Restore Request review' })
  await within(review).findByText('my-local:dev')
  expect(review.querySelectorAll('[data-digest-only-badge]')).toHaveLength(0)
  expect(within(review).getByText('Load the saved Docker image.')).toBeTruthy()
})
