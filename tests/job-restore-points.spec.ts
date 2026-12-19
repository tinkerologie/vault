import AxeBuilder from '@axe-core/playwright';
import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

// A single Restore Point is deleted from its Job's Restore Points list, not
// from the restore wizard (#936). The typed confirmation names the date and Job (#704).

const points = [
  { id: 1002, job_id: 1, backup_type: 'incremental', created_at: '2026-10-02T02:00:00Z', size_bytes: 10, chain_depth: 2, metadata: JSON.stringify({ item_sizes: { plex: 5 } }) },
  { id: 1001, job_id: 1, backup_type: 'full', created_at: '2026-10-01T02:00:00Z', size_bytes: 10, chain_depth: 1, metadata: JSON.stringify({ item_sizes: { plex: 5 } }) },
];

async function openList(page: Page) {
  await page.goto('/#/jobs');
  const toggle = page.getByRole('button', { name: 'Restore Points: Docker & Appdata' });
  await toggle.click();
  await expect(toggle).toHaveAttribute('aria-expanded', 'true');
  const list = page.getByRole('region', { name: 'Restore Points for Docker & Appdata' });
  await expect(list.getByRole('button', { name: /^Delete restore point/ })).toHaveCount(2);
  return list;
}

test.describe("A Job's Restore Points list (#936)", () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
    await page.route('**/jobs/1/restore-points', route => route.request().method() === 'GET'
      ? route.fulfill({ json: points })
      : route.fallback());
  });

  test('deletes one Restore Point only after typed confirmation, and the list updates', async ({ page }) => {
    const deletes: string[] = [];
    page.on('request', req => { if (req.method() === 'DELETE') deletes.push(req.url()); });
    await page.route('**/jobs/1/restore-points/1002', route => route.request().method() === 'DELETE'
      ? route.fulfill({ status: 200, json: { message: 'deleted' } })
      : route.fallback());
    const list = await openList(page);

    await list.getByRole('button', { name: /^Delete restore point .*incremental/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Delete Restore Point' });
    await expect(dialog).toContainText('Docker & Appdata');
    await expect(dialog).toContainText('(incremental)');
    const confirm = dialog.getByRole('button', { name: 'Delete Restore Point' });
    await expect(confirm).toBeDisabled();
    expect(deletes).toEqual([]);

    await dialog.getByRole('textbox').fill('DELETE');
    await confirm.click();
    await expect.poll(() => deletes.length).toBe(1);
    expect(deletes[0]).toContain('/jobs/1/restore-points/1002');
    await expect(dialog).toBeHidden();
    await expect(list.getByRole('button', { name: /^Delete restore point/ })).toHaveCount(1);
    await expect(list.getByRole('button', { name: /incremental/ })).toHaveCount(0);
  });

  test('a failed delete shows an error and keeps the point', async ({ page }) => {
    await page.route('**/jobs/1/restore-points/1002', route => route.request().method() === 'DELETE'
      ? route.fulfill({ status: 500, json: { error: 'storage offline' } })
      : route.fallback());
    const list = await openList(page);
    await list.getByRole('button', { name: /^Delete restore point .*incremental/ }).click();
    const dialog = page.getByRole('dialog', { name: 'Delete Restore Point' });
    await dialog.getByRole('textbox').fill('DELETE');
    await dialog.getByRole('button', { name: 'Delete Restore Point' }).click();
    await expect(list.getByRole('alert')).toContainText(/Could not delete the Restore Point .*Docker & Appdata.*storage offline/);
    await expect(list.getByRole('button', { name: /^Delete restore point/ })).toHaveCount(2);
  });

  test('the open list has no nested controls, small targets or unnamed buttons', async ({ page }) => {
    await openList(page);
    const { violations } = await new AxeBuilder({ page })
      .withRules(['nested-interactive', 'target-size', 'aria-allowed-attr', 'aria-valid-attr-value', 'button-name', 'region']).analyze();
    expect(violations.flatMap(v => v.nodes.map(n => `${v.id}: ${n.target.join(' ')}`))).toEqual([]);
  });
});
