// The Playwright mock API must serve the daemon's response shapes (#890).
// tests/contracts/daemon-shapes.json is generated from the real Go handlers by
// TestDaemonShapeContract; this spec checks the mock's defaults against it.
import { test, expect, type Page } from "@playwright/test";
import {
  setupVaultMockApi,
  mockActivityEntry,
  mockRunDetails,
  mockRunLogEntries,
  mockDrillTarget,
  mockRecoveryDrillItem,
} from "./mocks/vault-api";
import {
  diffSkeleton,
  diffValue,
  shapeSkeleton,
  type Skeleton,
} from "./helpers/shape-contract";
import {
  createMockLogs,
  serveRunLogsBatch,
  MAX_RUN_LOG_BATCH_IDS,
  MAX_RUN_LOG_BATCH_LINES,
} from "./mocks/logs";
import contractJson from "./contracts/daemon-shapes.json";

interface Contract {
  limits: Record<string, number>;
  map_paths: Record<string, Record<string, boolean>>;
  optional_paths: Record<string, string[]>;
  shapes: Record<string, Skeleton>;
}

const contract = contractJson as unknown as Contract;

async function call(page: Page, method: string, url: string): Promise<unknown> {
  return page.evaluate(
    async ([m, u]) => {
      const res = await fetch(u, { method: m });
      if (!res.ok) throw new Error(`${m} ${u}: ${res.status}`);
      return res.json();
    },
    [method, url],
  );
}

async function status(page: Page, url: string): Promise<number> {
  return page.evaluate(async (u) => (await fetch(u)).status, url);
}

function diff(name: string, body: unknown): string[] {
  return diffSkeleton(
    contract.shapes[name],
    shapeSkeleton(body, "", contract.map_paths[name] ?? {}),
    "$",
    contract.optional_paths[name] ?? [],
  );
}

type ActivityRow = {
  id: number;
  level: string;
  category: string;
  created_at: string;
  details: string;
  run_gone?: boolean;
};
type RunLogs = {
  run_id: number;
  entries: { id: number; message: string }[];
  last_id: number;
};
type BatchRunLogs = {
  runs: Record<
    string,
    { entries: { id: number; message: string }[]; last_id: number }
  >;
};

// Every row of the shared mock's Logs fixture against the contract: the
// skeleton keeps only an array's first element, so check rows one by one.
function diffActivity(rows: ActivityRow[]): string[] {
  return rows.flatMap((row) => {
    const out = diff("activity_list", [row]).map((d) => `row ${row.id}: ${d}`);
    const details = row.details
      ? (JSON.parse(row.details) as Record<string, unknown>)
      : null;
    if (details?.run_log)
      out.push(
        ...diff("activity_run_details", details).map(
          (d) => `row ${row.id} details: ${d}`,
        ),
      );
    return out;
  });
}

