import { test, expect, type Locator, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// The job editor stays on screen (#948): its panel fits the viewport, and its
// title and step tabs stay visible on every step and after switching back.

const VIEWPORTS = [
  { width: 1440, height: 800 },
  { width: 1280, height: 720 },
  { width: 390, height: 700 },
];

async function expectFits(page: Page, dialog: Locator, tabs: Locator[]) {
  const viewport = page.viewportSize()!;
  await expect.poll(async () => {
    const box = await dialog.locator('> div').boundingBox();
    return box !== null && box.y >= 0 && box.y + box.height <= viewport.height + 0.5;
  }).toBe(true);
  for (const target of [
    dialog.getByRole('heading', { name: 'Edit Job', level: 2 }),
    dialog.getByRole('button', { name: 'Close' }),
    ...tabs,
  ]) {
    const box = await target.boundingBox();
    expect(box).not.toBeNull();
    expect(box!.y).toBeGreaterThanOrEqual(0);
    expect(box!.y + box!.height).toBeLessThanOrEqual(viewport.height);
  }
}

async function openEdit(page: Page, viewport: { width: number; height: number }, mode: 'full' | 'steps') {
  await page.setViewportSize(viewport);
  await setupVaultMockApi(page);
  await page.addInitScript((m) => localStorage.setItem('vault.jobForm', m), mode);
  await page.goto('/#/jobs');
  await page.getByRole('button', { name: /^Edit job:/ }).first().click();
  const dialog = page.getByRole('dialog', { name: 'Edit Job' });
  await expect(dialog).toBeVisible();
  return dialog;
}

for (const viewport of VIEWPORTS) {
  const size = `${viewport.width}×${viewport.height}`;

  test(`the full job editor stays on a ${size} screen after jumping to Where & when and back`, async ({ page }) => {
    const dialog = await openEdit(page, viewport, 'full');
    const jumps = dialog.getByRole('navigation', { name: 'Jump to section' });
    const tabs = [jumps.getByRole('button', { name: 'What', exact: true }), jumps.getByRole('button', { name: 'Where & when', exact: true })];
    await expectFits(page, dialog, tabs);
    await tabs[1].click();
    await expect.poll(() => dialog.locator('[id$="-section-where"]').evaluate((el) => {
      const body = el.closest('[data-modal-body]')!;
      return Math.abs(el.getBoundingClientRect().top - body.getBoundingClientRect().top) < 40;
    })).toBe(true);
    await expectFits(page, dialog, tabs);
    await tabs[0].click();
    await expectFits(page, dialog, tabs);
  });

  test(`the step-by-step job editor stays on a ${size} screen on every step`, async ({ page }) => {
    const dialog = await openEdit(page, viewport, 'steps');
    const tabs = [dialog.getByRole('button', { name: /^Step 1: What/ }), dialog.getByRole('button', { name: /^Step 2: Where & when/ })];
    await expectFits(page, dialog, tabs);
    await tabs[1].click();
    await expect(tabs[1]).toHaveAttribute('aria-current', 'step');
    await expectFits(page, dialog, tabs);
    await tabs[0].click();
    await expect(tabs[0]).toHaveAttribute('aria-current', 'step');
    await expectFits(page, dialog, tabs);
  });
}
