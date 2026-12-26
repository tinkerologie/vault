import { afterEach, describe, expect, it, vi } from 'vitest'

import { api, setReplicaMode } from './api.js'
import { isDaemonUnreachable } from './daemon-outage.js'

describe('replica discovery', () => {
  afterEach(() => {
    setReplicaMode(false)
    vi.unstubAllGlobals()
  })

  it('does not request daemon-only discovery routes', async () => {
    const fetch = vi.fn(() => {
      throw new Error('replica must not fetch daemon-only discovery routes')
    })
    vi.stubGlobal('fetch', fetch)
    setReplicaMode(true)

    const results = await Promise.all([
      api.listContainers(),
      api.listVMs(),
      api.listFolders(),
      api.listPlugins(),
      api.listZFSDatasets(),
    ])

    expect(fetch).not.toHaveBeenCalled()
    expect(results).toEqual(Array(5).fill({ items: [], available: false }))
  })
})

describe('history', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('loads all jobs through one bounded history request', async () => {
    const fetch = vi.fn(async () => new Response('[]', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.getHistory(200)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/history?limit_per_job=200')
  })

  it('posts reviewed run IDs and the reason, and returns the acknowledgement counts', async () => {
    const response = { acknowledged: 2, skipped: 1 }
    const fetch = vi.fn(async () => Response.json(response))
    vi.stubGlobal('fetch', fetch)

    await expect(api.acknowledgeRuns([4, 5, 6], 'Reviewed')).resolves.toEqual(response)

    expect(fetch).toHaveBeenCalledOnce()
    const [path, request] = fetch.mock.calls[0]
    expect(path).toBe('/api/v1/runs/ack')
    expect(request.method).toBe('POST')
    expect(JSON.parse(request.body)).toEqual({ ids: [4, 5, 6], reason: 'Reviewed' })
  })
})

describe('jobs', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('requests bulk details when a page needs items and baselines', async () => {
    const fetch = vi.fn(async () => new Response('[]', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.listJobs(true)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/jobs?details=true')
  })

  it('asks for historical items when the restore wizard lists jobs (#669)', async () => {
    const fetch = vi.fn(async () => new Response('[]', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.listJobsForRestore()

    expect(fetch.mock.calls[0][0]).toBe('/api/v1/jobs?details=true&history=true')
  })
})

describe('history trend', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('requests the size trend by default', async () => {
    const fetch = vi.fn(async () => new Response('{}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.getHistoryTrend('30d')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/history/trend?period=30d&metric=size')
  })

  it('requests the newest runs across all Jobs (#1027)', async () => {
    const fetch = vi.fn(async () => new Response('[]', { status: 200, headers: { 'content-type': 'application/json' } }))
    vi.stubGlobal('fetch', fetch)
    await api.getRecentRuns(50)
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/history?limit=50')
  })

  it('requests the duration trend when metric is duration', async () => {
    const fetch = vi.fn(async () => new Response('{}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.getHistoryTrend('7d', 'duration')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/history/trend?period=7d&metric=duration')
  })
})

describe('storage scan and import', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('scans storage with default parameters', async () => {
    const fetch = vi.fn(async () => new Response('{"backups":[]}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.scanStorage(42)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/scan')
    expect(fetch.mock.calls[0][1].body).toBeUndefined()
  })

  it('keeps the passphrase out of the URL when no path is given', async () => {
    const fetch = vi.fn(async () => new Response('{"backups":[]}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.scanStorage(42, '', 'secret123')

    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/scan')
    expect(JSON.parse(fetch.mock.calls[0][1].body).passphrase).toBe('secret123')
  })

  it('scans storage with custom path and passphrase', async () => {
    const fetch = vi.fn(async () => new Response('{"backups":[]}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.scanStorage(42, 'backups/sub', 'secret123')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/scan?path=backups%2Fsub')
    expect(fetch.mock.calls[0][0]).not.toContain('secret123')
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({
      path: 'backups/sub',
      passphrase: 'secret123',
    })
  })

  it('imports backups without passphrase', async () => {
    const fetch = vi.fn(async () => new Response('{"imported":1,"total":1}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.importBackups(42, [{ job_name: 'job1' }])

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/import')
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({
      backups: [{ job_name: 'job1' }],
    })
  })

  it('imports backups with passphrase', async () => {
    const fetch = vi.fn(async () => new Response('{"imported":1,"total":1}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.importBackups(42, [{ job_name: 'job1' }], 'secret123')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/import')
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({
      backups: [{ job_name: 'job1' }],
      passphrase: 'secret123',
    })
  })
})

describe('queue', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('cancels queued entry by id', async () => {
    const fetch = vi.fn(async () => new Response('{"message":"queue entry cancellation requested","entry_id":"q-123"}', {
      status: 202,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.cancelQueueEntry('q-123')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/queue/q-123/cancel')
    expect(fetch.mock.calls[0][1].method).toBe('POST')
  })
})

describe('storage file download', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('downloads storage file as blob when response is ok', async () => {
    const fakeBlob = new Blob(['binary data'], { type: 'application/octet-stream' })
    const fetch = vi.fn(async () => new Response(fakeBlob, {
      status: 200,
      headers: { 'content-disposition': 'attachment; filename="test.tar.zst"' },
    }))
    vi.stubGlobal('fetch', fetch)

    const blob = await api.downloadStorageFile(42, 'backups/test.tar.zst')

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/42/files?path=backups%2Ftest.tar.zst')
    expect(blob).toBeInstanceOf(Blob)
  })

  it('throws error with message from error json when response is not ok', async () => {
    const fetch = vi.fn(async () => new Response('{"error":"file not found: missing"}', {
      status: 404,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await expect(api.downloadStorageFile(42, 'backups/missing.tar.zst'))
      .rejects.toThrow('file not found: missing')
  })

  it('throws authorization error on 401 response', async () => {
    const fetch = vi.fn(async () => new Response('Unauthorized', {
      status: 401,
      headers: { 'content-type': 'text/plain' },
    }))
    vi.stubGlobal('fetch', fetch)

    await expect(api.downloadStorageFile(42, 'backups/test.tar.zst'))
      .rejects.toThrow('Not authorized — your session or API key may have expired.')
  })

  it('falls back to text body when response error is non-JSON', async () => {
    const fetch = vi.fn(async () => new Response('Bad Gateway from proxy', {
      status: 502,
      headers: { 'content-type': 'text/plain' },
    }))
    vi.stubGlobal('fetch', fetch)

    await expect(api.downloadStorageFile(42, 'backups/test.tar.zst'))
      .rejects.toThrow('Bad Gateway from proxy')
  })
})

describe('mounts', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('lists active mounts with active filter', async () => {
    const fetch = vi.fn(async () => new Response('[]', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.listMounts(true)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/mounts?active=true')
  })

  it('acknowledges an off-server copy of vault.key with a POST', async () => {
    const fetch = vi.fn(async () => new Response('{"acknowledged":true}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    const res = await api.acknowledgeServerKey()

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/settings/server-key/acknowledge')
    expect(fetch.mock.calls[0][1].method).toBe('POST')
    expect(res).toEqual({ acknowledged: true })
  })

  it('gets mount details by id', async () => {
    const fetch = vi.fn(async () => new Response('{"id":42}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    const res = await api.getMount(42)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/mounts/42')
    expect(res).toEqual({ id: 42 })
  })

  it('mounts restore point for job', async () => {
    const fetch = vi.fn(async () => new Response('{"id":1,"status":"active"}', {
      status: 201,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    const res = await api.mountRestorePoint(10, 20)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/jobs/10/restore-points/20/mount')
    expect(fetch.mock.calls[0][1]?.method).toBe('POST')
    expect(res).toEqual({ id: 1, status: 'active' })
  })

  it('unmounts session by id', async () => {
    const fetch = vi.fn(async () => new Response('{"ok":true}', {
      status: 200,
      headers: { 'content-type': 'application/json' },
    }))
    vi.stubGlobal('fetch', fetch)

    await api.unmount(5)

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/mounts/5/unmount')
    expect(fetch.mock.calls[0][1]?.method).toBe('POST')
  })
})


describe('restore-point contents timeout (issue #449)', () => {
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  // fetch that never resolves on its own and rejects like the browser when
  // the request's AbortSignal fires.
  function stubHangingFetch() {
    const fetch = vi.fn((_url, { signal }) => new Promise((_resolve, reject) => {
      signal.addEventListener('abort', () => {
        reject(new DOMException('The operation was aborted.', 'AbortError'))
      })
    }))
    vi.stubGlobal('fetch', fetch)
    return fetch
  }

  it('waits past the default 15 s and aborts at 130 s', async () => {
    vi.useFakeTimers()
    const fetch = stubHangingFetch()

    const pending = api.getRestorePointContents(1, 2, 'appdata')
    let settled = false
    pending.then(() => { settled = true }, () => { settled = true })

    await vi.advanceTimersByTimeAsync(15000)
    expect(settled).toBe(false)
    expect(fetch.mock.calls[0][1].signal.aborted).toBe(false)

    const assertion = expect(pending).rejects.toThrow('Request timed out')
    await vi.advanceTimersByTimeAsync(130000 - 15000)
    await assertion
  })

  it('waits past 15 s and aborts at 130 s for healthCheckStorage', async () => {
    vi.useFakeTimers()
    const fetch = stubHangingFetch()

    const pending = api.healthCheckStorage(7)
    let settled = false
    pending.then(() => { settled = true }, () => { settled = true })

    await vi.advanceTimersByTimeAsync(15000)
    expect(settled).toBe(false)
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/7/health-check')
    expect(fetch.mock.calls[0][1].method).toBe('POST')
    expect(fetch.mock.calls[0][1].signal.aborted).toBe(false)

    const assertion = expect(pending).rejects.toThrow('Request timed out')
    await vi.advanceTimersByTimeAsync(130000 - 15000)
    await assertion
  })

  it('keeps the 15 s default for other requests', async () => {
    vi.useFakeTimers()
    stubHangingFetch()

    const pending = api.listJobs()
    const assertion = expect(pending).rejects.toThrow('Request timed out')
    await vi.advanceTimersByTimeAsync(15000)
    await assertion
  })

  it('exposes the HTTP status on error responses', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"vault daemon request timed out"}', {
      status: 504,
      headers: { 'content-type': 'application/json' },
    })))

    const err = await api.getRestorePointContents(1, 2, 'appdata').catch(e => e)
    expect(err).toBeInstanceOf(Error)
    expect(err.message).toBe('vault daemon request timed out')
    expect(err.status).toBe(504)
  })

  it('exposes the status on 401 responses too', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"unauthorized"}', {
      status: 401,
      headers: { 'content-type': 'application/json' },
    })))

    const err = await api.getRestorePointContents(1, 2, 'appdata').catch(e => e)
    expect(err.message).toBe('Not authorized — your session or API key may have expired.')
    expect(err.status).toBe(401)
  })
})

describe('dedup key recovery (issue #451)', () => {
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('posts the passphrase to the rewrap route with the long timeout', async () => {
    vi.useFakeTimers()
    const fetch = vi.fn((_url, { signal }) => new Promise((_resolve, reject) => {
      signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    }))
    vi.stubGlobal('fetch', fetch)

    const pending = api.rewrapDedupKeys('pw')
    let settled = false
    pending.then(() => { settled = true }, () => { settled = true })
    await vi.advanceTimersByTimeAsync(15000)
    expect(settled).toBe(false)
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/storage/dedup-keys/rewrap')
    expect(fetch.mock.calls[0][1].method).toBe('POST')
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ passphrase: 'pw' })
    const assertion = expect(pending).rejects.toThrow('Request timed out')
    await vi.advanceTimersByTimeAsync(130000 - 15000)
    await assertion
  })

  it('downloads the server key as a blob and surfaces errors with status', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(new Uint8Array(32), { status: 200 })))
    const blob = await api.downloadServerKey()
    expect(blob.size).toBe(32)

    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"server key is not configured"}', {
      status: 503, headers: { 'content-type': 'application/json' },
    })))
    const err = await api.downloadServerKey().catch(e => e)
    expect(err.message).toBe('server key is not configured')
    expect(err.status).toBe(503)
  })
})

