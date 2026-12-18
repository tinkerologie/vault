import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// Every Settings section with its own Save guards leaving the page by any
// route: Back, Forward, the command palette and in-app links (#719).

const discard = (page: Page) => page.getByRole('dialog', { name: 'Discard changes?' });

// Arrive on Settings (Engine tab) from Jobs, so Back has somewhere to go.
async function openSettings(page: Page) {
  await page.goto('/#/jobs');
  await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible();
  await page.goto('/#/settings/engine');
  await expect(page.getByRole('spinbutton', { name: 'Max retries' })).toBeVisible();
}

const deadMans = (page: Page) => page.getByRole('region', { name: 'Global Dead Man’s Switch' });

// An unsaved Retry Policy edit on Engine and a Dead Man's Switch edit on
// Notifications (Discord moved into Notification Channels, #783).
async function editRetryAndDeadMans(page: Page) {
  const retry = page.locator('#set-retry');
  await expect(page.getByText('Unsaved changes')).toHaveCount(0);
  await retry.getByRole('spinbutton', { name: 'Max retries' }).fill('7');
  await expect(retry.getByText('Unsaved changes')).toBeVisible();
  // Moving between Settings tabs keeps the edit, so it doesn't ask.
  await page.getByRole('tab', { name: 'Notifications', exact: true }).click();
  await expect(discard(page)).toHaveCount(0);
  await deadMans(page).getByRole('combobox', { name: 'Check-in interval' }).selectOption('1h');
  await expect(deadMans(page).getByText('Unsaved changes')).toBeVisible();
  await expect(page.getByRole('tab', { name: /^Notifications/ }).getByLabel('Unsaved changes')).toBeVisible();
  await expect(page).toHaveURL(/#\/settings\/notifications$/);
}

// Answer Keep editing and check the page stayed mounted with both edits. Tabs
// are switched with the arrow keys, which replace the history entry, so the
// history around us is left as it was.
async function keepEditing(page: Page, url = /#\/settings\/notifications$/) {
  await expect(discard(page)).toContainText('Retry Policy, Dead Man’s Switch');
  await discard(page).getByRole('button', { name: 'Keep editing' }).click();
  await expect(discard(page)).toHaveCount(0);
  await expect(page).toHaveURL(url);
  await page.getByRole('tab', { name: /^Notifications/ }).focus();
  await page.keyboard.press('Home');
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('ArrowRight');
  await expect(deadMans(page).getByRole('combobox', { name: 'Check-in interval' })).toHaveValue('1h');
  await page.keyboard.press('Home');
  await page.keyboard.press('ArrowRight');
  await expect(page.getByRole('spinbutton', { name: 'Max retries' })).toHaveValue('7');
  await page.keyboard.press('ArrowRight');
  await page.keyboard.press('ArrowRight');
  await expect(page).toHaveURL(/#\/settings\/notifications$/);
}

test.describe('Settings unsaved changes (#719)', () => {
  test.beforeEach(async ({ page }) => setupVaultMockApi(page));

  test('Back asks first, Keep editing stays without a new history entry, Discard leaves', async ({ page }) => {
    await openSettings(page);
    await editRetryAndDeadMans(page);
    const length = await page.evaluate(() => history.length);

    // Back to the previous Settings tab stays on the page: no question.
    await page.goBack();
    await expect(page).toHaveURL(/#\/settings\/engine$/);
    await expect(discard(page)).toHaveCount(0);
    await page.goBack();
    await expect(discard(page)).toBeVisible();
    await keepEditing(page, /#\/settings\/engine$/);
    expect(await page.evaluate(() => history.length)).toBe(length);

    // keepEditing's arrow keys left this entry on Notifications; Jobs is next.
    await page.goBack();
    await discard(page).getByRole('button', { name: 'Discard' }).click();
    await expect(page).toHaveURL(/#\/jobs$/);
    await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible();
  });

  test('Forward asks first', async ({ page }) => {
    await page.goto('/#/settings/engine');
    await expect(page.getByRole('spinbutton', { name: 'Max retries' })).toBeVisible();
    await page.getByRole('navigation').getByRole('link', { name: 'Jobs' }).first().click();
    await expect(page).toHaveURL(/#\/jobs$/);
    await page.goBack();
    await expect(page.getByRole('spinbutton', { name: 'Max retries' })).toBeVisible();

    // Edit without adding history: arrow keys on the tab list replace the
    // entry, so Jobs stays ahead of us.
    await page.getByRole('spinbutton', { name: 'Max retries' }).fill('7');
    await page.getByRole('tab', { name: /^Engine/ }).focus();
    await page.keyboard.press('ArrowRight');
    await page.keyboard.press('ArrowRight');
    await expect(page).toHaveURL(/#\/settings\/notifications$/);
    await deadMans(page).getByRole('combobox', { name: 'Check-in interval' }).selectOption('1h');

    await page.goForward();
    await expect(discard(page)).toBeVisible();
    await keepEditing(page);
    await page.goForward();
    await discard(page).getByRole('button', { name: 'Discard' }).click();
    await expect(page).toHaveURL(/#\/jobs$/);
  });

  test('command palette navigation asks first', async ({ page }) => {
    await openSettings(page);
    await editRetryAndDeadMans(page);
    await page.keyboard.press('Control+k');
    await page.getByRole('combobox', { name: 'Search commands' }).fill('logs');
    await page.getByRole('group', { name: 'Pages' }).getByRole('option', { name: /^Go to Logs/ }).click();
    await expect(discard(page)).toBeVisible();
    await keepEditing(page);

    await page.keyboard.press('Control+k');
    await page.getByRole('combobox', { name: 'Search commands' }).fill('logs');
    await page.getByRole('group', { name: 'Pages' }).getByRole('option', { name: /^Go to Logs/ }).click();
    await discard(page).getByRole('button', { name: 'Discard' }).click();
    await expect(page).toHaveURL(/#\/logs$/);
  });

  test('a sidebar link asks first', async ({ page }) => {
    await openSettings(page);
    await editRetryAndDeadMans(page);
    await page.getByRole('navigation').getByRole('link', { name: 'History' }).first().click();
    await expect(discard(page)).toBeVisible();
    await keepEditing(page);
    await page.getByRole('navigation').getByRole('link', { name: 'History' }).first().click();
    await discard(page).getByRole('button', { name: 'Discard' }).click();
    await expect(page).toHaveURL(/#\/history$/);
  });

  test('no prompt after saving both sections', async ({ page }) => {
    await openSettings(page);
    await editRetryAndDeadMans(page);
    await deadMans(page).getByRole('button', { name: 'Save', exact: true }).click();
    await expect(deadMans(page).getByText('Unsaved changes')).toHaveCount(0);
    await page.getByRole('tab', { name: /^Engine/ }).click();
    await page.getByRole('button', { name: 'Save Retry Policy' }).click();
    await expect(page.getByText('Unsaved changes')).toHaveCount(0);

    // Back through Engine, Notifications and the Engine entry to Jobs.
    for (const url of [/#\/settings\/notifications$/, /#\/settings\/engine$/, /#\/jobs$/]) {
      await page.goBack();
      await expect(page).toHaveURL(url);
    }
    await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible();
    await expect(discard(page)).toHaveCount(0);
  });

  // The job editor's history entry stays behind when its Appdata Path link
  // leaves Jobs, so Keep editing has to walk past it as well (#718).
  test('Keep editing after two Backs returns to Settings from a job editor link', async ({ page }) => {
    await page.goto('/#/jobs');
    await page.getByRole('button', { name: 'Edit job: Docker & Appdata' }).click();
    const editor = page.getByRole('dialog', { name: 'Edit Job' });
    await editor.locator('summary', { hasText: 'Container Settings, Mounts & Exclusions' }).click();
    await editor.getByRole('link', { name: 'Appdata Path' }).click();
    await expect(page).toHaveURL(/#\/settings\/general$/);
    const retention = page.getByRole('combobox', { name: 'History Retention' });
    await retention.selectOption('30');
    await expect(page.getByText('Unsaved changes')).toBeVisible();
    const length = await page.evaluate(() => history.length);

    await page.goBack();
    await expect(discard(page)).toBeVisible();
    await page.goBack();
    await discard(page).getByRole('button', { name: 'Keep editing' }).click();
    await expect(discard(page)).toHaveCount(0);
    await expect(page).toHaveURL(/#\/settings\/general$/);
    await expect(retention).toHaveValue('30');
    // Settled on Settings: no second question, and no history was added.
    await page.waitForTimeout(300);
    await expect(discard(page)).toHaveCount(0);
    await expect(page).toHaveURL(/#\/settings\/general$/);
    expect(await page.evaluate(() => history.length)).toBe(length);

    await page.goBack();
    await discard(page).getByRole('button', { name: 'Discard' }).click();
    await expect(page.getByRole('heading', { name: 'Jobs', level: 1 })).toBeVisible();
  });
});
