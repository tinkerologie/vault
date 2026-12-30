// Job-level Digest-Only Container Backups toggle and deduplicated note (#665 / #878).
import { describe, expect, it } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import ContainerImageDigestOption from './ContainerImageDigestOption.svelte'

describe('ContainerImageDigestOption', () => {
  it('renders the toggle off by default with trade-off guidance when a Classic Destination is selected', async () => {
    render(ContainerImageDigestOption, { hasClassicDestination: true, allDedupDestinations: false })
    const sw = screen.getByRole('checkbox', { name: 'Digest-only container images' })
    expect(sw.checked).toBe(false)
    const helpId = sw.getAttribute('aria-describedby')
    expect(helpId).toBeTruthy()
    const helpText = document.getElementById(helpId)?.textContent ?? ''
    expect(helpText).toMatch(/image\.tar/)
    expect(helpText).toMatch(/registry access/i)
    expect(helpText).toMatch(/cached locally/i)
    expect(helpText).toMatch(/current tag/i)
    expect(helpText).toMatch(/fall back/i)

    await fireEvent.click(sw)
    expect(sw.checked).toBe(true)
    expect(screen.queryByRole('note')).toBeNull()
  })

  it('hides the toggle and renders a read-only note when all Destinations are Deduplicated', () => {
    render(ContainerImageDigestOption, { hasClassicDestination: false, allDedupDestinations: true })
    expect(screen.queryByRole('checkbox', { name: 'Digest-only container images' })).toBeNull()
    const note = screen.getByRole('note')
    expect(note.textContent).toMatch(/Deduplicated Destinations/i)
    expect(note.textContent).toMatch(/image\.tar/)
  })

  it('says what a PBS Destination stores, without a toggle (#1124)', () => {
    render(ContainerImageDigestOption, { hasClassicDestination: false, allDedupDestinations: false, hasPBSDestination: true })
    expect(screen.queryByRole('checkbox')).toBeNull()
    expect(screen.getByRole('note').textContent).toMatch(/Proxmox Backup Server.*digest.*built locally/s)
  })

  it('says it beside the toggle for a Classic Destination too (#1093)', () => {
    render(ContainerImageDigestOption, { hasClassicDestination: true, hasPBSDestination: true })
    expect(screen.getByRole('checkbox', { name: 'Digest-only container images' })).toBeTruthy()
    expect(screen.getByRole('note').textContent).toMatch(/Proxmox Backup Server gets the digest/)
  })

  it('renders nothing when no Destination is selected yet', () => {
    const { container } = render(ContainerImageDigestOption, { hasClassicDestination: false, allDedupDestinations: false })
    expect(screen.queryByRole('checkbox')).toBeNull()
    expect(screen.queryByRole('note')).toBeNull()
    expect(container.textContent?.trim()).toBe('')
  })
})