describe('assistant keys', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('lists metadata, issues one key and revokes its ID', async () => {
    const record = { id: 12, name: 'Recovery advisor', created_at: '2026-11-12T00:00:00Z' }
    const issued = { ...record, assistant_key: 'fixture-key' }
    const fetch = vi.fn()
      .mockResolvedValueOnce(Response.json([record]))
      .mockResolvedValueOnce(Response.json(issued, { status: 201 }))
      .mockResolvedValueOnce(new Response(null, { status: 204 }))
    vi.stubGlobal('fetch', fetch)

    await expect(api.listAssistantKeys()).resolves.toEqual([record])
    await expect(api.createAssistantKey(record.name)).resolves.toEqual(issued)
    await expect(api.revokeAssistantKey(record.id)).resolves.toBeNull()

    expect(fetch.mock.calls.map(([path, request]) => [path, request.method])).toEqual([
      ['/api/v1/settings/assistant-keys', 'GET'],
      ['/api/v1/settings/assistant-keys', 'POST'],
      ['/api/v1/settings/assistant-keys/12', 'DELETE'],
    ])
    expect(JSON.parse(fetch.mock.calls[1][1].body)).toEqual({ name: record.name })
  })
})

describe('disaster recovery kit', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('posts the opt-in and returns the ZIP with the server-chosen name', async () => {
    const fetch = vi.fn(async () => new Response(new Uint8Array([0x50, 0x4b, 3, 4]), {
      status: 200,
      headers: { 'content-type': 'application/zip', 'content-disposition': 'attachment; filename="vault-dr-kit-Tower-2026-12-13.zip"' },
    }))
    vi.stubGlobal('fetch', fetch)
    const kit = await api.exportRecoveryKit(true)
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/recovery/kit')
    expect(fetch.mock.calls[0][1].method).toBe('POST')
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ include_server_key: true })
    expect(kit.filename).toBe('vault-dr-kit-Tower-2026-12-13.zip')
    expect(kit.blob.size).toBe(4)
  })

  it('never asks for vault.key unless told to, and falls back to a safe name', async () => {
    const fetch = vi.fn(async () => new Response(new Uint8Array(1), { status: 200, headers: { 'content-disposition': 'attachment; filename="../../evil"' } }))
    vi.stubGlobal('fetch', fetch)
    const kit = await api.exportRecoveryKit()
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ include_server_key: false })
    expect(kit.filename).toBe('vault-dr-kit.zip')
  })

  it('surfaces the daemon error and status', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"only available from the Vault host"}', { status: 403 })))
    const err = await api.exportRecoveryKit(true).catch(e => e)
    expect(err.message).toBe('only available from the Vault host')
    expect(err.status).toBe(403)
  })
})

