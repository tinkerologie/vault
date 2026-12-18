// The mock API keeps a sent retention of 0, as the daemon does: 0 is no limit
// and Job Intake stores it as sent (#899).
import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

async function call(page: Page, method: string, url: string, body?: unknown): Promise<any> {
  return page.evaluate(async ([m, u, b]) => {
    const res = await fetch(u as string, {
      method: m as string,
      headers: { 'Content-Type': 'application/json' },
      body: b === undefined ? undefined : JSON.stringify(b),
    });
    if (!res.ok) throw new Error(`${m} ${u}: ${res.status}`);
    return res.json();
  }, [method, url, body] as const);
}

test.describe('mock API keeps no-limit retention (#899)', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto('/#/');
  });

  // The REST handler decodes into a zero-valued db.Job and Job Intake applies
  // no defaults (only MCP uses db.DefaultJob), so an omitted field is 0 too.
  test('POST /jobs stores a sent 0/0, and an omitted value as 0 like the daemon', async ({ page }) => {
    const { id } = await call(page, 'POST', '/api/v1/jobs', { name: 'No limit', retention_count: 0, retention_days: 0 });
    const { job } = await call(page, 'GET', `/api/v1/jobs/${id}`);
    expect([job.retention_count, job.retention_days]).toEqual([0, 0]);

    const { id: other } = await call(page, 'POST', '/api/v1/jobs', { name: 'Defaults' });
    const { job: defaulted } = await call(page, 'GET', `/api/v1/jobs/${other}`);
    expect([defaulted.retention_count, defaulted.retention_days]).toEqual([0, 0]);
  });

  test('PUT /jobs/{id} stores a sent 0/0', async ({ page }) => {
    await call(page, 'PUT', '/api/v1/jobs/2', { retention_count: 0, retention_days: 0 });
    const { job } = await call(page, 'GET', '/api/v1/jobs/2');
    expect([job.retention_count, job.retention_days]).toEqual([0, 0]);
  });
});