test.describe("mock API matches the daemon shape contract", () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto("/#/");
  });

  test("contract covers every checked endpoint", () => {
    expect(Object.keys(contract.shapes).sort()).toEqual([
      "activity_count",
      "activity_list",
      "activity_run_details",
      "capacity_check",
      "discovery_containers",
      "drill_target",
      "drill_target_candidates",
      "health_summary",
      "history_trend",
      "history_trend_duration",
      "history_trend_runs",
      "recovery_drills",
      "restore_item_latest",
      "run_logs",
      "run_logs_batch",
      "storage_capacity",
      "storage_detect_dedup",
    ]);
  });

  test("mock batch limits match the daemon's (#915)", () => {
    expect(MAX_RUN_LOG_BATCH_IDS).toBe(contract.limits.run_logs_batch_max_ids);
    expect(MAX_RUN_LOG_BATCH_LINES).toBe(
      contract.limits.run_logs_batch_max_lines,
    );
  });

  test("mock batch names the runs past its line cap in remaining_ids (#915)", () => {
    const line = (id: number, runId: number) => ({
      id,
      run_id: runId,
      ts: "2026-12-19T00:00:00Z",
      level: "info",
      message: `line ${id}`,
      data: "",
    });
    const logs = createMockLogs({
      activity: [],
      runLogs: {
        1: [line(1, 1), line(2, 1)],
        2: [line(3, 2), line(4, 2)],
        3: [line(5, 3)],
      },
    });
    const res = serveRunLogsBatch(
      logs,
      new URLSearchParams("ids=3,2,1,9&tail=true&limit=2"),
      3,
    );
    const body = res.json as BatchRunLogs & { remaining_ids: number[] };
    expect(Object.keys(body.runs)).toEqual(["1"]);
    expect(body.remaining_ids).toEqual([2, 3]);
  });

  test("mock batch applies the daemon's default limit of 500 before its line cap", () => {
    const lines = (runId: number) =>
      Array.from({ length: 300 }, (_, i) => ({
        id: runId * 1000 + i,
        run_id: runId,
        ts: "2026-12-19T00:00:00Z",
        level: "info",
        message: `line ${i}`,
        data: "",
      }));
    const logs = createMockLogs({
      activity: [],
      runLogs: { 1: lines(1), 2: lines(2) },
    });
    const res = serveRunLogsBatch(
      logs,
      new URLSearchParams("ids=1,2&tail=true"),
      400,
    );
    const body = res.json as BatchRunLogs & { remaining_ids: number[] };
    expect(Object.keys(body.runs)).toEqual(["1"]);
    expect(body.remaining_ids).toEqual([2]);
  });

  test("GET /history/trend (size)", async ({ page }) => {
    expect(
      diff(
        "history_trend",
        await call(page, "GET", "/api/v1/history/trend?period=30d&metric=size"),
      ),
    ).toEqual([]);
  });

  test("GET /history/trend (duration)", async ({ page }) => {
    expect(
      diff(
        "history_trend_duration",
        await call(
          page,
          "GET",
          "/api/v1/history/trend?period=7d&metric=duration",
        ),
      ),
    ).toEqual([]);
  });

  test("GET /history/trend (runs)", async ({ page }) => {
    expect(
      diff(
        "history_trend_runs",
        await call(page, "GET", "/api/v1/history/trend?period=5w&metric=runs"),
      ),
    ).toEqual([]);
  });

  test("GET /storage capacity", async ({ page }) => {
    const list = (await call(page, "GET", "/api/v1/storage")) as {
      name: string;
      capacity: unknown;
    }[];
    expect(list.length).toBeGreaterThan(0);
    for (const dest of list) {
      if (dest.capacity === null) continue;
      expect(diff("storage_capacity", dest.capacity), dest.name).toEqual([]);
    }
  });

  test("POST /storage/{id}/capacity-check", async ({ page }) => {
    const body = (await call(
      page,
      "POST",
      "/api/v1/storage/1/capacity-check",
    )) as { capacity: unknown };
    expect(diff("capacity_check", body)).toEqual([]);
  });

  test("POST /storage/detect-dedup", async ({ page }) => {
    expect(
      diff(
        "storage_detect_dedup",
        await call(page, "POST", "/api/v1/storage/detect-dedup"),
      ),
    ).toEqual([]);
  });

  // Restore Drills card with a Drill Target and an item drilled into it (#856).
  test("GET /recovery/drills", async ({ page }) => {
    await page.unrouteAll();
    await setupVaultMockApi(page, {
      drillTargets: [mockDrillTarget()],
      recoveryDrillItems: [mockRecoveryDrillItem()],
    });
    expect(
      diff("recovery_drills", await call(page, "GET", "/api/v1/recovery/drills")),
    ).toEqual([]);
  });

  test("GET /recovery/drill-targets/candidates", async ({ page }) => {
    const body = (await call(
      page,
      "GET",
      "/api/v1/recovery/drill-targets/candidates",
    )) as { candidates: unknown[] };
    expect(body.candidates.length).toBeGreaterThan(0);
    expect(diff("drill_target_candidates", body)).toEqual([]);
  });

  test("POST /recovery/drill-targets", async ({ page }) => {
    const body = await page.evaluate(async () => {
      const res = await fetch("/api/v1/recovery/drill-targets", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ container_name: "postgres", db_kind: "postgres", confirm: true }),
      });
      return { status: res.status, json: await res.json() };
    });
    expect(body.status).toBe(201);
    expect(diff("drill_target", body.json)).toEqual([]);
  });

  // Every discovered container, not only the first (#963).
  test("GET /containers", async ({ page }) => {
    expect(
      diffValue(
        contract.shapes.discovery_containers,
        await call(page, "GET", "/api/v1/containers"),
        contract.map_paths.discovery_containers,
        contract.optional_paths.discovery_containers,
      ),
    ).toEqual([]);
  });

  // Restore wizard step 1 reads each job item's newest Restore Point (#927).
  test("GET /jobs?details=true&history=true latest_restore_point", async ({
    page,
  }) => {
    const items = (
      (await call(page, "GET", "/api/v1/jobs?details=true&history=true")) as {
        items: { item_name: string; latest_restore_point?: unknown }[];
      }[]
    ).flatMap((j) => j.items);
    expect(items.length).toBeGreaterThan(0);
    for (const item of items) {
      expect(item.latest_restore_point, item.item_name).toBeDefined();
      expect(
        diff("restore_item_latest", item.latest_restore_point),
        item.item_name,
      ).toEqual([]);
    }
  });

  // has_icon is the only way the UI knows to ask for an icon (#939): the mock
  // serves one exactly for the discovery and job items that report one.
  test("GET /icons serves exactly the items reported with has_icon", async ({
    page,
  }) => {
    type Flagged = {
      name?: string;
      item_name?: string;
      item_type?: string;
      type?: string;
      has_icon?: boolean;
    };
    const containers = (
      (await call(page, "GET", "/api/v1/containers")) as { items: Flagged[] }
    ).items;
    const vms = (
      (await call(page, "GET", "/api/v1/vms")) as { items: Flagged[] }
    ).items;
    const jobItems = (
      (await call(page, "GET", "/api/v1/jobs?details=true&history=true")) as {
        items: Flagged[];
      }[]
    ).flatMap((j) => j.items);
    const all = [...containers, ...vms, ...jobItems].map((i) => ({
      type: i.type ?? i.item_type,
      name: i.name ?? i.item_name,
      has: i.has_icon,
    }));
    expect(all.every((i) => typeof i.has === "boolean")).toBe(true);
    for (const item of all) {
      expect(
        await status(
          page,
          `/api/v1/icons/${item.type}/${encodeURIComponent(item.name!)}`,
        ),
        `${item.type}:${item.name}`,
      ).toBe(item.has ? 200 : 404);
    }
  });

  test("GET /health/summary", async ({ page }) => {
    expect(
      diff("health_summary", await call(page, "GET", "/api/v1/health/summary")),
    ).toEqual([]);
  });

  test("GET /activity", async ({ page }) => {
    const rows = (await call(
      page,
      "GET",
      "/api/v1/activity?limit=30",
    )) as ActivityRow[];
    expect(diff("activity_list", rows)).toEqual([]);
    expect(diffActivity(rows)).toEqual([]);
    // The daemon's levels, including the legacy "warning" the replication sync writes.
    expect([...new Set(rows.map((r) => r.level))].sort()).toEqual([
      "error",
      "info",
      "warn",
      "warning",
    ]);
    expect(rows.some((r) => r.run_gone === true)).toBe(true);
    expect(
      rows.filter(
        (r) => r.details && JSON.parse(r.details).run_log && !r.run_gone,
      ).length,
    ).toBeGreaterThan(0);
  });

  test("GET /activity/count", async ({ page }) => {
    expect(
      diff("activity_count", await call(page, "GET", "/api/v1/activity/count")),
    ).toEqual([]);
  });

  test("GET /runs/{id}/logs for every finished run in the fixture", async ({
    page,
  }) => {
    const rows = (await call(
      page,
      "GET",
      "/api/v1/activity?limit=1000",
    )) as ActivityRow[];
    const runIds = rows
      .filter((r) => !r.run_gone && r.details && JSON.parse(r.details).run_log)
      .map((r) => JSON.parse(r.details).run_id as number);
    expect(runIds.length).toBeGreaterThan(0);
    for (const runId of runIds) {
      const body = (await call(
        page,
        "GET",
        `/api/v1/runs/${runId}/logs?after=0&limit=1000&tail=true`,
      )) as RunLogs;
      expect(diff("run_logs", body), `run ${runId}`).toEqual([]);
      expect(body.entries.length, `run ${runId}`).toBeGreaterThan(0);
    }
  });

  test("GET /runs/logs batches every finished run in the fixture (#915)", async ({
    page,
  }) => {
    const rows = (await call(
      page,
      "GET",
      "/api/v1/activity?limit=1000",
    )) as ActivityRow[];
    const runIds = rows
      .filter((r) => !r.run_gone && r.details && JSON.parse(r.details).run_log)
      .map((r) => JSON.parse(r.details).run_id as number);
    const body = (await call(
      page,
      "GET",
      `/api/v1/runs/logs?ids=${runIds.join(",")}&tail=true&limit=1000`,
    )) as BatchRunLogs;
    expect(diff("run_logs_batch", body)).toEqual([]);
    expect(Object.keys(body.runs).map(Number).sort()).toEqual(
      [...new Set(runIds)].sort(),
    );
  });

  test("the large history serves the same shapes", async ({ page }) => {
    await setupVaultMockApi(page, {
      activityHistory: { runs: 3, linesPerRun: 5 },
    });
    const rows = (await call(
      page,
      "GET",
      "/api/v1/activity?limit=1000",
    )) as ActivityRow[];
    expect(diffActivity(rows)).toEqual([]);
    const runId = JSON.parse(rows[0].details).run_id as number;
    expect(
      diff(
        "run_logs",
        await call(
          page,
          "GET",
          `/api/v1/runs/${runId}/logs?tail=true&limit=1000`,
        ),
      ),
    ).toEqual([]);
  });
});