describe('flash preset', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('requests the Flash Drive safety rules', async () => {
    const fetch = vi.fn(async () => Response.json({ safety_exclusions: [] }))
    vi.stubGlobal('fetch', fetch)

    await api.getFlashPreset()

    expect(fetch).toHaveBeenCalledOnce()
    expect(fetch.mock.calls[0][0]).toBe('/api/v1/presets/flash')
  })
})

describe('flash downloads', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('posts the ZIP and single-file requests and returns the file and its name', async () => {
    const fetch = vi.fn(async () => new Response(new Blob(['zip']), {
      headers: { 'Content-Disposition': 'attachment; filename=tower-boot-backup-20261213-0905.zip' },
    }))
    vi.stubGlobal('fetch', fetch)

    const zip = await api.downloadFlashZip(7, { item: 'Flash Drive', disable_autostart: true })
    const file = await api.downloadFlashFile(7, { path: 'config/disk.cfg', disable_autostart: false })

    expect(fetch.mock.calls.map(([path, request]) => [path, request.method])).toEqual([
      ['/api/v1/restore-points/7/flash-zip', 'POST'],
      ['/api/v1/restore-points/7/flash-file', 'POST'],
    ])
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ item: 'Flash Drive', disable_autostart: true })
    expect(JSON.parse(fetch.mock.calls[1][1].body)).toEqual({ path: 'config/disk.cfg', disable_autostart: false })
    expect(zip.filename).toBe('tower-boot-backup-20261213-0905.zip')
    expect(await zip.blob.text()).toBe('zip')
    expect(file.filename).toBe('tower-boot-backup-20261213-0905.zip')
  })

  it('reads RFC 5987 file names and falls back when none is sent', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('x', {
      headers: { 'Content-Disposition': "attachment; filename*=utf-8''my%20file.cfg" },
    })))
    expect((await api.downloadFlashFile(1, { path: 'a' })).filename).toBe('my file.cfg')
    vi.stubGlobal('fetch', vi.fn(async () => new Response('x')))
    expect((await api.downloadFlashFile(1, { path: 'a' })).filename).toBe('download')
  })

  it('surfaces the server error message', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'a backup is running', code: 'busy' }, { status: 409 })))
    await expect(api.downloadFlashZip(1, {})).rejects.toMatchObject({ message: 'a backup is running', status: 409 })
  })
})

