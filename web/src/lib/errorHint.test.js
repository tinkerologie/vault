import { describe, expect, it } from 'vitest'
import { errorHint, summarizeItemFailures } from './errorHint.js'

// Restore Run 384 on the live host (#919): Docker wasn't running.
const DOCKER_DOWN = 'loading image: failed to connect to the docker API at unix:///var/run/docker.sock; check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory'

describe('errorHint', () => {
  it('explains the Docker socket case and names the path to exclude', () => {
    const hint = errorHint('backup chunked: backup volume /var/run/docker.sock: folder: open source root: open /run/docker.sock: no such device or address')
    expect(hint?.kind).toBe('special-file')
    expect(hint?.cause).toBe("The Docker socket can't be backed up.")
    expect(hint?.action).toContain('/var/run/docker.sock')
    expect(hint?.excludePath).toBe('/var/run/docker.sock')
  })

  it('treats other sockets and special files the same way', () => {
    const hint = errorHint('backup volume /mnt/user/appdata/app/run.sock: open /mnt/user/appdata/app/run.sock: no such device or address')
    expect(hint?.kind).toBe('special-file')
    expect(hint?.cause).toBe("A socket or special file can't be backed up.")
    expect(hint?.excludePath).toBe('/mnt/user/appdata/app/run.sock')
  })

  it('asks to exclude the special file when the error names no path', () => {
    const hint = errorHint('read source: is a socket', { runType: 'backup' })
    expect(hint?.kind).toBe('special-file')
    expect(hint?.action).toBe("Exclude the socket or special file from this job's item, then run the backup again.")
    expect(hint?.excludePath).toBeUndefined()
  })

  it('maps permission denied', () => {
    const hint = errorHint('open /mnt/user/appdata/plex/db: permission denied')
    expect(hint?.kind).toBe('permission')
    expect(hint?.excludePath).toBeUndefined()
  })

  it('maps a full disk', () => {
    expect(errorHint('write /mnt/backup/x.tar: no space left on device')?.kind).toBe('no-space')
  })

  it.each([
    'dial tcp 10.0.0.2:22: connect: connection refused',
    'dial tcp 10.0.0.2:445: connect: no route to host',
    'read tcp 10.0.0.2:443: i/o timeout',
    'dial tcp: lookup nas: host is unreachable',
  ])('maps an unreachable destination: %s', (raw) => {
    expect(errorHint(raw)?.kind).toBe('unreachable')
  })

  it('maps a missing item', () => {
    expect(errorHint('stat /mnt/user/old: no such file or directory')?.kind).toBe('missing')
    expect(errorHint('container "web" not found')?.kind).toBe('missing')
  })

  it('returns null for errors it does not know, so the raw text shows', () => {
    expect(errorHint('checksum mismatch in chunk 42')).toBeNull()
    expect(errorHint('')).toBeNull()
    expect(errorHint(undefined)).toBeNull()
  })

  it('says Docker was down, not that the item is missing (#919)', () => {
    const hint = errorHint(DOCKER_DOWN, { runType: 'restore' })
    expect(hint?.kind).toBe('docker-unavailable')
    expect(hint?.cause).toBe("Vault couldn't connect to Docker.")
    expect(hint?.action).toBe('Start Docker on the Unraid server (Settings → Docker), then run the restore again.')
    expect(hint?.excludePath).toBeUndefined()
  })

  it('describes the failed Docker connection without claiming the whole run did nothing', () => {
    for (const runType of ['backup', 'restore']) {
      expect(errorHint(DOCKER_DOWN, { runType })?.cause).not.toMatch(/nothing|no item/i)
    }
  })

  it('uses backup wording for a Docker outage on a Backup Run', () => {
    const hint = errorHint(DOCKER_DOWN, { runType: 'backup' })
    expect(hint?.cause).toBe("Vault couldn't connect to Docker.")
    expect(hint?.action).toBe('Start Docker on the Unraid server (Settings → Docker), then run the backup again.')
    expect(errorHint(DOCKER_DOWN)?.cause).toBe("Vault couldn't connect to Docker.")
  })

  it.each([
    'Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?',
    'dial unix /var/run/docker.sock: connect: connection refused',
    'inspect container plex: Is the docker daemon running?',
  ])('maps a Docker daemon that refuses or is absent to docker-unavailable, not unreachable: %s', (raw) => {
    expect(errorHint(raw)?.kind).toBe('docker-unavailable')
  })

  it('keeps reading a Docker socket during a backup as a special file', () => {
    const hint = errorHint('backup volume /var/run/docker.sock: open /run/docker.sock: no such device or address', { runType: 'backup' })
    expect(hint?.kind).toBe('special-file')
    expect(hint?.excludePath).toBe('/var/run/docker.sock')
  })

  it.each(['permission', 'no-space', 'missing'])('never sends a Restore Run back to the backup or the job items (%s)', (kind) => {
    const raw = {
      permission: 'open /mnt/user/appdata/plex/db: permission denied',
      'no-space': 'write /mnt/user/appdata/x.tar: no space left on device',
      missing: 'stat /mnt/user/old: no such file or directory',
    }[kind]
    const hint = errorHint(raw, { runType: 'restore' })
    expect(hint?.kind).toBe(kind)
    expect(`${hint?.cause} ${hint?.action}`).not.toMatch(/backup|job's items/i)
    expect(hint?.action).toMatch(/run the restore again/)
  })

  it('keeps the backup wording for a missing item on a Backup Run', () => {
    expect(errorHint('stat /mnt/user/old: no such file or directory', { runType: 'backup' })?.action).toBe("Check whether it was moved or removed, and update the job's items.")
  })
})

describe('summarizeItemFailures', () => {
  const ok = { name: 'plex', type: 'container', status: 'ok' }
  const down = (name) => ({ name, type: 'container', status: 'failed', error: DOCKER_DOWN })

  it('returns null when no item failed', () => {
    expect(summarizeItemFailures([ok], 'backup')).toBeNull()
    expect(summarizeItemFailures([], 'backup')).toBeNull()
    expect(summarizeItemFailures(null, 'backup')).toBeNull()
  })

  it('puts 11 identical Docker errors in one group', () => {
    const items = Array.from({ length: 11 }, (_, i) => down(`app${i}`))
    const summary = summarizeItemFailures(items, 'restore')
    expect(summary?.failed).toBe(11)
    expect(summary?.total).toBe(11)
    expect(summary?.groups).toHaveLength(1)
    expect(summary?.groups[0].count).toBe(11)
    expect(summary?.groups[0].hint?.kind).toBe('docker-unavailable')
    expect(summary?.groups[0].hint?.cause).toBe("Vault couldn't connect to Docker.")
    expect(summary?.groups[0].errors).toEqual([DOCKER_DOWN])
  })

  it('keeps different causes in separate groups', () => {
    const items = [
      down('a'),
      { name: 'b', type: 'container', status: 'error', error: 'open /mnt/user/appdata/b: permission denied' },
      { name: 'c', type: 'container', status: 'failed', error: 'checksum mismatch in chunk 42' },
      { name: 'd', type: 'container', status: 'failed', error: 'checksum mismatch in chunk 42' },
      ok,
    ]
    const summary = summarizeItemFailures(items, 'backup')
    expect(summary?.failed).toBe(4)
    expect(summary?.total).toBe(5)
    expect(summary?.groups.map((group) => [group.hint?.kind ?? null, group.count])).toEqual([
      ['docker-unavailable', 1], ['permission', 1], [null, 2],
    ])
  })

  it('groups one hint kind with different raw errors and keeps each raw error', () => {
    const items = [
      { name: 'a', status: 'failed', error: 'stat /mnt/user/a: no such file or directory' },
      { name: 'b', status: 'failed', error: 'stat /mnt/user/b: no such file or directory' },
      { name: 'c', status: 'failed', error: 'stat /mnt/user/a: no such file or directory' },
    ]
    const [group] = summarizeItemFailures(items, 'backup')?.groups ?? []
    expect(group.count).toBe(3)
    expect(group.errors).toEqual(['stat /mnt/user/a: no such file or directory', 'stat /mnt/user/b: no such file or directory'])
  })

  it('keeps sockets with different paths apart, since each needs its own exclusion', () => {
    const items = ['/mnt/a/run.sock', '/mnt/b/run.sock'].map((path) => ({ name: path, status: 'failed', error: `backup volume ${path}: open ${path}: no such device or address` }))
    expect(summarizeItemFailures(items, 'backup')?.groups).toHaveLength(2)
  })

  it('counts a failed item without an error text in its own group', () => {
    const summary = summarizeItemFailures([{ name: 'a', status: 'failed' }, { name: 'b', status: 'failed' }], 'backup')
    expect(summary?.groups).toHaveLength(1)
    expect(summary?.groups[0]).toMatchObject({ count: 2, hint: null, errors: [] })
  })
})
