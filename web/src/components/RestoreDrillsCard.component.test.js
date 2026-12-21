import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/svelte'

const ws = vi.hoisted(() => ({ handler: null }))
vi.mock('../lib/ws.svelte.js', () => ({
  onWsMessage: (cb) => {
    ws.handler = cb
    return () => { ws.handler = null }
  },
}))
vi.mock('../lib/api.js', () => ({
  api: {
    getRecoveryDrills: vi.fn(),
    startJobDrill: vi.fn(),
    cancelJobDrill: vi.fn(),
    updateJobDrillSchedule: vi.fn(),
  },
}))

import { api } from '../lib/api.js'
import RestoreDrillsCard from './RestoreDrillsCard.svelte'

const passed = {
  drill_run_id: 4, restore_point_id: 9, restore_point_created_at: '2026-12-12T02:00:00Z', drilled_at: '2026-12-13T09:00:00Z',
  status: 'passed', db_engine: 'sqlite', probe_detail: '1 of 1 SQLite databases passed: library.db (integrity_check, 12.0 MiB)', error_summary: '',
}
const failed = {
  ...passed, drill_run_id: 5, restore_point_id: 10, drilled_at: '2026-12-13T11:00:00Z', status: 'failed',
  probe_detail: '0 of 1 SQLite databases passed', error_summary: 'app.db: integrity_check failed: row 3 missing from index',
}
const CARD = {
  active: null,
  items: [
    { job_id: 1, job_name: 'Apps', item_name: 'plex', dump_kind: 'sqlite', latest: passed, last_passed: passed },
    { job_id: 1, job_name: 'Apps', item_name: 'sonarr', dump_kind: 'sqlite', latest: failed, last_passed: passed },
    { job_id: 2, job_name: 'Media', item_name: 'jellyfin', dump_kind: 'sqlite', latest: null, last_passed: null },
  ],
}

beforeEach(() => {
  vi.clearAllMocks()
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(new Date('2026-12-13T12:00:00Z'))
  api.getRecoveryDrills.mockResolvedValue(CARD)
})
afterEach(() => vi.useRealTimers())

function row(name) {
  return screen.getByText(name).closest('li')
}