describe('restore drills (#793)', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('pins every Restore Drill request', async () => {
    const fetch = vi.fn(async () => Response.json({}))
    vi.stubGlobal('fetch', fetch)

    await api.getRecoveryDrills()
    await api.startJobDrill(3)
    await api.startRestorePointDrill(3, 17)
    await api.listJobDrills(3)
    await api.listJobDrills(3, 5)
    await api.getJobDrill(3, 9)
    await api.cancelJobDrill(3, 9)
    await api.updateJobDrillSchedule(3, '0 5 * * 0')

    expect(fetch.mock.calls.map(([path, req]) => `${req.method} ${path}`)).toEqual([
      'GET /api/v1/recovery/drills',
      'POST /api/v1/jobs/3/drills',
      'POST /api/v1/jobs/3/restore-points/17/drills',
      'GET /api/v1/jobs/3/drills?limit=50',
      'GET /api/v1/jobs/3/drills?limit=5',
      'GET /api/v1/jobs/3/drills/9',
      'POST /api/v1/jobs/3/drills/9/cancel',
      'PUT /api/v1/jobs/3/drill-schedule',
    ])
    expect(JSON.parse(fetch.mock.calls.at(-1)[1].body)).toEqual({ drill_schedule: '0 5 * * 0' })
  })

  it('pins the Drill Target requests (#856), always confirmed', async () => {
    const fetch = vi.fn(async () => Response.json({}))
    vi.stubGlobal('fetch', fetch)

    await api.addDrillTarget('pg-drill', 'postgres')
    await api.deleteDrillTarget(4)
    await api.getDrillTargetCandidates()

    expect(fetch.mock.calls.map(([path, req]) => `${req.method} ${path}`)).toEqual([
      'POST /api/v1/recovery/drill-targets',
      'DELETE /api/v1/recovery/drill-targets/4',
      'GET /api/v1/recovery/drill-targets/candidates',
    ])
    expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({ container_name: 'pg-drill', db_kind: 'postgres', confirm: true })
  })

  it('waits past the server\'s 45 s Docker check on the Drill Target requests (#856)', async () => {
    vi.useFakeTimers()
    try {
      const fetch = vi.fn((_url, { signal }) => new Promise((_resolve, reject) => {
        signal.addEventListener('abort', () => reject(new DOMException('The operation was aborted.', 'AbortError')))
      }))
      vi.stubGlobal('fetch', fetch)
      const add = api.addDrillTarget('pg-drill', 'postgres')
      const list = api.getDrillTargetCandidates()
      add.catch(() => {})
      list.catch(() => {})
      await vi.advanceTimersByTimeAsync(46000)
      expect(fetch.mock.calls.map(([, req]) => req.signal.aborted)).toEqual([false, false])
    } finally {
      vi.useRealTimers()
    }
  })

  it('keeps the code of a refused start, so turned off is not read as busy (#855)', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => Response.json({ error: 'Restore Drills are turned off', code: 'restore_drills_disabled' }, { status: 409 })))
    await expect(api.startJobDrill(3)).rejects.toMatchObject({ status: 409, code: 'restore_drills_disabled', message: 'Restore Drills are turned off' })
  })
})

