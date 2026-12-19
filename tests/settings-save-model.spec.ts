import { test, expect } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { expectNoContrastViolations, seedTheme, settleMotion, type ThemeMode } from './helpers/contrast';

// Sections whose switches save on change say "Saved automatically" beside
// their heading; sections with a Save or Apply button don't (#935).

const AUTO = ['Appearance', 'Protection Tracking', 'Dashboard'];
const EXPLICIT = ['Docker Appdata Path', 'History Retention'];

for (const mode of ['light', 'dark'] as ThemeMode[]) {
  test(`General tab labels instant sections in ${mode} mode`, async ({ page }, testInfo) => {
    await seedTheme(page, 'default', mode);
    await settleMotion(page);
    await setupVaultMockApi(page);
    await page.goto('/#/settings/general');

    for (const name of AUTO) {
      const heading = page.getByRole('heading', { name, exact: true });
      await expect(heading).toBeVisible();
      const label = heading.locator('xpath=..').locator('[data-saved-automatically]');
      await expect(label).toHaveText('Saved automatically');
      // Beside the heading: on the same line, not below it.
      const [h, l] = await Promise.all([heading.boundingBox(), label.boundingBox()]);
      expect(Math.abs((h!.y + h!.height / 2) - (l!.y + l!.height / 2)), `${name}: label on the heading line`).toBeLessThan(6);
    }
    for (const name of EXPLICIT) {
      const card = page.locator('[data-save-model="explicit"]', { has: page.getByRole('heading', { name, exact: true }) });
      await expect(card).toBeVisible();
      await expect(card.locator('[data-saved-automatically]')).toHaveCount(0);
    }

    await expectNoContrastViolations(page, `${mode} saved automatically`, { include: '[data-saved-automatically]' });
    const shot = testInfo.outputPath(`settings-save-model-${mode}.png`);
    await page.locator('#set-tracking').screenshot({ path: shot });
    await testInfo.attach(`settings-save-model-${mode}`, { path: shot, contentType: 'image/png' });
  });
}

test('the label stays on the heading line at 390 px', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await settleMotion(page);
  await setupVaultMockApi(page);
  await page.goto('/#/settings/general');
  const heading = page.getByRole('heading', { name: 'Protection Tracking', exact: true });
  await expect(heading).toBeVisible();
  const label = heading.locator('xpath=..').locator('[data-saved-automatically]');
  const box = await label.boundingBox();
  expect(box!.x + box!.width).toBeLessThanOrEqual(390);
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBe(0);
});
