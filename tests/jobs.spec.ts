import { test, expect, type Page } from '@playwright/test';
import { setupVaultMockApi } from './mocks/vault-api';

test.describe('Jobs Management & Creation Wizard', () => {
  test.beforeEach(async ({ page }) => {
    await setupVaultMockApi(page);
  });

  test('renders jobs list with cards, schedules, and storage badges', async ({ page }) => {
    await page.goto('/#/jobs');

    await expect(page.getByRole('heading', { name: 'Backup Jobs' })).toBeVisible();
    await expect(page.getByText('Docker & Appdata').first()).toBeVisible();
    await expect(page.getByText('VM Backups').first()).toBeVisible();

    // Verify storage destination badge and schedule description
    await expect(page.locator('main span', { hasText: 'Local Array Backup' }).first()).toBeVisible();
  });

  test('filters jobs by search input and status', async ({ page }) => {
    await page.goto('/#/jobs');

    const searchInput = page.getByPlaceholder(/search jobs/i);
    await expect(searchInput).toBeVisible();

    // Search for "Docker"
    await searchInput.fill('Docker');
    await expect(page.getByText('Docker & Appdata').first()).toBeVisible();
    await expect(page.getByText('VM Backups')).not.toBeVisible();

    // Clear search
    await searchInput.fill('');
    await expect(page.getByText('VM Backups').first()).toBeVisible();

    // Filter by "Disabled" status
    await page.getByRole('button', { name: 'Disabled', exact: true }).click();
    await expect(page.getByText('No jobs match these filters.')).toBeVisible();
    await expect(page.getByText('Docker & Appdata')).not.toBeVisible();

    // Filter by "Enabled" status
    await page.getByRole('button', { name: 'Enabled', exact: true }).click();
    await expect(page.getByText('Docker & Appdata').first()).toBeVisible();
    await expect(page.getByText('VM Backups').first()).toBeVisible();
  });

  test('triggers Run Now and verifies queued execution state', async ({ page }) => {
    await page.goto('/#/jobs');

    // Find the Run Now button on the first job row (the Dashboard's treatment, #699)
    const runBtn = page.getByRole('button', { name: /^Run Now:/ }).first();
    await expect(runBtn).toBeVisible();
    await runBtn.click();

    // Toast should report queued execution
    await expect(page.getByText(/queued for execution/i).first()).toBeVisible();
  });

  test('guides user through multi-step job creation modal with container picker', async ({ page }) => {
    await page.goto('/#/jobs');

    // Click "New Job" button
    const newJobBtn = page.getByRole('button', { name: /new job/i });
    await expect(newJobBtn).toBeVisible();
    await newJobBtn.click();

    // Modal opens: Step 1 What (TypePicker + ItemPicker)
    await expect(page.getByText('Select one or more backup types.')).toBeVisible();

    // Select "Containers" backup type card
    const containersCard = page.getByRole('button', { name: /Containers/i }).first();
    await expect(containersCard).toBeVisible();
    await containersCard.click();

    // Select container item 'plex'
    const plexItem = page.getByRole('button', { name: /plex/i }).first();
    await expect(plexItem).toBeVisible();
    await plexItem.click();

    // Advance to Step 2
    const nextBtn = page.getByRole('button', { name: 'Next', exact: true });
    await expect(nextBtn).toBeEnabled();
    await nextBtn.click();

    // Step 2: Where & when (Storage + Schedule)
    await expect(page.getByText('Storage Destination')).toBeVisible();
    const storageSelect = page.locator('#storage');
    await expect(storageSelect).toBeVisible();
    // Default or select Local Array Backup
    await storageSelect.selectOption({ label: 'Local Array Backup (local)' });

    await nextBtn.click();

    // Step 3: How (Backup Mode, Compression, Retention)
    await expect(page.getByText('Backup Mode', { exact: true })).toBeVisible();
    await expect(page.getByLabel(/backup type/i)).toBeVisible();

    // Adjust retention count: advanced options start collapsed (#886).
    await page.locator('summary', { hasText: 'Retention Policy' }).click();
    const retentionCountInput = page.locator('#retention_count');
    await expect(retentionCountInput).toBeVisible();
    await retentionCountInput.fill('7');

    await nextBtn.click();

    // Step 4: Name & review
    await expect(page.getByLabel(/job name/i)).toBeVisible();
    const nameInput = page.locator('#name');
    await nameInput.fill('Daily Media Containers');

    const descInput = page.locator('#desc');
    await descInput.fill('Nightly backup of media services');

    // Verify summary card contains selected details
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText('Daily Media Containers')).toBeVisible();
    await expect(dialog.getByText('Local Array Backup')).toBeVisible();

    // Submit Job Creation
    const createBtn = page.getByRole('button', { name: 'Create Job', exact: true });
    await expect(createBtn).toBeEnabled();
    await createBtn.click();

    // Modal closes and new job appears in the list
    await expect(page.getByText('Job created successfully')).toBeVisible();
    await expect(page.locator('main').getByText('Daily Media Containers')).toBeVisible();
  });

  test.describe('per-backup verification cost warning (#457)', () => {
    const warningTitle = 'Verification can read a large amount of data from this destination';
    // Full user-visible copy, so an accidental wording change fails the test.
    const providerChargesNote = 'S3 and S3-compatible providers can also charge for requests, retrieval, or egress.';
    const dedupScopeNote =
      'After each backup, Vault reads the backup back from this remote destination to check it. For deduplicated backups this includes every chunk the backup references, including chunks reused from earlier backups, not only new data.';
    // Accessible descriptions concatenate the help text and the warning, so
    // they are checked by substring.
    const describedBy = (text: string) => new RegExp(text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'));

    // Opens the wizard, picks a container, selects the destination and
    // advances to step 3 where the verification toggle lives.
    async function openVerificationStep(page: Page, storageLabel: string) {
      await page.goto('/#/jobs');
      await page.getByRole('button', { name: /new job/i }).click();
      await page.getByRole('button', { name: /Containers/i }).first().click();
      await page.getByRole('button', { name: /plex/i }).first().click();
      const nextBtn = page.getByRole('button', { name: 'Next', exact: true });
      await nextBtn.click();
      await page.locator('#storage').selectOption({ label: storageLabel });
      await nextBtn.click();
      // Advanced options start collapsed (#886); the section opens itself
      // only when it carries a cost warning, so open it otherwise.
      const summary = page.locator('summary', { hasText: 'Backup Verification' });
      await expect(summary).toBeVisible();
      if (!(await summary.evaluate((el) => (el.parentElement as HTMLDetailsElement).open))) await summary.click();
      const toggle = page.getByRole('checkbox', { name: 'Verify backups after writing' });
      await expect(toggle).toBeAttached();
      return toggle;
    }

    test('warns with provider cost note for S3 when verification is on', async ({ page }) => {
      const toggle = await openVerificationStep(page, 'Offsite S3 (s3)');
      await expect(toggle).toBeChecked();

      await expect(page.getByText(warningTitle)).toBeVisible();
      await expect(page.getByText(providerChargesNote, { exact: true })).toBeVisible();
      await expect(page.getByText(dedupScopeNote, { exact: true })).toBeVisible();
      await expect(toggle).toHaveAccessibleDescription(describedBy(warningTitle));
    });

    test('warns without the provider-charges note for a non-S3 remote destination', async ({ page }) => {
      const toggle = await openVerificationStep(page, 'Backup NAS (sftp)');
      await expect(toggle).toBeChecked();
      await expect(page.getByText(warningTitle)).toBeVisible();
      await expect(page.getByText(dedupScopeNote, { exact: true })).toBeVisible();
      await expect(page.getByText(providerChargesNote, { exact: true })).toHaveCount(0);
    });

    test('hides the warning when verification is turned off', async ({ page }) => {
      const toggle = await openVerificationStep(page, 'Offsite S3 (s3)');
      await expect(page.getByText(warningTitle)).toBeVisible();

      await toggle.uncheck({ force: true });
      await expect(toggle).not.toBeChecked();
      await expect(page.getByText(warningTitle)).toHaveCount(0);
      await expect(toggle).not.toHaveAccessibleDescription(describedBy(warningTitle));
    });

    // The full form now holds every option, the toggle included (#712).
    test('warns in the full form, beside the toggle and again in the review', async ({ page }) => {
      await page.goto('/#/jobs');
      await page.getByRole('button', { name: /new job/i }).click();
      await page.getByRole('button', { name: 'Switch to full form' }).click();

      const storage = page.locator('#storage');
      await storage.selectOption({ label: 'Local Array Backup (local)' });
      await expect(page.getByText(warningTitle)).toHaveCount(0);

      await storage.selectOption({ label: 'Offsite S3 (s3)' });
      await expect(page.getByText(warningTitle)).toHaveCount(2);
      await expect(page.getByText('(under Backup Verification above)', { exact: false })).toBeVisible();
      const toggle = page.getByRole('checkbox', { name: 'Verify backups after writing' });
      await expect(toggle).toHaveAccessibleDescription(describedBy(warningTitle));
    });

    test('names the deferred-upload switch and the review-step enabled toggle', async ({ page }) => {
      await openVerificationStep(page, 'Offsite S3 (s3)');
      await page.locator('summary', { hasText: 'Deferred Remote Upload' }).click();
      const deferred = page.getByRole('checkbox', { name: 'Defer remote upload until all backups complete' });
      await expect(deferred).toBeEnabled();
      await expect(deferred).toHaveAccessibleDescription(/Backs up every container to local staging first/);
      await page.getByRole('button', { name: 'Next', exact: true }).click();
      await expect(page.getByRole('checkbox', { name: 'Enable scheduled execution' })).toBeChecked();
      await expect(page.getByLabel('Enable scheduled execution')).toBeAttached();
    });

    test('repeats the warning on the review step', async ({ page }) => {
      await openVerificationStep(page, 'Offsite S3 (s3)');
      await page.getByRole('button', { name: 'Next', exact: true }).click();
      await expect(page.getByLabel(/job name/i)).toBeVisible();
      await expect(page.getByText(warningTitle)).toBeVisible();
      await expect(page.getByText('(under Backup Verification in step 3)', { exact: false })).toBeVisible();
    });

    test('does not warn for a local destination', async ({ page }) => {
      const toggle = await openVerificationStep(page, 'Local Array Backup (local)');
      await expect(toggle).toBeChecked();
      await expect(page.getByText(warningTitle)).toHaveCount(0);
      await expect(toggle).toHaveAccessibleDescription(
        describedBy('Reads each file back from storage and validates SHA-256 checksums. Adds a small amount of time but ensures backup integrity.'),
      );
      await page.getByRole('button', { name: 'Next', exact: true }).click();
      await expect(page.getByLabel(/job name/i)).toBeVisible();
      await expect(page.getByText(warningTitle)).toHaveCount(0);
    });
  });

  test('names each bulk-selection checkbox after its job', async ({ page }) => {
    await page.goto('/#/jobs');
    const select = page.getByRole('checkbox', { name: 'Select Docker & Appdata' });
    await expect(select).not.toBeChecked();
    await select.check();
    await expect(page.getByLabel('Select Docker & Appdata')).toBeChecked();
    await expect(page.getByRole('checkbox', { name: 'Select VM Backups' })).not.toBeChecked();
  });

  test('supports deleting a job with confirmation modal', async ({ page }) => {
    await page.goto('/#/jobs');

    // Click delete on the second job (VM Backups)
    const deleteBtn = page.getByRole('button', { name: /delete job/i }).nth(1);
    await expect(deleteBtn).toBeVisible();
    await deleteBtn.click();

    // Delete confirmation dialog appears
    const dialog = page.getByRole('dialog');
    await expect(dialog.getByText(/Are you sure you want to delete/i)).toBeVisible();

    // Confirm deletion inside dialog
    const confirmBtn = dialog.getByRole('button', { name: /delete job/i });
    await confirmBtn.click();

    // Job deleted toast and removed from list
    await expect(page.getByText(/Job deleted/i)).toBeVisible();
    await expect(page.getByText('VM Backups')).toHaveCount(0);
  });

  test.describe('bulk delete (#525)', () => {
    const selectJobs = async (page: import('@playwright/test').Page, count: number) => {
      await page.goto('/#/jobs');
      for (const name of ['Docker & Appdata', 'VM Backups'].slice(0, count)) {
        await page.getByRole('checkbox', { name: `Select ${name}` }).check();
      }
    };
    const bar = (page: import('@playwright/test').Page) => page.getByRole('region', { name: 'Bulk actions' });
    const deletes = (page: import('@playwright/test').Page) => {
      const calls: string[] = [];
      page.on('request', (r) => { if (r.method() === 'DELETE' && /\/jobs\/\d+/.test(r.url())) calls.push(r.url()); });
      return calls;
    };

    test('names the count, starts on Cancel, and Cancel deletes nothing', async ({ page }) => {
      const calls = deletes(page);
      await selectJobs(page, 2);
      await bar(page).getByRole('button', { name: 'Delete' }).click();
      const dialog = page.getByRole('dialog', { name: 'Delete 2 Jobs' });
      await expect(dialog).toContainText('Backup files remain on storage');
      await expect(dialog.getByRole('button', { name: 'Cancel' })).toBeFocused();
      await expect(dialog.getByRole('textbox')).toHaveCount(0);
      await dialog.getByRole('button', { name: 'Cancel' }).click();
      await expect(dialog).toHaveCount(0);
      expect(calls).toHaveLength(0);
      await expect(bar(page)).toContainText('2 selected');
    });

    test('Escape cancels, and Enter on Cancel sends nothing', async ({ page }) => {
      const calls = deletes(page);
      await selectJobs(page, 1);
      await bar(page).getByRole('button', { name: 'Delete' }).click();
      await expect(page.getByRole('dialog', { name: 'Delete 1 Job' })).toBeVisible();
      await page.keyboard.press('Escape');
      await expect(page.getByRole('dialog')).toHaveCount(0);
      expect(calls).toHaveLength(0);
    });

    test('the dialog never shows a zero count while the list reloads', async ({ page }) => {
      await selectJobs(page, 1);
      await page.route(/\/api\/v1\/jobs(\?|$)/, async (route) => {
        await new Promise((resolve) => setTimeout(resolve, 500));
        await route.fallback();
      });
      await bar(page).getByRole('button', { name: 'Delete' }).click();
      const dialog = page.getByRole('dialog', { name: 'Delete 1 Job' });
      await dialog.getByRole('button', { name: 'Delete 1 Job' }).click();
      await expect(page.getByText('1 job deleted')).toBeVisible();
      // The list is still reloading here, so the dialog must already be gone.
      await expect(page.getByRole('dialog')).toHaveCount(0, { timeout: 200 });
    });

    test('confirming deletes each selected job, once', async ({ page }) => {
      const calls = deletes(page);
      await selectJobs(page, 2);
      await bar(page).getByRole('button', { name: 'Delete' }).click();
      await page.getByRole('dialog', { name: 'Delete 2 Jobs' }).getByRole('button', { name: 'Delete 2 Jobs' }).click();
      await expect(page.getByText('2 jobs deleted')).toBeVisible();
      await expect(page.getByRole('dialog')).toHaveCount(0);
      expect(calls).toHaveLength(2);
    });
  });

  test.describe('bulk action bar at 375 px', () => {
    test.beforeEach(async ({ page }) => {
      await page.setViewportSize({ width: 375, height: 667 });
      await page.goto('/#/jobs');
      await page.getByRole('checkbox', { name: 'Select Docker & Appdata' }).check();
    });
    const bar = (page: import('@playwright/test').Page) => page.getByRole('region', { name: 'Bulk actions' });

    test('every control is whole, in the viewport, and clear of the bottom nav', async ({ page }) => {
      const nav = (await page.getByRole('navigation', { name: 'Mobile navigation' }).boundingBox())!;
      const box = (await bar(page).boundingBox())!;
      expect(box.y + box.height).toBeLessThanOrEqual(nav.y);
      expect(box.x).toBeGreaterThanOrEqual(0);
      expect(box.x + box.width).toBeLessThanOrEqual(375);
      for (const control of [bar(page).getByText('1 selected'), ...await bar(page).getByRole('button').all()]) {
        const c = (await control.boundingBox())!;
        expect(c.x).toBeGreaterThanOrEqual(box.x);
        expect(c.x + c.width).toBeLessThanOrEqual(box.x + box.width);
        expect(c.y + c.height).toBeLessThanOrEqual(nav.y);
      }
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    });

    test('every button takes a real click, without the nav in the way', async ({ page }) => {
      for (const name of ['Enable', 'Disable', 'Run', 'Delete', 'Clear']) {
        await bar(page).getByRole('button', { name }).click({ trial: true });
      }
      await bar(page).getByRole('button', { name: 'Delete' }).click();
      await page.getByRole('dialog', { name: 'Delete 1 Job' }).getByRole('button', { name: 'Cancel' }).click();
      await bar(page).getByRole('button', { name: 'Clear' }).click();
      await expect(bar(page)).toHaveCount(0);
    });

    test('its buttons meet the touch target size', async ({ page }) => {
      for (const button of await bar(page).getByRole('button').all()) {
        expect((await button.boundingBox())!.height).toBeGreaterThanOrEqual(44);
      }
    });
  });

  test('the bulk bar stays one centred row on desktop', async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    await page.goto('/#/jobs');
    await page.getByRole('checkbox', { name: 'Select Docker & Appdata' }).check();
    const box = (await page.getByRole('region', { name: 'Bulk actions' }).boundingBox())!;
    expect(box.height).toBeLessThan(70);
    expect(Math.abs(box.x + box.width / 2 - 640)).toBeLessThanOrEqual(1);
    expect(800 - (box.y + box.height)).toBeLessThanOrEqual(30);
  });
});
