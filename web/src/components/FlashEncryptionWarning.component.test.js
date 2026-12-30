import { describe, expect, it } from 'vitest'
import { render, screen } from '@testing-library/svelte'
import FlashEncryptionWarning from './FlashEncryptionWarning.svelte'

describe('FlashEncryptionWarning', () => {
  it('names the risk in text, not colour alone, and offers the fixes', () => {
    render(FlashEncryptionWarning, { id: 'w' })
    const note = document.getElementById('w')
    expect(note).toBeTruthy()
    expect(note.textContent).toContain('Flash Drive Backup without encryption')
    expect(note.textContent).toContain('/boot/config')
    expect(note.textContent).toMatch(/Encrypt the Job/)
    expect(note.textContent).toMatch(/Deduplicated Destination/)
    // Advisory only: never an alert that interrupts.
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('has a one-line compact form for Job cards', () => {
    render(FlashEncryptionWarning, { compact: true })
    expect(screen.getByText('Flash Drive Backup not encrypted')).toBeTruthy()
    expect(document.body.textContent).not.toContain('Deduplicated Destination')
  })
})
