// The Playwright mock API must answer every request the Web UI reads with the
// daemon's status and JSON shape (#963). tests/contracts/daemon-endpoints.json
// is generated through the real router by TestDaemonEndpointContract
// (internal/api/contract_endpoints_test.go); this spec replays each recorded
// request against the mock's defaults.
import { test, expect } from '@playwright/test';
import {
  setupVaultMockApi, mockDrillRun, mockMountSession, mockReplicationSource, type VaultMockOptions,
} from './mocks/vault-api';
import { diffValue, type Skeleton } from './helpers/shape-contract';
import { callId, matchRoute, scanFrontendCalls } from './helpers/route-contract';
import endpointsJson from './contracts/daemon-endpoints.json';
import routesJson from './contracts/daemon-routes.json';

interface Endpoint {
  url: string;
  status: number;
  shape: Skeleton | 'empty';
  body?: unknown;
  map_paths?: Record<string, boolean>;
  optional_paths?: string[];
}

const endpoints = (endpointsJson as unknown as { endpoints: Record<string, Endpoint> }).endpoints;
const routes = (routesJson as { routes: string[] }).routes;

/**
 * GET routes the Web UI reads whose shapes tests/contracts/daemon-shapes.json
 * (#890) pins instead, with the spec that checks them.
 */
const PINNED_BY_DAEMON_SHAPES: Record<string, string> = {
  'GET /api/v1/activity/': 'activity_list (tests/mock-contract.spec.ts)',
  'GET /api/v1/activity/count': 'activity_count (tests/mock-contract.spec.ts)',
  'GET /api/v1/containers': 'discovery_containers (tests/mock-contract.spec.ts)',
  'GET /api/v1/health/summary': 'health_summary (tests/mock-contract.spec.ts)',
  'GET /api/v1/history/trend': 'history_trend (tests/mock-contract.spec.ts)',
  'GET /api/v1/runs/logs': 'run_logs_batch (tests/mock-contract.spec.ts)',
  'GET /api/v1/runs/{runId}/logs': 'run_logs (tests/mock-contract.spec.ts)',
};

/** GET routes the Web UI calls whose responses carry no JSON shape to pin. */
const NOT_JSON: Record<string, string> = {
  'GET /api/v1/icons/{type}/{name}': 'an image; tests/mock-contract.spec.ts checks the mock serves exactly the icons has_icon reports',
  'GET /api/v1/settings/diagnostics': 'a ZIP download',
  'GET /api/v1/settings/server-key': 'the raw vault.key file',
  'GET /api/v1/storage/{id}/files': 'a file download',
  'GET /api/v1/ws': 'the WebSocket upgrade',
};

/**
 * GET routes the Web UI calls that the contract cannot generate without a
 * host, with the reason. Each still has to be a daemon route the mock serves
 * (tests/route-contract.spec.ts).
 */
const NOT_GENERATED: Record<string, string> = {
  'GET /api/v1/release/latest': 'fetched from GitHub by the daemon; unit tests make no network calls',
  'GET /api/v1/containers/{name}/mounts': 'inspects a running Docker container',
  'GET /api/v1/jobs/{id}/restore-points/{rpid}/contents': 'reads an archive index from storage',
  'GET /api/v1/migrations/appdata/sessions/{id}': 'needs a discovered Appdata Backup source',
  'GET /api/v1/migrations/appdata/sessions/{id}/artifacts/{artifactId}/contents': 'needs a discovered Appdata Backup source',
  'GET /api/v1/settings/api-key/key': 'returns the API key itself; never recorded',
  'GET /api/v1/settings/encryption/passphrase': 'returns the passphrase itself; never recorded',
};

/**
 * Requests the mock's defaults can't answer as recorded: the fixture to set
 * up first, or the mock's own id for the recorded one.
 */
const MOCK_SETUP: Record<string, { options?: VaultMockOptions; url?: string }> = {
  'GET /api/v1/jobs/{id}/drills/{drid}': { options: { drills: [mockDrillRun()] } },
  'GET /api/v1/mounts/{id}': { options: { mounts: [mockMountSession()] } },
  'GET /api/v1/replication/{id}': { options: { replicationSources: [mockReplicationSource()] } },
  'GET /api/v1/restore-requests': { options: { restoreRequestFixtures: true } },
  'GET /api/v1/restore-requests/{id}': { options: { restoreRequestFixtures: true }, url: '/api/v1/restore-requests/review-replace' },
  // The default history fixture's runs are 901 to 903.
  'GET /api/v1/runs/{runId}': { url: '/api/v1/runs/901' },
};

