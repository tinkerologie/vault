import { test, expect, type Locator, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { settleMotion } from './helpers/contrast';

// Dialog actions stay in view on a laptop screen (#883): the shared Modal's
// footer sits outside its scroll body, so long forms never push them out.
const VIEWPORT = { width: 1280, height: 800 };

/** The visible card inside the native dialog. */
const card = (dialog: Locator) => dialog.locator(':scope > div').first();

/** The button is fully inside the viewport and the dialog card, and nothing covers its centre. */
async function expectReachable(page: Page, dialog: Locator, name: string) {
  const button = dialog.getByRole('button', { name, exact: true });
  await expect(button, `${name} is shown`).toBeVisible();
  const box = (await button.boundingBox())!;
  const panel = (await card(dialog).boundingBox())!;
  const label = `${name} at y=${box.y}..${box.y + box.height}, card ends at ${panel.y + panel.height}`;
  expect(box.y, label).toBeGreaterThanOrEqual(0);
  expect(box.x, label).toBeGreaterThanOrEqual(0);
  expect(box.y + box.height, label).toBeLessThanOrEqual(VIEWPORT.height);
  expect(box.x + box.width, label).toBeLessThanOrEqual(VIEWPORT.width);
  expect(box.y, label).toBeGreaterThanOrEqual(panel.y);
  expect(box.y + box.height, label).toBeLessThanOrEqual(panel.y + panel.height);
  expect(box.x, label).toBeGreaterThanOrEqual(panel.x);
  expect(box.x + box.width, label).toBeLessThanOrEqual(panel.x + panel.width);
  const hit = await button.evaluate((el) => {
    const r = el.getBoundingClientRect();
    const top = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
    return !!top && el.contains(top);
  });
  expect(hit, `${name} is not covered or clipped`).toBe(true);
}

async function openNewJob(page: Page) {
  await page.goto('/#/jobs');
  await page.getByRole('button', { name: /new job/i }).click();
  const dialog = page.getByRole('dialog', { name: 'Create Backup Job' });
  await expect(dialog).toBeVisible();
  return dialog;
}

test.describe('sticky Modal footer at 1280x800 (#883)', () => {
  test.use({ viewport: VIEWPORT });

  test.beforeEach(async ({ page }) => {
    await settleMotion(page);
  });

  test('Create Backup Job keeps Cancel and Next in view, and Next still advances', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'steps'));
    const dialog = await openNewJob(page);
    await dialog.getByRole('button', { name: /Containers/i }).first().click();
    await dialog.getByRole('button', { name: /plex/i }).first().click();
    await expectReachable(page, dialog, 'Cancel');
    await expectReachable(page, dialog, 'Next');
    await dialog.getByRole('button', { name: 'Next', exact: true }).click();
    await expect(dialog.getByText('Step 2 of 4')).toBeVisible();
    await expectReachable(page, dialog, 'Back');
    await expectReachable(page, dialog, 'Next');
  });

  test('Step 3 of the job wizard groups its collapsed advanced options above the footer (#886)', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'steps'));
    const dialog = await openNewJob(page);
    await dialog.getByRole('button', { name: /Containers/i }).first().click();
    await dialog.getByRole('button', { name: /plex/i }).first().click();
    const next = dialog.getByRole('button', { name: 'Next', exact: true });
    await next.click();
    await dialog.locator('#storage').selectOption({ label: 'Local Array Backup (local)' });
    await next.click();
    await expect(dialog.getByText('Step 3 of 4')).toBeVisible();
    const groups = ['Retention & verification', 'Workload options', 'Alerts & monitoring', 'Performance & automation'];
    await expect(dialog.getByRole('heading', { level: 4 })).toHaveText(groups);
    const advanced = dialog.locator('section[aria-labelledby]');
    await expect(advanced).toHaveCount(groups.length);
    await expect(advanced.locator('details[open]')).toHaveCount(0);
    // Scrolled to the end, the last section's summary row and its value sit
    // above the footer, and the footer's actions stay reachable.
    const last = advanced.last().locator('summary').last();
    await last.scrollIntoViewIfNeeded();
    await expect(last).toHaveAccessibleDescription('Off');
    const row = (await last.boundingBox())!;
    const footerTop = (await dialog.getByRole('button', { name: 'Next', exact: true }).boundingBox())!.y;
    expect(row.y + row.height, 'last summary row ends above the footer').toBeLessThanOrEqual(footerTop);
    await expectReachable(page, dialog, 'Back');
    await expectReachable(page, dialog, 'Next');
    // Opening a section from the keyboard shows its fields and keeps the footer.
    const retention = dialog.locator('summary', { hasText: 'Retention Policy' });
    await retention.focus();
    await page.keyboard.press('Enter');
    await expect(dialog.locator('#retention_count')).toBeVisible();
    await expectReachable(page, dialog, 'Next');
  });

  test('the full job form keeps Cancel and the save actions in view', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'full'));
    const dialog = await openNewJob(page);
    await expectReachable(page, dialog, 'Cancel');
    await expectReachable(page, dialog, 'Create & Run Now');
    await expectReachable(page, dialog, 'Create Job');
  });

  test('Edit Job keeps Save Changes in view, and it saves', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'full'));
    await page.goto('/#/jobs');
    await page.getByRole('button', { name: /^Edit job:/ }).first().click();
    const dialog = page.getByRole('dialog', { name: 'Edit Job' });
    await expect(dialog).toBeVisible();
    await expectReachable(page, dialog, 'Cancel');
    await expectReachable(page, dialog, 'Save Changes');
    const saved = page.waitForRequest((req) => req.method() === 'PUT' && /\/api\/v1\/jobs\/\d+$/.test(new URL(req.url()).pathname));
    await dialog.getByRole('button', { name: 'Save Changes', exact: true }).click();
    await saved;
  });

  test('Add Storage on the Storage page keeps its actions in view, and submits', async ({ page }) => {
    await setupVaultMockApi(page);
    await page.goto('/#/storage');
    await page.getByRole('button', { name: /add storage/i }).click();
    const dialog = page.getByRole('dialog', { name: 'Add Storage' });
    await expect(dialog).toBeVisible();
    await dialog.getByRole('button', { name: /S3/ }).first().click();
    for (const name of ['Test connection', 'Cancel', 'Add Storage']) await expectReachable(page, dialog, name);
    // The footer sits outside the form: its submit button still submits it.
    await dialog.getByRole('button', { name: /Local/ }).first().click();
    await dialog.locator('#sname').fill('Footer NAS');
    await dialog.getByRole('textbox', { name: 'Path', exact: true }).fill('/mnt/user/footer-backups');
    const created = page.waitForRequest((req) => req.method() === 'POST' && new URL(req.url()).pathname === '/api/v1/storage');
    await dialog.getByRole('button', { name: 'Add Storage', exact: true }).click();
    expect((await created).postDataJSON().name).toBe('Footer NAS');
  });

  test('Add Storage over the job wizard keeps its actions in view', async ({ page }) => {
    await setupVaultMockApi(page, { storage: [] });
    await page.addInitScript(() => localStorage.setItem('vault.jobForm', 'steps'));
    const wizard = await openNewJob(page);
    await wizard.getByRole('button', { name: /Containers/i }).first().click();
    await wizard.getByRole('button', { name: /plex/i }).first().click();
    await wizard.getByRole('button', { name: 'Next', exact: true }).click();
    await wizard.getByRole('button', { name: 'Add storage' }).click();
    const dialog = page.getByRole('dialog', { name: 'Add Storage' });
    await expect(dialog).toBeVisible();
    for (const name of ['Test connection', 'Cancel', 'Add Storage']) await expectReachable(page, dialog, name);
  });
});

