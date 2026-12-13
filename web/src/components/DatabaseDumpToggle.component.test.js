// Per-container Database Dump opt-in (#259, #792): engine-specific labels for
// every kind discovery reports.
import { describe, expect, it, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/svelte'
import DatabaseDumpToggle from './DatabaseDumpToggle.svelte'

describe('DatabaseDumpToggle', () => {
  it.each([
    ['mongodb', 'MongoDB', /mongodump archive \(database\.archive\)/],
    ['redis', 'Redis', /RDB snapshot \(database\.rdb\)/],
    ['valkey', 'Valkey', /RDB snapshot \(database\.rdb\)/],
    ['postgres', 'PostgreSQL', /SQL dump \(database\.sql\)/],
  ])('names the %s engine and its artefact', (kind, label, artefact) => {
    render(DatabaseDumpToggle, { name: 'db', kind, checked: false, onchange: vi.fn() })
    expect(screen.getByRole('checkbox', { name: `Also save a ${label} Database Dump for db` })).toBeTruthy()
    expect(screen.getByText(artefact)).toBeTruthy()
  })

  it('explains the AOF-safe restore for Redis and Valkey', () => {
    render(DatabaseDumpToggle, { name: 'cache', kind: 'valkey', checked: true, onchange: vi.fn() })
    expect(screen.getByText(/keeps its AOF files/)).toBeTruthy()
    expect(screen.getByRole('checkbox', { name: /Valkey Database Dump for cache/ }).checked).toBe(true)
  })

  it('says MongoDB credentials never reach the command line', () => {
    render(DatabaseDumpToggle, { name: 'unifi-db', kind: 'mongodb', checked: false, onchange: vi.fn() })
    expect(screen.getByText(/never the command line/)).toBeTruthy()
  })

  it('reports the new value', async () => {
    const onchange = vi.fn()
    render(DatabaseDumpToggle, { name: 'mongo', kind: 'mongodb', checked: false, onchange })
    await fireEvent.click(screen.getByRole('checkbox', { name: /MongoDB Database Dump for mongo/ }))
    expect(onchange).toHaveBeenCalledWith(true)
  })

  it('falls back to the raw kind for an unknown engine', () => {
    render(DatabaseDumpToggle, { name: 'x', kind: 'cockroach', checked: false, onchange: vi.fn() })
    expect(screen.getByRole('checkbox', { name: 'Also save a cockroach Database Dump for x' })).toBeTruthy()
  })
})