test.describe("mock Logs endpoints behave like the daemon", () => {
  // Ten rows, ids 1..10 oldest first; even ids are health, odd ids backup.
  const ROWS = Array.from({ length: 10 }, (_, i) =>
    mockActivityEntry({
      id: i + 1,
      level: "info",
      category: i % 2 ? "health" : "backup",
      message: `Row ${i + 1}`,
      created_at: new Date(Date.UTC(2026, 9, 1, 12, 0, i)).toISOString(),
      details:
        i === 9
          ? mockRunDetails({ run_id: 5, job_id: 1, job_name: "Nightly" })
          : null,
    }),
  );
  const LINES = mockRunLogEntries(
    5,
    1,
    "2026-10-01T12:00:00Z",
    Array.from({ length: 12 }, (_, i) => ({ message: `Line ${i + 1}` })),
  );

  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page, {
      activity: [...ROWS].reverse(),
      runLogs: { 5: LINES },
    });
    await page.goto("/#/");
  });

  const ids = async (page: Page, query: string) =>
    (
      (await call(page, "GET", `/api/v1/activity${query}`)) as ActivityRow[]
    ).map((r) => r.id);

  test("GET /activity pages newest first with limit, before_id and category", async ({
    page,
  }) => {
    expect(await ids(page, "")).toEqual([10, 9, 8, 7, 6, 5, 4, 3, 2, 1]);
    expect(await ids(page, "?limit=3")).toEqual([10, 9, 8]);
    expect(await ids(page, "?limit=3&before_id=8")).toEqual([7, 6, 5]);
    expect(await ids(page, "?category=health")).toEqual([10, 8, 6, 4, 2]);
    expect(await ids(page, "?limit=2&category=backup&before_id=7")).toEqual([
      5, 3,
    ]);
    expect(await ids(page, "?limit=5000")).toHaveLength(10);
    expect(await status(page, "/api/v1/activity?limit=0")).toBe(400);
    expect(await status(page, "/api/v1/activity?before_id=x")).toBe(400);
    expect(await call(page, "GET", "/api/v1/activity/count")).toEqual({
      count: 10,
    });
  });

  test("DELETE /activity empties the log", async ({ page }) => {
    expect(await status(page, "/api/v1/activity")).toBe(200);
    await page.evaluate(() => fetch("/api/v1/activity", { method: "DELETE" }));
    expect(await ids(page, "")).toEqual([]);
    expect(await call(page, "GET", "/api/v1/activity/count")).toEqual({
      count: 0,
    });
  });

  test("GET /runs/{id}/logs honours tail, limit and after, and 404s unknown runs", async ({
    page,
  }) => {
    const messages = async (query: string) => {
      const body = (await call(
        page,
        "GET",
        `/api/v1/runs/5/logs${query}`,
      )) as RunLogs;
      expect(body.run_id).toBe(5);
      expect(body.last_id).toBe(
        body.entries.length ? body.entries[body.entries.length - 1].id : 0,
      );
      return body.entries.map((e) => e.message);
    };
    expect(await messages("")).toHaveLength(12);
    expect(await messages("?limit=3")).toEqual(["Line 1", "Line 2", "Line 3"]);
    expect(await messages("?tail=true&limit=3")).toEqual([
      "Line 10",
      "Line 11",
      "Line 12",
    ]);
    expect(await messages("?after=10")).toEqual(["Line 11", "Line 12"]);
    expect(await messages("?after=12")).toEqual([]);
    expect(await status(page, "/api/v1/runs/6/logs?tail=true")).toBe(404);
    expect(await status(page, "/api/v1/runs/5/logs?limit=0")).toBe(400);
    expect(await status(page, "/api/v1/runs/5/logs?after=-1")).toBe(400);
  });

  test("GET /runs/logs returns each run's tail, drops unknown runs and 400s bad ids (#915)", async ({
    page,
  }) => {
    const body = (await call(
      page,
      "GET",
      "/api/v1/runs/logs?ids=5,6,5&tail=true&limit=3",
    )) as BatchRunLogs;
    expect(Object.keys(body.runs)).toEqual(["5"]);
    expect(body.runs["5"].entries.map((e) => e.message)).toEqual([
      "Line 10",
      "Line 11",
      "Line 12",
    ]);
    expect(body.runs["5"].last_id).toBe(body.runs["5"].entries[2].id);
    const tooMany = Array.from({ length: 201 }, (_, i) => i + 1).join(",");
    for (const query of [
      "",
      "?ids=",
      "?ids=5,abc",
      "?ids=0",
      "?ids=-1",
      `?ids=${tooMany}`,
      "?ids=5&limit=0",
      "?ids=5&tail=false",
    ]) {
      expect(await status(page, `/api/v1/runs/logs${query}`), query).toBe(400);
    }
  });

  test("a run in the history fixtures without log lines has an empty log", async ({
    page,
  }) => {
    expect(await call(page, "GET", "/api/v1/runs/901/logs?tail=true")).toEqual({
      run_id: 901,
      entries: [],
      last_id: 0,
    });
  });

  test("the large history is the size of a busy server, built on demand", async ({
    page,
  }) => {
    await setupVaultMockApi(page, {
      activityHistory: { runs: 250, linesPerRun: 120 },
    });
    const count = (
      (await call(page, "GET", "/api/v1/activity/count")) as { count: number }
    ).count;
    expect(count).toBeGreaterThanOrEqual(2000);
    const newest = (await call(
      page,
      "GET",
      "/api/v1/activity?limit=1000",
    )) as ActivityRow[];
    expect(newest).toHaveLength(1000);
    const all = [...newest];
    for (let page_ = all; page_.length === 1000;) {
      page_ = (await call(
        page,
        "GET",
        `/api/v1/activity?limit=1000&before_id=${all[all.length - 1].id}`,
      )) as ActivityRow[];
      if (page_.length) expect(page_[0].id).toBe(all[all.length - 1].id - 1);
      all.push(...page_);
    }
    expect(all).toHaveLength(count);
    const runIds = new Set(
      all
        .filter((r) => r.details && JSON.parse(r.details).run_log)
        .map((r) => JSON.parse(r.details).run_id as number),
    );
    expect(runIds.size).toBe(250);
    const tail = (await call(
      page,
      "GET",
      `/api/v1/runs/${[...runIds][0]}/logs?tail=true&limit=1000`,
    )) as RunLogs;
    expect(tail.entries).toHaveLength(120);
    expect(tail.entries[119].message).toMatch(/^Backup (completed|failed): /);
  });
});

