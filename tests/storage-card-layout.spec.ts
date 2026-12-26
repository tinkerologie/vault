import { test, expect, type Page } from '@playwright/test';
import { createInitialMockStorage, setupVaultMockApi } from './mocks/vault-api';

// Storage card layout (#940): a Destination's name comes from the user, so a
// long one must not push its card's actions down, and a short card must not
// stretch to the tallest card in its row and leave a blank band above its footer.
const LONG_NAME = 'Offsite Backblaze B2 bucket for the long-term family photo and document archive';
const SHORT_NAME = 'NAS';

function storageWithNames() {
  const [local, s3, sftp] = createInitialMockStorage();
  // Local (capacity meter + dedup summary) is tall; SFTP (no dedup) is short.
  return [
    { ...local, name: LONG_NAME },
    { ...sftp, name: SHORT_NAME },
    s3,
  ];
}

type CardMetrics = { name: string; actionsOffset: number; actionRows: number; nameTitle: string | null; blank: number };

async function measureCards(page: Page): Promise<CardMetrics[]> {
  return page.locator('[data-storage-card]').evaluateAll((cards) =>
    cards.map((card) => {
      const cardTop = card.getBoundingClientRect().top;
      const heading = card.querySelector('h2') as HTMLElement;
      const browse = card.querySelector('button[aria-label^="Browse destination files"]') as HTMLElement;
      const footer = card.querySelector('[data-storage-card-footer]') as HTMLElement;
      const prev = footer.previousElementSibling as HTMLElement;
      const actionTops = new Set(
        [...card.querySelectorAll('[data-storage-card-actions] button')].map((b) => Math.round(b.getBoundingClientRect().top)),
      );
      const prevMargin = parseFloat(getComputedStyle(prev).marginBottom);
      return {
        name: heading.textContent?.trim() ?? '',
        actionsOffset: Math.round(browse.getBoundingClientRect().top - cardTop),
        actionRows: actionTops.size,
        nameTitle: heading.getAttribute('title'),
        // Space between the last content block and the footer beyond the
        // block's own bottom margin: 0 when the card is sized to its content.
        blank: Math.round(footer.getBoundingClientRect().top - prev.getBoundingClientRect().bottom - prevMargin),
      };
    }),
  );
}

for (const viewport of [
  { width: 1440, height: 900 },
  { width: 390, height: 844 },
]) {
  test(`keeps Storage card actions in place and cards content-sized at ${viewport.width}px`, async ({ page }) => {
    await page.setViewportSize(viewport);
    await setupVaultMockApi(page, { storage: storageWithNames() });
    await page.goto('/#/storage');
    await expect(page.getByRole('heading', { name: SHORT_NAME, exact: true })).toBeVisible();
    await expect(page.locator('[data-storage-card]')).toHaveCount(3);

    const metrics = await measureCards(page);
    const long = metrics.find((m) => m.name === LONG_NAME)!;
    const short = metrics.find((m) => m.name === SHORT_NAME)!;

    // The action row sits at the same offset from the card top whatever the name length.
    expect(long.actionsOffset).toBe(short.actionsOffset);
    // The actions stay on one line.
    for (const m of metrics) expect(m.actionRows, `${m.name} action rows`).toBe(1);
    // The truncated name is still readable in full on hover.
    expect(long.nameTitle).toBe(LONG_NAME);
    // No card carries stretched blank space above its footer.
    for (const m of metrics) expect(m.blank, `${m.name} blank space`).toBeLessThanOrEqual(1);
  });
}

// The footer holds the most when the breaker is open (#1061).
test('keeps an open circuit breaker inside a phone screen', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  const [local] = createInitialMockStorage();
  await setupVaultMockApi(page, {
    storage: [{ ...local, breaker_state: 'open', last_health_check_status: 'failed', last_health_check_at: new Date().toISOString() }],
  });
  await page.goto('/#/storage');
  const reset = page.getByRole('button', { name: /^Reset breaker/ });
  await expect(reset).toBeVisible();
  for (const button of [reset, page.getByRole('button', { name: /^Test:/ })]) {
    const box = (await button.boundingBox())!;
    expect(box.x + box.width).toBeLessThanOrEqual(390);
  }
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(390);
});
