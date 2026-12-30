// Deleting one Restore Point on Proxmox Backup Server (#1128).
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'

vi.mock('../lib/api.js', () => ({ api: { getRestorePoints: vi.fn(), deleteRestorePoint: vi.fn() } }))

import { api } from '../lib/api.js'
import JobRestorePoints from './JobRestorePoints.svelte'

const job = { id: 1, name: 'Documents', storage_dest_id: 11 }
const dest = (mode) => ({ id: 11, name: 'Backup Server', type: 'pbs', config: JSON.stringify({ retention_mode: mode }), supports: { delete_backups: true } })
const ask = async (mode) => {
  render(JobRestorePoints, { job, jobs: [job], storageList: [dest(mode)] })
  await fireEvent.click(await screen.findByRole('button', { name: /^Delete restore point/ }))
}

describe('JobRestorePoints', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    api.getRestorePoints.mockResolvedValue([{ id: 5, job_id: 1, storage_dest_id: 11, backup_type: 'full', created_at: '2026-12-14T02:00:00Z', size_bytes: 10, metadata: '{}' }])
  })

  it('says before the deletion that the snapshot stays, where PBS manages the retention', async () => {
    await ask('pbs')
    expect(screen.getByText('Remove this Restore Point from Vault?')).toBeTruthy()
    expect(screen.getByText(/The snapshot stays on Backup Server/)).toBeTruthy()
    expect(screen.queryByText('Its backup files are deleted from storage.')).toBeNull()
  })

  it('says that the backup is deleted, where Vault manages the retention', async () => {
    await ask('vault')
    expect(screen.getByText('Delete this Restore Point permanently?')).toBeTruthy()
    expect(screen.getByText('Its backup files are deleted from storage.')).toBeTruthy()
    expect(screen.queryByText(/The snapshot stays/)).toBeNull()
  })
})