test.describe("Logs page on the shared mock", () => {
  test("every row has a time and finished runs expand their log lines", async ({
    page,
  }) => {
    await setupVaultMockApi(page);
    await page.goto("/#/logs");
    const box = page.getByRole("region", { name: "Log console" });
    await expect(
      box.getByText("Uploading tar archive to destination"),
    ).toBeVisible();
    await expect(
      box.getByText("libvirt domain suspended during snapshot"),
    ).toBeVisible();
    await expect(box.locator("[data-end-marker]")).toBeAttached();
    const rows = box.locator("[data-entry-id]");
    expect(await rows.count()).toBeGreaterThan(8);
    expect(await box.locator('[data-entry-id^="rl-"]').count()).toBeGreaterThan(
      0,
    );
    for (const text of await rows.allInnerTexts()) {
      expect(text).toMatch(/\b\d{2}:\d{2}:\d{2}\b/);
      expect(text).not.toContain("--:--:--");
    }
  });
});

test.describe("shape contract comparison", () => {
  test("flags the pre-#890 drifted mock shapes", () => {
    expect(
      diff("history_trend", { points: [{ date: "2026-10-01", value: 1 }] }),
    ).toEqual(
      expect.arrayContaining([
        "$.bucket: missing from mock",
        "$.points[].start: missing from mock",
        "$.points[].date: not sent by the daemon",
      ]),
    );
    expect(
      diff("storage_capacity", { free_bytes: 1, total_bytes: 2 }),
    ).toContain("$.used_bytes: missing from mock");
    expect(diff("health_summary", { uptime: 1 })).toEqual(
      expect.arrayContaining([
        "$.protected_items: missing from mock",
        "$.uptime: not sent by the daemon",
      ]),
    );
  });

  test("flags the pre-#914 drifted Logs shapes", () => {
    expect(
      diff("activity_list", [
        {
          id: 1,
          timestamp: "2026-10-06T12:00:00Z",
          level: "info",
          category: "backup",
          message: "m",
          details: "duration=15m",
        },
      ]),
    ).toEqual(
      expect.arrayContaining([
        "$[].created_at: missing from mock",
        "$[].timestamp: not sent by the daemon",
      ]),
    );
    expect(
      diff("run_logs", { lines: ["[INFO] Job started"], total: 1 }),
    ).toEqual(
      expect.arrayContaining([
        "$.entries: missing from mock",
        "$.lines: not sent by the daemon",
      ]),
    );
    // run_gone is omitempty on the daemon, so a row without it still matches.
    expect(
      diff("activity_list", [
        {
          id: 1,
          level: "info",
          category: "backup",
          message: "m",
          details: "",
          created_at: "x",
        },
      ]),
    ).toEqual([]);
    expect(
      diffSkeleton({ a: "string", b: "number" }, { b: "number" }, "$", ["a"]),
    ).toEqual([]);
  });

  test("flags type changes and tolerates nulls and empty lists", () => {
    expect(diffSkeleton({ a: "number" }, { a: "string" })).toEqual([
      "$.a: daemon number, mock string",
    ]);
    expect(diffSkeleton({ a: ["string"] }, { a: "string" })).toEqual([
      "$.a: daemon array, mock string",
    ]);
    expect(diffSkeleton({ a: { b: "number" } }, { a: "number" })).toEqual([
      "$.a: daemon object, mock number",
    ]);
    expect(
      diffSkeleton({ a: "null", b: [] }, { a: "string", b: ["number"] }),
    ).toEqual([]);
    expect(shapeSkeleton({ m: { x: 1, y: 2 } }, "", { m: true })).toEqual({
      m: { "*": "number" },
    });
    expect(shapeSkeleton({ m: {} }, "", { m: true })).toEqual({ m: {} });
  });
});
