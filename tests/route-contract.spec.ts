// The Web UI, the Playwright mock API and the daemon must agree on routes
// (#963). tests/contracts/daemon-routes.json is walked from the daemon's Chi
// router by TestDaemonRouteContract (internal/api/contract_routes_test.go).
import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi, MOCK_ROUTES } from './mocks/vault-api';
import { callId, matchRoute, scanFrontendCalls, scanSource, type FrontendCall } from './helpers/route-contract';
import routesJson from './contracts/daemon-routes.json';

const routes = (routesJson as { routes: string[] }).routes;
const calls = scanFrontendCalls('web/src');

/**
 * Calls whose path is not a literal, by file and argument. Each is a wrapper
 * whose callers are scanned, or a request that never reaches the daemon.
 */
const DYNAMIC_CALLS: Record<string, string> = {
  'web/src/lib/api.js path': 'downloadPost and discovery wrap request(); their callers pass literal paths',
  'web/src/lib/api.js id':
    'Restore Request approve, review and stop post to the Unraid plugin page (buildNativeRestoreAction), not the daemon',
};

/**
 * Routes the Web UI calls that the mock leaves unserved, with the reason.
 * The mock answers them 404, as it does an unknown route.
 */
const MOCK_UNSERVED: Record<string, string> = {
  // AppData Backup Guided Migration: tests/migration.spec.ts routes the whole flow itself.
  'GET /api/v1/migrations/appdata/sessions/{id}': 'migration flow routed by tests/migration.spec.ts',
  'GET /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/contents': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/discover': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/refresh': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/cancel': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/verify': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/import': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/reconstruct': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/reviews/{reviewId}': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/complete': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-plan': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-approve': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/inplace-restore': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/repair/scan': 'migration flow routed by tests/migration.spec.ts',
  'POST /api/v1/migrations/appdata/repair/apply': 'migration flow routed by tests/migration.spec.ts',
  'DELETE /api/v1/migrations/appdata/imported-history/{jobId}': 'migration flow routed by tests/migration.spec.ts',
  // Secrets: the mock never hands out a passphrase or mints keys.
  'GET /api/v1/settings/encryption/passphrase': 'returns the backup passphrase; no spec reveals it',
  'POST /api/v1/settings/encryption': 'sets the backup passphrase; no spec sets it',
  'POST /api/v1/settings/api-key/rotate': 'mints an API key; no spec rotates it',
  'POST /api/v1/settings/assistant-keys': 'mints an Assistant Key; no spec issues one',
  'PATCH /api/v1/settings/assistant-keys/{id}': 'needs an issued Assistant Key; the mock lists none',
  'DELETE /api/v1/settings/assistant-keys/{id}': 'needs an issued Assistant Key; the mock lists none',
  'POST /api/v1/recovery/kit': 'a ZIP download that can carry vault.key; no spec exports it',
  // Storage maintenance on real files: no spec drives these.
  'POST /api/v1/storage/{id}/scan': 'scans backup storage for importable backups; no spec drives it',
  'POST /api/v1/storage/{id}/import': 'imports scanned backups; no spec drives it',
  'POST /api/v1/storage/{id}/scan-orphans': 'scans backup storage for orphaned files; no spec drives it',
  'POST /api/v1/storage/{id}/delete-orphans': 'deletes orphaned files; no spec drives it',
  'POST /api/v1/storage/{id}/gc': 'runs dedup garbage collection; no spec drives it',
  // Actions on state the default fixtures don't have.
  'POST /api/v1/queue/{id}/cancel': 'needs a queued run; specs that queue one route it',
  'DELETE /api/v1/jobs/{id}/items/{itemId}': 'removes a missing item; the default jobs have none',
  'POST /api/v1/jobs/{id}/drills/{drid}/cancel': 'needs a running Restore Drill; the defaults have none',
  'PUT /api/v1/jobs/{id}/drill-schedule': 'routed by tests/recovery-drills.spec.ts',
};

const dynamicKey = (c: FrontendCall) => `${c.where.split(':')[0]} ${c.expr}`;

test.describe('route contract', () => {
  test('the daemon route table is walked from the router', () => {
    expect(routes.length).toBeGreaterThan(100);
    expect(routes).toContain('GET /api/v1/jobs/{id}');
  });

  test('every route the Web UI calls is a daemon route', () => {
    const missing = calls.filter((c) => c.path && !matchRoute(routes, c.method, c.path)).map((c) => `${callId(c)} (${c.where})`);
    expect(missing).toEqual([]);
    expect(calls.filter((c) => c.path).length).toBeGreaterThan(150);
  });

  test('every call without a literal path is explained', () => {
    const dynamic = calls.filter((c) => !c.path);
    expect([...new Set(dynamic.map(dynamicKey))].sort()).toEqual(Object.keys(DYNAMIC_CALLS).sort());
  });

  test('the mock declares only daemon routes', () => {
    expect(MOCK_ROUTES.filter((r) => !routes.includes(r))).toEqual([]);
    expect(new Set(MOCK_ROUTES).size).toBe(MOCK_ROUTES.length);
  });

  test('the mock serves every route the Web UI calls, bar the listed exemptions', () => {
    const used = [...new Set(calls.filter((c) => c.path).map((c) => matchRoute(routes, c.method, c.path)!))];
    expect(used.filter((r) => !MOCK_ROUTES.includes(r) && !MOCK_UNSERVED[r]).sort()).toEqual([]);
    // A stale exemption: the mock serves it now, or the Web UI stopped calling it.
    for (const r of Object.keys(MOCK_UNSERVED)) {
      expect(MOCK_ROUTES, `${r} is exempted but the mock serves it`).not.toContain(r);
      expect(used, `${r} is exempted but the Web UI does not call it`).toContain(r);
    }
  });
});

