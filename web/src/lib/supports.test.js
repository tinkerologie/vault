import { describe, expect, it } from 'vitest'
import { anySupports, jobRefusal, pointSupports, supports, targetRefusal, appliesRetention } from './supports.js'

const nothing = { id: 2, name: 'Bare', supports: { primary: false, secondary: false, mount: false } }
const foldersOnly = {
  id: 3,
  name: 'Folders',
  supports: { primary: true, secondary: false, encryption: false, backup_folder: true, backup_flash: false, backup_vm: false },
}
const older = { id: 4, name: 'Older' }

describe('supports', () => {
  it('refuses only what the daemon reports as unsupported', () => {
    expect(supports(nothing, 'mount')).toBe(false)
    expect(supports(foldersOnly, 'primary')).toBe(true)
    expect(supports(older, 'mount')).toBe(true)
    expect(supports(undefined, 'mount')).toBe(true)
  })

  it('needs one Destination that supports a Job option', () => {
    expect(anySupports([nothing, older], 'mount')).toBe(true)
    expect(anySupports([nothing], 'mount')).toBe(false)
    expect(anySupports([], 'mount')).toBe(true)
  })

  it('asks the Destination that holds a Restore Point', () => {
    const jobs = [{ id: 9, storage_dest_id: 2 }]
    expect(pointSupports({ job_id: 9 }, 'mount', [nothing, older], jobs)).toBe(false)
    expect(pointSupports({ job_id: 9, storage_dest_id: 4 }, 'mount', [nothing, older], jobs)).toBe(true)
  })
})

describe('targetRefusal', () => {
  it('names what the Job needs and the Destination lacks', () => {
    expect(targetRefusal(nothing, 'primary', {})).toBe('does not support being a Primary Destination')
    expect(targetRefusal(foldersOnly, 'secondary', {})).toBe('does not support being a Secondary Destination')
    expect(targetRefusal(foldersOnly, 'primary', { encryption: 'age' })).toBe('does not support Jobs encrypted with the Backup Passphrase')
    expect(targetRefusal(foldersOnly, 'primary', { items: [{ item_type: 'folder' }, { item_type: 'vm' }] })).toBe('does not support VM backups')
    expect(targetRefusal(foldersOnly, 'primary', { items: [{ item_type: 'folder', settings: '{"preset":"flash"}' }] })).toBe('does not support Flash Drive Backups')
  })

  it('takes a keyfile of the Destination instead of the Backup Passphrase', () => {
    const dest = (config) => ({ supports: { encryption: false, keyfile_encryption: true }, config })
    const job = { encryption: 'age' }
    expect(targetRefusal(dest('{"encryption_key":"••••••••"}'), 'primary', job)).toBe('')
    expect(targetRefusal(dest({ encryption_key: 'x' }), 'primary', job)).toBe('')
    for (const config of ['{}', 'broken', undefined]) {
      expect(targetRefusal(dest(config), 'primary', job)).toBe('has no PBS keyfile to encrypt with')
    }
    expect(targetRefusal(dest('{}'), 'primary', {})).toBe('')
  })

  it('leaves out a container that is only stopped and started', () => {
    const noContainers = { supports: { backup_container: false } }
    const item = { item_type: 'container', settings: { skip_backup: true, group: 'web' } }
    expect(targetRefusal(noContainers, 'primary', { items: [item] })).toBe('')
    expect(targetRefusal(noContainers, 'primary', { items: [{ ...item, settings: { skip_backup: true } }] })).toBe('does not support container backups')
  })

  it('allows what is supported', () => {
    expect(targetRefusal(foldersOnly, 'primary', { items: [{ item_type: 'folder' }] })).toBe('')
    expect(targetRefusal(older, 'secondary', { encryption: 'age', items: [{ item_type: 'zfs' }, { item_type: 'other' }] })).toBe('')
  })
})

describe('jobRefusal', () => {
  it('checks each Destination in its role', () => {
    const job = { storage_dest_id: 3, secondary_destinations: [{ storage_dest_id: 4 }], items: [{ item_type: 'folder' }] }
    expect(jobRefusal(job, [foldersOnly, older])).toBe('')
    expect(jobRefusal({ ...job, storage_dest_id: 4, secondary_destinations: [{ storage_dest_id: 3 }] }, [foldersOnly, older]))
      .toBe('Folders does not support being a Secondary Destination')
  })
})

describe('appliesRetention (#1128)', () => {
  it('follows the retention mode of a PBS Destination', () => {
    const pbs = (config) => ({ type: 'pbs', config, supports: { delete_backups: true } })
    expect(appliesRetention(pbs('{"retention_mode":"vault"}'))).toBe(true)
    for (const config of ['{"retention_mode":"pbs"}', '{}', '', 'broken']) expect(appliesRetention(pbs(config))).toBe(false)
    expect(appliesRetention({ type: 'local', config: '{}', supports: { delete_backups: true } })).toBe(true)
    expect(appliesRetention({ type: 'local', supports: { delete_backups: false } })).toBe(false)
    expect(appliesRetention(older)).toBe(true)
  })
})
