import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';
import { expectNoContrastViolations, seedTheme, settleMotion, type ThemeMode } from './helpers/contrast';

// Server Key warnings show an icon as well as colour, so they still read as
// warnings in the 1-Bit style, where every tone is black or white (#930).

const WARNINGS = [
  'Anyone with this file and access to your backup storage can read your deduplicated backups.',
  'No Backup Passphrase is set, so this file is the only way to open your deduplicated backups if this server is lost.',
];

async function openServerKey(page: Page) {
  await setupVaultMockApi(page);
  await page.goto('/#/settings/security');
  const heading = page.getByRole('heading', { name: /Server key/ });
  await expect(heading).toBeVisible();
  return heading.locator('xpath=ancestor::div[contains(@class, "rounded-xl")][1]');
}

for (const mode of ['light', 'dark'] as ThemeMode[]) {
  test(`Server Key warnings carry an icon and stay readable in 1-Bit ${mode}`, async ({ page }, testInfo) => {
    await seedTheme(page, '1bit', mode);
    await settleMotion(page);
    const card = await openServerKey(page);
    await expect(page.locator('html')).toHaveClass(/\btheme-1bit\b/);

    for (const text of WARNINGS) {
      const notice = card.locator('[data-inline-notice]', { hasText: text });
      await expect(notice).toBeVisible();
      const icon = notice.locator('svg[aria-hidden="true"]');
      await expect(icon).toBeVisible();
      const box = await icon.boundingBox();
      expect(box?.width ?? 0, `${text}: icon width`).toBeGreaterThanOrEqual(12);
      // The icon draws in the text colour, so it is visible wherever the text is.
      const [iconColour, textColour] = await Promise.all([
        icon.evaluate((el) => getComputedStyle(el).color),
        notice.locator('span').evaluate((el) => getComputedStyle(el).color),
      ]);
      expect(iconColour).toBe(textColour);
    }

    await expectNoContrastViolations(page, `1bit ${mode} server key`, { include: '[data-inline-notice]' });
    const shot = testInfo.outputPath(`server-key-1bit-${mode}.png`);
    await card.screenshot({ path: shot });
    await testInfo.attach(`server-key-1bit-${mode}`, { path: shot, contentType: 'image/png' });
  });
}