describe('RestoreDrillsCard', () => {
  it('shows each item status in words with the proof of restorability', async () => {
    render(RestoreDrillsCard)
    const plex = await waitFor(() => row('plex'))
    expect(within(plex).getByText('Passed')).toBeTruthy()
    expect(within(plex).getByText(/^Proven restorable as of .+ \(drilled 3h ago\)$/)).toBeTruthy()

    const sonarr = row('sonarr')
    expect(within(sonarr).getByText('Failed')).toBeTruthy()
    // The latest drill failed: the older pass is shown after it, as older.
    const older = within(sonarr).getByText(/^Last proven restorable as of .+ an older drill: the latest drill did not pass$/)
    expect(within(sonarr).getByText('Failed').compareDocumentPosition(older) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    expect(within(sonarr).queryByText(/^Proven restorable as of/)).toBeNull()

    const jelly = row('jellyfin')
    expect(within(jelly).getByText('Not drilled yet')).toBeTruthy()
    expect(within(jelly).queryByRole('button', { name: /details/ })).toBeNull()
  })

  it('expands per-item probe and error details', async () => {
    render(RestoreDrillsCard)
    const sonarr = await waitFor(() => row('sonarr'))
    const toggle = within(sonarr).getByRole('button', { name: 'Show details' })
    expect(toggle.getAttribute('aria-expanded')).toBe('false')
    await fireEvent.click(toggle)
    expect(toggle.getAttribute('aria-expanded')).toBe('true')
    expect(document.getElementById(toggle.getAttribute('aria-controls'))).toBeTruthy()
    expect(within(sonarr).getByText(/row 3 missing from index/)).toBeTruthy()
    await fireEvent.click(within(sonarr).getByRole('button', { name: 'Hide details' }))
    expect(within(sonarr).queryByText(/row 3 missing/)).toBeNull()
  })

  it('runs a drill now, then reloads when the drill finishes', async () => {
    api.startJobDrill.mockResolvedValue({ id: 7, job_id: 2, status: 'running' })
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Run Drill Now for jellyfin in Media' }))
    await fireEvent.click(btn)
    expect(api.startJobDrill).toHaveBeenCalledWith(2)
    await waitFor(() => expect(screen.getByText('Restore Drill started for Media.')).toBeTruthy())
    expect(screen.getByText('Restore Drill running')).toBeTruthy()
    for (const b of screen.getAllByRole('button', { name: /^Run Drill Now/ })) expect(b.disabled).toBe(true)

    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: null })
    ws.handler({ type: 'restore_drill_completed', drill_run_id: 7 })
    await waitFor(() => expect(screen.queryByText('Restore Drill running')).toBeNull())
    expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2)
    ws.handler({ type: 'job_run_started' })
    expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2)
  })

  it('says drills were turned off, not busy, and hides the actions (#855)', async () => {
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Run Drill Now for plex in Apps' }))
    const msg = 'the Restore Drills switch is off, so Restore Drills are turned off; turn them on in Disaster Recovery, Drill settings'
    api.startJobDrill.mockRejectedValueOnce(Object.assign(new Error(msg), { status: 409, code: 'restore_drills_disabled' }))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe(`Could not start the Restore Drill for Apps: ${msg}`))
    expect(screen.queryByRole('button', { name: /Run Drill Now/ })).toBeNull()
  })

  it('explains a busy server and other start failures', async () => {
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Run Drill Now for plex in Apps' }))
    api.startJobDrill.mockRejectedValueOnce(Object.assign(new Error('busy'), { status: 409, code: 'restore_drill_running' }))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toMatch(/Another Restore Drill is running/))
    api.startJobDrill.mockRejectedValueOnce(new Error('No Database Dumps'))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Could not start the Restore Drill for Apps: No Database Dumps'))
  })

  it('cancels the running drill', async () => {
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: { id: 7, job_id: 1 } })
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Cancel drill' }))
    await fireEvent.click(btn)
    expect(api.cancelJobDrill).toHaveBeenCalledWith(1, 7)
    api.cancelJobDrill.mockRejectedValueOnce(new Error('gone'))
    await fireEvent.click(btn)
    await waitFor(() => expect(screen.getByRole('alert').textContent).toBe('Could not cancel the Restore Drill: gone'))
  })

  it('still offers Cancel for a running drill after Restore Drills are turned off', async () => {
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, enabled: false, active: { id: 7, job_id: 1 } })
    render(RestoreDrillsCard)
    const btn = await waitFor(() => screen.getByRole('button', { name: 'Cancel drill' }))
    expect(screen.queryByRole('button', { name: 'Run Drill Now' })).toBeNull()
    await fireEvent.click(btn)
    expect(api.cancelJobDrill).toHaveBeenCalledWith(1, 7)
  })

  it('offers no actions on a read-only replica', async () => {
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, active: { id: 7, job_id: 1 } })
    render(RestoreDrillsCard, { readOnly: true })
    await waitFor(() => row('plex'))
    expect(screen.queryByRole('button', { name: /Run Drill Now|Cancel drill/ })).toBeNull()
  })

  it('explains an empty list and a failed load with a retry', async () => {
    api.getRecoveryDrills.mockResolvedValueOnce({ active: null, items: [] })
    const { unmount } = render(RestoreDrillsCard)
    await waitFor(() => expect(screen.getByText(/No Backup Item has a Database Dump yet/)).toBeTruthy())
    unmount()

    api.getRecoveryDrills.mockRejectedValueOnce(new Error('offline'))
    render(RestoreDrillsCard)
    await waitFor(() => expect(screen.getByText("Couldn't load Restore Drills")).toBeTruthy())
    await fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(row('plex')).toBeTruthy())
  })

  it('warns about a missing image and shows container notes (#794)', async () => {
    const missing = {
      ...passed, drill_run_id: 7, status: 'skipped_image_missing', db_engine: 'postgres', probe_detail: '',
      error_summary: 'The image postgres:16 is not on this server, and Restore Drills never download images', image_ref: 'postgres:16',
    }
    const oom = {
      ...passed, drill_run_id: 8, status: 'failed', db_engine: 'mysql', probe_detail: '',
      error_summary: 'The database server ran out of its 1.0 GiB memory limit', image_ref: 'mysql:8 (image 222222222222)', used_tag_fallback: true, oom_killed: true,
    }
    api.getRecoveryDrills.mockResolvedValue({
      active: null,
      items: [
        { job_id: 3, job_name: 'DBs', item_name: 'nextcloud-db', dump_kind: 'postgres', latest: missing, last_passed: null },
        { job_id: 3, job_name: 'DBs', item_name: 'wiki-db', dump_kind: 'mysql', latest: oom, last_passed: null },
      ],
    })
    render(RestoreDrillsCard)
    const pg = await waitFor(() => row('nextcloud-db'))
    const label = within(pg).getByText('Skipped: image missing')
    expect(label.className).toMatch(/text-warning/)
    await fireEvent.click(within(pg).getByRole('button', { name: 'Show details' }))
    expect(within(pg).getByText(/never download images/).className).toMatch(/text-warning/)

    const my = row('wiki-db')
    await fireEvent.click(within(my).getByRole('button', { name: 'Show details' }))
    expect(within(my).getByText('Image: mysql:8 (image 222222222222)')).toBeTruthy()
    expect(within(my).getByText(/local image with the same tag/)).toBeTruthy()
    expect(within(my).getByText(/ran out of memory/)).toBeTruthy()
  })

  describe('Jobs, schedules and the switch (#855)', () => {
    const WITH_JOBS = {
      ...CARD,
      enabled: true,
      jobs: [
        { job_id: 1, job_name: 'Apps', enabled: true, drill_schedule: '0 5 * * 0' },
        { job_id: 2, job_name: 'Media', enabled: true, drill_schedule: '' },
      ],
    }

    function job(name) {
      return screen.getByRole('heading', { name }).closest('[data-drill-job]')
    }

    it('groups items by Job with each schedule and a Run Drill Now per Job', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      api.startJobDrill.mockResolvedValue({ id: 8, job_id: 1, status: 'running' })
      render(RestoreDrillsCard)
      const apps = await waitFor(() => job('Apps'))
      expect(within(apps).getByText(/^Scheduled: Weekly on Sun at/)).toBeTruthy()
      expect(within(apps).getByText('plex')).toBeTruthy()
      expect(within(apps).queryByText('jellyfin')).toBeNull()
      expect(within(job('Media')).getByText('Manual drills only')).toBeTruthy()
      await fireEvent.click(within(apps).getByRole('button', { name: 'Run Drill Now for Job Apps' }))
      expect(api.startJobDrill).toHaveBeenCalledWith(1)
    })

    it('edits a Job drill schedule in place', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      api.updateJobDrillSchedule.mockResolvedValue({ job_id: 2, job_name: 'Media', drill_schedule: '0 5 * * 0' })
      render(RestoreDrillsCard)
      const media = await waitFor(() => job('Media'))
      await fireEvent.click(within(media).getByRole('button', { name: 'Edit drill schedule for Media' }))
      await fireEvent.click(within(media).getByLabelText('Run Restore Drills on a schedule'))
      await fireEvent.click(within(media).getByRole('button', { name: 'Save schedule' }))
      expect(api.updateJobDrillSchedule).toHaveBeenCalledWith(2, '0 5 * * 0')
      await waitFor(() => expect(within(job('Media')).getByText(/^Scheduled: Weekly on Sun at/)).toBeTruthy())
      expect(within(job('Media')).queryByRole('button', { name: 'Save schedule' })).toBeNull()
    })

    it('reports a schedule that could not be saved and cancels an edit', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      api.updateJobDrillSchedule.mockRejectedValue(new Error('invalid drill schedule'))
      render(RestoreDrillsCard)
      const apps = await waitFor(() => job('Apps'))
      await fireEvent.click(within(apps).getByRole('button', { name: 'Edit drill schedule for Apps' }))
      await fireEvent.click(within(apps).getByRole('button', { name: 'Save schedule' }))
      await waitFor(() => expect(within(apps).getByRole('alert').textContent).toBe('Could not save the drill schedule of Apps: invalid drill schedule'))
      await fireEvent.click(within(apps).getByRole('button', { name: 'Cancel' }))
      expect(within(apps).queryByRole('button', { name: 'Save schedule' })).toBeNull()
    })

    it('hides every drill action while Restore Drills are off', async () => {
      api.getRecoveryDrills.mockResolvedValue({ ...WITH_JOBS, enabled: false })
      render(RestoreDrillsCard)
      await waitFor(() => row('plex'))
      expect(screen.getByText(/Restore Drills are turned off/)).toBeTruthy()
      expect(screen.getByRole('link', { name: 'Turn them on in Drill settings' }).getAttribute('href')).toBe('#/recovery/drill-settings')
      expect(screen.queryByRole('button', { name: /Run Drill Now|Edit drill schedule/ })).toBeNull()
      expect(screen.getByText(/^Schedule kept: Weekly on Sun at/)).toBeTruthy()
    })

    it('links an empty list to the Jobs where dumps are turned on', async () => {
      api.getRecoveryDrills.mockResolvedValue({ active: null, items: [], jobs: [], enabled: true })
      render(RestoreDrillsCard)
      const link = await waitFor(() => screen.getByRole('link', { name: 'Turn on a Database Dump in a Job' }))
      expect(link.getAttribute('href')).toBe('#/jobs')
    })

    it('names the drill image chosen for the item', async () => {
      const custom = { ...passed, db_engine: 'postgres', probe_detail: 'PostgreSQL: ok', image_ref: 'postgres:17 (image 333333333333)', custom_image: true }
      api.getRecoveryDrills.mockResolvedValue({ active: null, enabled: true, jobs: [], items: [{ job_id: 3, job_name: 'DBs', item_name: 'pg', dump_kind: 'postgres', latest: custom, last_passed: custom }] })
      render(RestoreDrillsCard)
      const pg = await waitFor(() => row('pg'))
      await fireEvent.click(within(pg).getByRole('button', { name: 'Show details' }))
      expect(within(pg).getByText('Drill image chosen for this item: postgres:17 (image 333333333333)')).toBeTruthy()
    })

    it('guards editing controls and other Jobs while a schedule save is pending (#860)', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      let finishSave
      api.updateJobDrillSchedule.mockImplementation(() => new Promise((resolve) => { finishSave = resolve }))
      render(RestoreDrillsCard)

      const apps = await waitFor(() => job('Apps'))
      const media = job('Media')
      await fireEvent.click(within(apps).getByRole('button', { name: 'Edit drill schedule for Apps' }))

      const editorCheckbox = within(apps).getByLabelText('Run Restore Drills on a schedule')
      const saveBtn = within(apps).getByRole('button', { name: 'Save schedule' })
      const cancelBtn = within(apps).getByRole('button', { name: 'Cancel' })
      const mediaEditBtn = within(media).getByRole('button', { name: 'Edit drill schedule for Media' })
      const freqBtn = within(apps).getByRole('button', { name: 'Daily' })

      await fireEvent.click(saveBtn)
      await waitFor(() => expect(saveBtn.disabled).toBe(true))
      expect(cancelBtn.disabled).toBe(true)
      expect(mediaEditBtn.disabled).toBe(true)
      expect(editorCheckbox.disabled).toBe(true)
      expect(freqBtn.matches(':disabled')).toBe(true)

      // Even if a click fires on the disabled other Job button, it cannot switch editors.
      await fireEvent.click(mediaEditBtn)
      expect(within(media).queryByRole('button', { name: 'Save schedule' })).toBeNull()

      finishSave({ job_id: 1, job_name: 'Apps', drill_schedule: '0 5 * * 0' })
      await waitFor(() => expect(within(job('Apps')).queryByRole('button', { name: 'Save schedule' })).toBeNull())
      expect(within(job('Media')).getByRole('button', { name: 'Edit drill schedule for Media' }).disabled).toBe(false)
    })

    it('reports dirty schedule state and preserves an open draft across refreshVersion updates (#860)', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      const ondirtychange = vi.fn()
      const { rerender } = render(RestoreDrillsCard, { refreshVersion: 0, ondirtychange })
      const media = await waitFor(() => job('Media'))

      await fireEvent.click(within(media).getByRole('button', { name: 'Edit drill schedule for Media' }))
      // Unmodified draft is clean.
      expect(ondirtychange).toHaveBeenLastCalledWith(false)

      await fireEvent.click(within(media).getByLabelText('Run Restore Drills on a schedule'))
      await waitFor(() => expect(ondirtychange).toHaveBeenLastCalledWith(true))

      // Refreshing server data via refreshVersion keeps the open draft intact.
      await rerender({ refreshVersion: 1, ondirtychange })
      await waitFor(() => expect(api.getRecoveryDrills).toHaveBeenCalledTimes(2))
      expect(within(job('Media')).getByLabelText('Run Restore Drills on a schedule').checked).toBe(true)
      expect(within(job('Media')).getByRole('button', { name: 'Save schedule' })).toBeTruthy()
      expect(ondirtychange).toHaveBeenLastCalledWith(true)

      await fireEvent.click(within(job('Media')).getByRole('button', { name: 'Cancel' }))
      await waitFor(() => expect(ondirtychange).toHaveBeenLastCalledWith(false))
    })

    it('keeps reporting dirty schedule state when Restore Drills are turned off with a dirty draft open (#860)', async () => {
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      const ondirtychange = vi.fn()
      const { rerender } = render(RestoreDrillsCard, { refreshVersion: 0, ondirtychange })
      const media = await waitFor(() => job('Media'))

      await fireEvent.click(within(media).getByRole('button', { name: 'Edit drill schedule for Media' }))
      await fireEvent.click(within(media).getByLabelText('Run Restore Drills on a schedule'))
      await waitFor(() => expect(ondirtychange).toHaveBeenLastCalledWith(true))

      // Turning Restore Drills off hides the editor, but the unsaved draft still exists.
      api.getRecoveryDrills.mockResolvedValue({ ...WITH_JOBS, enabled: false })
      await rerender({ refreshVersion: 1, ondirtychange })
      await waitFor(() => expect(screen.getByText(/Restore Drills are turned off/)).toBeTruthy())
      expect(within(job('Media')).queryByRole('button', { name: 'Save schedule' })).toBeNull()
      expect(ondirtychange).toHaveBeenLastCalledWith(true)

      // Turning Restore Drills back on reveals the preserved dirty draft; Cancel clears it.
      api.getRecoveryDrills.mockResolvedValue(WITH_JOBS)
      await rerender({ refreshVersion: 2, ondirtychange })
      await waitFor(() => expect(within(job('Media')).getByRole('button', { name: 'Save schedule' })).toBeTruthy())
      expect(within(job('Media')).getByLabelText('Run Restore Drills on a schedule').checked).toBe(true)
      expect(ondirtychange).toHaveBeenLastCalledWith(true)

      await fireEvent.click(within(job('Media')).getByRole('button', { name: 'Cancel' }))
      await waitFor(() => expect(ondirtychange).toHaveBeenLastCalledWith(false))
    })
  })

  // With a Drill Target the card no longer promises your apps are untouched (#856).
  it('names the drill targets a drill replaces the data of', async () => {
    render(RestoreDrillsCard)
    expect(await screen.findByText(/without touching your apps/)).toBeTruthy()
    api.getRecoveryDrills.mockResolvedValue({ ...CARD, drill_targets: [{ id: 1, container_name: 'pg-drill', db_kind: 'postgres' }] })
    document.body.innerHTML = ''
    render(RestoreDrillsCard)
    expect(await screen.findByText(/replayed into it instead, replacing its data: pg-drill/)).toBeTruthy()
    expect(screen.queryByText(/without touching your apps/)).toBeNull()
  })
})
