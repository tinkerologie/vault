// Dashboard AppData Backup migration banner (#1019): it describes the current
// 4-step wizard, not the retired validation and cutover gates (ADR 0013).
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { render, screen, within } from '@testing-library/svelte'

const api = vi.hoisted(() => ({
  health: vi.fn(async () => ({ status: 'ok', version: '2026.12.01' })),
  detectAppdataMigration: vi.fn(async () => ({ detected: true })),
  listAppdataMigrationSessions: vi.fn(async () => ({ sessions: [] })),
}))

vi.mock('../lib/api.js', () => ({
  api: new Proxy(api, { get: (t, k) => t[k] ?? (async () => []) }),
  isReplicaMode: () => false,
}))
vi.mock('../lib/ws.svelte.js', () => ({ onWsMessage: () => () => {} }))
vi.mock('../lib/router.svelte.js', () => ({ navigate: vi.fn() }))

import Dashboard from './Dashboard.svelte'

beforeEach(() => {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
})
afterEach(() => { delete globalThis.ResizeObserver })

it.each([
  ['a new migration', [], 'Start Guided Migration', 'Import your AppData Backup history read-only and set up Vault Jobs for future backups.'],
  ['an unfinished migration', [{ id: 1, status: 'discovered' }], 'Resume Migration', 'Resume your guided migration to verify and import your backup sets, then set up Vault Jobs for future backups.'],
])('describes %s', async (_name, sessions, action, text) => {
  api.listAppdataMigrationSessions.mockResolvedValue({ sessions })
  render(Dashboard)
  const banner = await screen.findByRole('region', { name: 'AppData Backup migration available' })
  expect(within(banner).getByRole('link', { name: action })).toBeTruthy()
  expect(within(banner).getByText(text)).toBeTruthy()
  expect(banner.textContent).not.toMatch(/Production Job|cutover|validat/i)
})