test.describe('the contract covers every response the Web UI reads', () => {
  test('every GET the Web UI calls is pinned or exempted with a reason', () => {
    const reads = new Set(
      scanFrontendCalls('web/src')
        .filter((c) => c.method === 'GET' && c.path)
        .map((c) => matchRoute(routes, c.method, c.path) ?? callId(c)),
    );
    const recorded = new Set(Object.keys(endpoints).map((name) => name.replace(/ \[.*\]$/, '')));
    const uncovered = [...reads].filter((r) => !recorded.has(r) && !PINNED_BY_DAEMON_SHAPES[r] && !NOT_JSON[r] && !NOT_GENERATED[r]);
    expect(uncovered).toEqual([]);
    // An exemption for a route the contract now records, or the Web UI no longer reads, is stale.
    for (const r of [...Object.keys(PINNED_BY_DAEMON_SHAPES), ...Object.keys(NOT_JSON), ...Object.keys(NOT_GENERATED)]) {
      expect(reads.has(r), `${r} is exempted but the Web UI does not read it`).toBe(true);
      expect(recorded.has(r), `${r} is exempted but the contract records it`).toBe(false);
    }
  });

  test('every recorded request is a daemon route', () => {
    for (const name of Object.keys(endpoints)) {
      expect(routes, name).toContain(name.replace(/ \[.*\]$/, ''));
    }
  });
});

test.describe('the mock answers like the daemon', () => {
  for (const [name, ep] of Object.entries(endpoints)) {
    test(name, async ({ page }) => {
      const setup = MOCK_SETUP[name] ?? {};
      await setupVaultMockApi(page, setup.options);
      await page.goto('/#/');
      const method = name.split(' ')[0];
      const res = await page.evaluate(async ([m, u, b]) => {
        const r = await fetch(u, b === undefined ? { method: m } : {
          method: m, headers: { 'Content-Type': 'application/json' }, body: b,
        });
        const text = await r.text();
        return { status: r.status, text };
      }, [method, setup.url ?? ep.url, ep.body === undefined ? undefined : JSON.stringify(ep.body)] as const);
      expect(res.status, `${name}: ${res.text.slice(0, 200)}`).toBe(ep.status);
      if (ep.shape === 'empty') {
        expect(res.text).toBe('');
        return;
      }
      const body = JSON.parse(res.text) as unknown;
      // Every element of every list, not only the first.
      expect(diffValue(ep.shape, body, ep.map_paths ?? {}, ep.optional_paths ?? [])).toEqual([]);
    });
  }
});

test.describe('diffValue', () => {
  test('checks every element of a list, not only the first', () => {
    const daemon: Skeleton = [{ id: 'number', name: 'string' }];
    expect(diffValue(daemon, [{ id: 1, name: 'a' }, { id: 2, name: 'b', alias: 'x' }])).toEqual([
      '$[].alias: not sent by the daemon',
    ]);
    expect(diffValue(daemon, [{ id: 1, name: 'a' }, { id: '2', name: 'b' }])).toEqual(['$[].id: daemon number, mock string']);
  });

  test('honours omitempty fields, data-keyed maps, nulls and empty lists', () => {
    const daemon: Skeleton = { a: 'string', opt: 'number', m: { '*': 'number' }, n: 'null', e: [] };
    expect(diffValue(daemon, { a: 'x', m: { k1: 1, k2: 2 }, n: 'set', e: [{ any: 1 }] }, { m: true }, ['opt'])).toEqual([]);
    expect(diffValue(daemon, { a: 'x', m: { k1: 'bad' }, n: null, e: [] }, { m: true }, [])).toEqual([
      '$.opt: missing from mock',
      '$.m.*: daemon number, mock string',
    ]);
    expect(diffValue({ a: { b: 'string' } }, { a: 'flat' })).toEqual(['$.a: daemon object, mock string']);
    expect(diffValue({ a: ['string'] }, { a: 'flat' })).toEqual(['$.a: daemon array, mock string']);
  });
});