test.describe('the mock serves exactly its declared routes', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto('/#/');
  });

  const fetchMock = (page: Page, method: string, url: string) => page.evaluate(async ([m, u]) => {
    const res = await fetch(u, m === 'GET' ? {} : { method: m, headers: { 'Content-Type': 'application/json' }, body: '{}' });
    return { status: res.status, text: await res.text() };
  }, [method, url] as const);

  test('every declared route is answered by a handler', async ({ page }) => {
    const unhandled: string[] = [];
    for (const r of MOCK_ROUTES) {
      if (r === 'GET /api/v1/ws') continue; // page.routeWebSocket
      const [method, pattern] = r.split(' ');
      const url = pattern.replace('{type}', 'container').replace(/\{[^}]+\}/g, '1').replace(/\/$/, '');
      const res = await fetchMock(page, method, url);
      if (res.text.includes('Mock endpoint not found')) unhandled.push(r);
    }
    expect(unhandled).toEqual([]);
  });

  test('an undeclared route is refused like an unknown daemon route', async ({ page }) => {
    // The pre-#963 mock answered this route, which the daemon never had.
    expect((await fetchMock(page, 'POST', '/api/v1/settings/discord/test')).status).toBe(404);
    // A daemon route the mock doesn't declare.
    expect((await fetchMock(page, 'POST', '/api/v1/jobs/1/restore-points/1/verify')).status).toBe(404);
    // A declared path with a method the daemon doesn't route there.
    expect((await fetchMock(page, 'DELETE', '/api/v1/containers')).status).toBe(405);
  });
});

test.describe('the Web UI call scanner', () => {
  test('finds literal, template, ternary and wrapper calls', () => {
    const found = scanSource(`
      a: () => request('GET', '/health'),
      b: (id, f) => request('DELETE', \`/storage/\${id}\${f ? '?deleteFiles=true' : ''}\`),
      c: (d) => request('GET', d ? '/jobs?details=true' : '/jobs'),
      d: (t, n) => buildApiRequest('GET', \`/icons/\${encodeURIComponent(t)}/\${encodeURIComponent(n)}\`),
      e: (limit, c) => request('GET', \`/activity?limit=\${limit}\${c ? '&category=' + c : ''}\`, null, { signal }),
      f: () => discovery('/vms'),
      g: (rp) => downloadPost(\`/restore-points/\${rp}/flash-zip\`, {}),
      h: (id) => request('POST', id, null, { buildRequest: buildRestoreStopRequest }),
      async function downloadPost(path, body) { buildApiRequest('POST', path, { body }) }
      let url = \`\${proto}//\${location.host}/api/v1/ws\`
    `, 'web/src/lib/x.js');
    expect(found.map((c) => c.path ? callId(c) : `${c.method} <${c.expr}>`)).toEqual([
      'GET /api/v1/health',
      'DELETE /api/v1/storage/{}',
      'GET /api/v1/jobs',
      'GET /api/v1/jobs',
      'GET /api/v1/icons/{}/{}',
      'GET /api/v1/activity',
      'GET /api/v1/vms',
      'POST /api/v1/restore-points/{}/flash-zip',
      'POST <id>',
      'POST <path>',
      'GET /api/v1/ws',
    ]);
  });

  test('matches paths to routes, preferring static segments', () => {
    const table = ['GET /api/v1/storage/{id}', 'POST /api/v1/storage/test', 'POST /api/v1/storage/{id}/test', 'GET /api/v1/jobs/', 'GET /*'];
    expect(matchRoute(table, 'POST', '/api/v1/storage/test')).toBe('POST /api/v1/storage/test');
    expect(matchRoute(table, 'POST', '/api/v1/storage/{}/test')).toBe('POST /api/v1/storage/{id}/test');
    expect(matchRoute(table, 'GET', '/api/v1/jobs')).toBe('GET /api/v1/jobs/');
    expect(matchRoute(table, 'GET', '/api/v1/storage/3')).toBe('GET /api/v1/storage/{id}');
    expect(matchRoute(table, 'DELETE', '/api/v1/storage/3')).toBeUndefined();
    expect(matchRoute(table, 'GET', '/api/v1/storage/3/extra')).toBe('GET /*');
  });
});
