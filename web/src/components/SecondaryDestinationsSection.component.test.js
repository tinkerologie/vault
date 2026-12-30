// Secondary Destination retention override (#899): switching off "Inherit Job
// retention" seeds the override from the Job's own Keep Last / Keep For.
import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import { fireEvent } from '@testing-library/dom'
import { tick } from 'svelte'
import SecondaryDestinationsSection from './SecondaryDestinationsSection.svelte'
import { emptySecondaryDestination } from '../lib/multi-dest.js'

const storage = [
  { id: 1, name: 'Local' },
  { id: 2, name: 'Offsite S3' },
]

async function customise(jobRetentionDefaults) {
  render(SecondaryDestinationsSection, {
    primaryDestId: 1,
    writableStorageList: storage,
    secondaryDestinations: [emptySecondaryDestination(2)],
    jobRetentionDefaults,
  })
  await fireEvent.click(screen.getByRole('checkbox', { name: 'Inherit Job retention' }))
  await tick()
  return [screen.getByLabelText('Keep Last').value, screen.getByLabelText('Keep For').value]
}

describe('SecondaryDestinationsSection retention override (#899)', () => {
  it('keeps no limit when the Job fields were cleared (Svelte 5 binds undefined)', async () => {
    expect(await customise({ retention_count: undefined, retention_days: undefined })).toEqual(['0', '0'])
  })

  it('copies the Job values', async () => {
    expect(await customise({ retention_count: 7, retention_days: 0 })).toEqual(['7', '0'])
  })
})

describe('SecondaryDestinationsSection with a Destination that manages its own retention (#1127)', () => {
  it('offers no retention there', () => {
    render(SecondaryDestinationsSection, {
      primaryDestId: 1,
      writableStorageList: [...storage, { id: 3, name: 'Backup Server', type: 'pbs', supports: { secondary: true, delete_backups: false } }],
      secondaryDestinations: [{ ...emptySecondaryDestination(3), inherit_retention: false }],
    })
    expect(screen.getByText('Retention is managed there, not by Vault.')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: 'Inherit Job retention' })).toBeNull()
    expect(screen.queryByLabelText('Keep Last')).toBeNull()
  })
})