// The active tab's indicator never touches its label (#883).
test.describe('mobile bottom navigation at 390x844 (#883)', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true });

  const ROUTES = [
    { hash: '#/', label: 'Home' },
    { hash: '#/jobs', label: 'Jobs' },
    { hash: '#/history', label: 'History' },
    { hash: '#/restore', label: 'Restore' },
    { hash: '#/settings', label: 'More' },
  ];

  for (const { hash, label } of ROUTES) {
    test(`the ${label} indicator does not overlap its label`, async ({ page }) => {
      await settleMotion(page);
      await setupVaultMockApi(page);
      await page.goto(`/${hash}`);
      const nav = page.getByRole('navigation', { name: 'Mobile navigation' });
      const active = nav.locator('[aria-current="page"]');
      await expect(active).toHaveCount(1);
      await expect(active).toContainText(label);
      const indicator = active.locator('[data-nav-indicator]');
      await expect(indicator).toHaveCount(1);
      const dot = (await indicator.boundingBox())!;
      const text = (await active.getByText(label, { exact: true }).boundingBox())!;
      const overlaps = dot.x < text.x + text.width && text.x < dot.x + dot.width && dot.y < text.y + text.height && text.y < dot.y + dot.height;
      expect(overlaps, `indicator ${JSON.stringify(dot)} vs label ${JSON.stringify(text)}`).toBe(false);
      const item = (await active.boundingBox())!;
      expect(dot.y, 'indicator stays inside its tab').toBeGreaterThanOrEqual(item.y);
      expect(dot.y + dot.height).toBeLessThanOrEqual(item.y + item.height);
    });
  }
});