describe('ignored items (#834)', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('lists, adds, and removes ignored items with encoded URL segments', async () => {
    const fetch = vi.fn(async () => Response.json([]))
    vi.stubGlobal('fetch', fetch)

    await api.listIgnoredItems()
    await api.addIgnoredItem('container', 'gluetun')
    await api.removeIgnoredItem('vm', 'Windows 11')

    expect(fetch.mock.calls.map(([path, req]) => `${req.method} ${path}`)).toEqual([
      'GET /api/v1/ignored-items',
      'POST /api/v1/ignored-items',
      'DELETE /api/v1/ignored-items/vm/Windows%2011',
    ])
    expect(JSON.parse(fetch.mock.calls[1][1].body)).toEqual({
      item_type: 'container',
      item_name: 'gluetun',
    })
  })
})

describe('daemon outage marking (#885)', () => {
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('marks a fetch the browser could not send as unreachable', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => { throw new TypeError('Failed to fetch') }))
    const err = await api.listJobs().catch(e => e)
    expect(err.message).toBe('Failed to fetch')
    expect(isDaemonUnreachable(err)).toBe(true)
  })

  it('marks its own request timeout as unreachable', async () => {
    vi.useFakeTimers()
    vi.stubGlobal('fetch', vi.fn((_url, { signal }) => new Promise((_resolve, reject) => {
      signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    })))
    const pending = api.listJobs().catch(e => e)
    await vi.advanceTimersByTimeAsync(15000)
    const err = await pending
    expect(err.message).toBe('Request timed out')
    expect(isDaemonUnreachable(err)).toBe(true)
  })

  it('does not mark an error the daemon answered with', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response('{"error":"runner not configured"}', {
      status: 503, headers: { 'content-type': 'application/json' },
    })))
    const err = await api.listJobs().catch(e => e)
    expect(err.status).toBe(503)
    expect(isDaemonUnreachable(err)).toBe(false)
  })
})

