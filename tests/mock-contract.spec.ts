// The Playwright mock API must serve the daemon's response shapes (#890).
// tests/contracts/daemon-shapes.json is generated from the real Go handlers by
// TestDaemonShapeContract; this spec checks the mock's defaults against it.
import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { diffSkeleton, shapeSkeleton, type Skeleton } from './helpers/shape-contract';
import contractJson from './contracts/daemon-shapes.json';

interface Contract {
  map_paths: Record<string, Record<string, boolean>>;
  shapes: Record<string, Skeleton>;
}

const contract = contractJson as unknown as Contract;

async function call(page: Page, method: string, url: string): Promise<unknown> {
  return page.evaluate(async ([m, u]) => {
    const res = await fetch(u, { method: m });
    if (!res.ok) throw new Error(`${m} ${u}: ${res.status}`);
    return res.json();
  }, [method, url]);
}

function diff(name: string, body: unknown): string[] {
  return diffSkeleton(contract.shapes[name], shapeSkeleton(body, '', contract.map_paths[name] ?? {}));
}

test.describe('mock API matches the daemon shape contract', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto('/#/');
  });

  test('contract covers every checked endpoint', () => {
    expect(Object.keys(contract.shapes).sort()).toEqual(
      ['capacity_check', 'health_summary', 'history_trend', 'history_trend_duration', 'storage_capacity', 'storage_detect_dedup'],
    );
  });

  test('GET /history/trend (size)', async ({ page }) => {
    expect(diff('history_trend', await call(page, 'GET', '/api/v1/history/trend?period=30d&metric=size'))).toEqual([]);
  });

  test('GET /history/trend (duration)', async ({ page }) => {
    expect(diff('history_trend_duration', await call(page, 'GET', '/api/v1/history/trend?period=7d&metric=duration'))).toEqual([]);
  });

  test('GET /storage capacity', async ({ page }) => {
    const list = await call(page, 'GET', '/api/v1/storage') as { name: string; capacity: unknown }[];
    expect(list.length).toBeGreaterThan(0);
    for (const dest of list) {
      if (dest.capacity === null) continue;
      expect(diff('storage_capacity', dest.capacity), dest.name).toEqual([]);
    }
  });

  test('POST /storage/{id}/capacity-check', async ({ page }) => {
    const body = await call(page, 'POST', '/api/v1/storage/1/capacity-check') as { capacity: unknown };
    expect(diff('capacity_check', body)).toEqual([]);
  });

  test('POST /storage/detect-dedup', async ({ page }) => {
    expect(diff('storage_detect_dedup', await call(page, 'POST', '/api/v1/storage/detect-dedup'))).toEqual([]);
  });

  test('GET /health/summary', async ({ page }) => {
    expect(diff('health_summary', await call(page, 'GET', '/api/v1/health/summary'))).toEqual([]);
  });
});

test.describe('shape contract comparison', () => {
  test('flags the pre-#890 drifted mock shapes', () => {
    expect(diff('history_trend', { points: [{ date: '2026-10-01', value: 1 }] })).toEqual(expect.arrayContaining([
      '$.bucket: missing from mock',
      '$.points[].start: missing from mock',
      '$.points[].date: not sent by the daemon',
    ]));
    expect(diff('storage_capacity', { free_bytes: 1, total_bytes: 2 })).toContain('$.used_bytes: missing from mock');
    expect(diff('health_summary', { uptime: 1 })).toEqual(expect.arrayContaining([
      '$.protected_items: missing from mock',
      '$.uptime: not sent by the daemon',
    ]));
  });

  test('flags type changes and tolerates nulls and empty lists', () => {
    expect(diffSkeleton({ a: 'number' }, { a: 'string' })).toEqual(['$.a: daemon number, mock string']);
    expect(diffSkeleton({ a: ['string'] }, { a: 'string' })).toEqual(['$.a: daemon array, mock string']);
    expect(diffSkeleton({ a: { b: 'number' } }, { a: 'number' })).toEqual(['$.a: daemon object, mock number']);
    expect(diffSkeleton({ a: 'null', b: [] }, { a: 'string', b: ['number'] })).toEqual([]);
    expect(shapeSkeleton({ m: { x: 1, y: 2 } }, '', { m: true })).toEqual({ m: { '*': 'number' } });
    expect(shapeSkeleton({ m: {} }, '', { m: true })).toEqual({ m: {} });
  });
});
