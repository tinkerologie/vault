// Item icons (#939): the UI requests an icon only for items the daemon reports
// with has_icon, so an item without one costs no request and logs no 404.
import { test, expect, type Page, type Response } from "@playwright/test";
import { setupVaultMockApi } from "./mocks/vault-api";

function watchIcons(page: Page) {
  const responses: Response[] = [];
  page.on("response", (res) => {
    if (res.url().includes("/api/v1/icons/")) responses.push(res);
  });
  return { responses };
}

const failed = (responses: Response[]) =>
  responses
    .filter((r) => r.status() >= 400)
    .map((r) => `${r.status()} ${r.url()}`);
const requested = (responses: Response[]) =>
  responses.map((r) => new URL(r.url()).pathname).sort();

test.describe("item icons (#939)", () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test("the Dashboard asks for no icon for items without one", async ({
    page,
  }) => {
    const { responses } = watchIcons(page);
    await page.goto("/#/");
    // The default mock's unprotected rows (postgres, ubuntu-vm) have no icon.
    const rows = page.locator("[data-protection-state]");
    await expect(
      rows.filter({ hasText: "postgres" }).locator("svg").first(),
    ).toBeVisible();
    await expect(
      rows.filter({ hasText: "ubuntu-vm" }).locator("svg").first(),
    ).toBeVisible();
    await page.waitForLoadState("networkidle");
    expect(requested(responses)).toEqual([]);
    await expect(rows.locator("img")).toHaveCount(0);
  });

  test("the Dashboard shows the icon of an item reported with one", async ({
    page,
  }) => {
    const { responses } = watchIcons(page);
    await page.route("**/api/v1/containers", (route) =>
      route.fulfill({
        json: {
          available: true,
          items: [
            {
              name: "postgres",
              type: "container",
              settings: {
                id: "c0ffee0003",
                image: "postgres:15",
                state: "running",
              },
              has_icon: true,
            },
          ],
        },
      }),
    );
    await page.route("**/api/v1/icons/container/postgres", (route) =>
      route.fulfill({
        contentType: "image/png",
        body: Buffer.from(
          "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=",
          "base64",
        ),
      }),
    );
    await page.goto("/#/");
    await expect(
      page
        .locator("[data-protection-state]")
        .filter({ hasText: "postgres" })
        .locator("img"),
    ).toHaveCount(1);
    // The <img> renders before its response arrives, so wait for the response.
    await expect
      .poll(() => requested(responses))
      .toEqual(["/api/v1/icons/container/postgres"]);
    expect(failed(responses)).toEqual([]);
  });

  test("the restore wizard requests only icons that exist", async ({
    page,
  }) => {
    const { responses } = watchIcons(page);
    await page.goto("/#/restore");
    await expect(
      page.getByRole("button", { name: /nextcloud/i }),
    ).toBeVisible();
    await expect
      .poll(() => requested(responses))
      .toEqual([
        "/api/v1/icons/container/plex",
        "/api/v1/icons/vm/home-assistant",
      ]);
    await expect(
      page.getByRole("button", { name: /plex/i }).locator("img"),
    ).toHaveCount(1);
    await expect(
      page.getByRole("button", { name: /nextcloud/i }).locator("img"),
    ).toHaveCount(0);
    expect(failed(responses)).toEqual([]);
  });
});