describe('Logs page requests (#915)', () => {
  afterEach(() => vi.unstubAllGlobals())

  const okJSON = (body) => vi.fn(async () => Response.json(body))

  it('asks for several runs\' log tails in one request', async () => {
    const body = { runs: { 3: { entries: [], last_id: 0 } } }
    const fetch = okJSON(body)
    vi.stubGlobal('fetch', fetch)
    await expect(api.getRunLogsBatch([3, 9, 12])).resolves.toEqual(body)
    await api.getRunLogsBatch([4], { limit: 50 })
    expect(fetch.mock.calls.map((c) => c[0])).toEqual([
      '/api/v1/runs/logs?ids=3,9,12&tail=true&limit=1000',
      '/api/v1/runs/logs?ids=4&tail=true&limit=50',
    ])
  })

  // A fetch that only settles when its signal aborts, like a real one in flight.
  const hangingFetch = () => vi.fn((_url, { signal }) => new Promise((_resolve, reject) => {
    signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
  }))

  it.each([
    ['getActivity', (signal) => api.getActivity(1000, '', 50, { signal })],
    ['getRunLogs', (signal) => api.getRunLogs(3, { tail: true, signal })],
    ['getRunLogsBatch', (signal) => api.getRunLogsBatch([3], { signal })],
  ])('%s stops when the caller aborts, without reporting the daemon unreachable', async (_name, call) => {
    vi.stubGlobal('fetch', hangingFetch())
    const controller = new AbortController()
    const pending = call(controller.signal)
    controller.abort()
    const err = await pending.catch((e) => e)
    expect(err.name).toBe('AbortError')
    expect(isDaemonUnreachable(err)).toBe(false)
  })

  it('does not send a request whose signal is already aborted', async () => {
    const fetch = hangingFetch()
    vi.stubGlobal('fetch', fetch)
    const controller = new AbortController()
    controller.abort()
    const err = await api.getActivity(30, '', 0, { signal: controller.signal }).catch((e) => e)
    expect(err.name).toBe('AbortError')
    expect(fetch).not.toHaveBeenCalled()
  })

  it('still times out as unreachable when the caller has not aborted', async () => {
    vi.useFakeTimers()
    try {
      vi.stubGlobal('fetch', hangingFetch())
      const pending = api.getActivity(30, '', 0, { signal: new AbortController().signal }).catch((e) => e)
      await vi.advanceTimersByTimeAsync(15000)
      const err = await pending
      expect(err.message).toBe('Request timed out')
      expect(isDaemonUnreachable(err)).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })
})
