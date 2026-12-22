import { test, expect, type Page } from '@playwright/test';
import { apiPutConfig, apiGetConfig, waitForConfig, createTaskViaApi, enText, gotoProject, isolatedProject, getProjectId, navigateToTask, waitForChatForm, getTaskData, waitForSendButton, openSettingsTab } from './helpers';

// The chat-form tasks below are created on `getProjectId`'s project and opened by `navigateToTask`,
// which names the worker's claimed project, so the file claims one and lands on it.
isolatedProject();

/** The reasoning field's own value for no override — the string the form submits, not the label the
 *  catalog gives that choice. */
const EFFORT_DEFAULT_VALUE = 'default';

/**
 * Seeds the providers and then sets the worker and utility refs by the server-assigned
 * provider ID: the Settings modal resolves a worker or utility selection by ID, not by name.
 * Returns a map of provider name to ID.
 */
async function seedProvidersByIds(
    page: Page,
    providers: any[],
    refs: { worker: string; workerModel: string; utility: string; utilityModel: string },
): Promise<Record<string, string>> {
    await apiPutConfig(page, { providers });
    const config = await apiGetConfig(page);
    const idByName: Record<string, string> = {};
    for (const p of config?.providers || []) {
        idByName[p.name] = String(p.id);
    }
    await apiPutConfig(page, {
        worker_provider: idByName[refs.worker],
        worker_model: refs.workerModel,
        utility_provider: idByName[refs.utility],
        utility_model: refs.utilityModel,
    });
    return idByName;
}

/**
 * Opens Settings on the Providers tab. Which tab a Settings click opens is the app's decision:
 * it opens the tab the update dot points at (docs/auto-update.md), and on a fresh test database
 * the opt-in answer is owed, so the dot lights when the status read lands — possibly between two
 * clicks of one test. A spec that works inside a provider card names the tab.
 */
async function openProviders(page: Page): Promise<void> {
    await openSettingsTab(page, 'Providers');
}


test.describe.serial('Model switcher in task view', () => {
    test.beforeEach(async ({ page }) => {
        const idByName = await seedProvidersByIds(page, [
            {
                name: 'provider-a',
                display_name: 'Provider A',
                url: 'http://localhost:9999/v1',
                models: [
                    { name: 'model-a1', reasoning_effort: 'medium' },
                    { name: 'model-a2', reasoning_effort: 'high' },
                ],
                concurrency: 2,
            },
            {
                name: 'provider-b',
                display_name: 'Provider B',
                url: 'http://localhost:9998/v1',
                models: [
                    { name: 'model-b1', reasoning_effort: 'low' },
                ],
                concurrency: 1,
            },
        ], { worker: 'provider-a', workerModel: 'model-a1', utility: 'provider-a', utilityModel: 'model-a1' });
        await waitForConfig(page, c =>
            c.providers && c.providers.length >= 2 && c.worker_provider === idByName['provider-a']
        );
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });
    });

    test('should update task model when switching provider in chat form', async ({ page }) => {
        const taskId = await createTaskViaApi(page, await getProjectId(page), `model-switch-test-${Date.now()}`);
        await navigateToTask(page, taskId);
        await waitForChatForm(page);

        const projectId = await page.evaluate(async () => {
            const params = new URLSearchParams(window.location.search);
            return params.get('project') || '';
        });

        let taskData = await getTaskData(page, projectId, taskId);
        // A parallel spec's config may still be in force, so the model name is model-a1 or model-a.
        expect(taskData.model_name).toMatch(/^model-a/);

        // Creating the task started a turn, so this wait is turn-bound and carries the turn budget
        // rather than the expect default.
        await expect(page.locator('.chat-form')).toBeVisible({ timeout: 15000 });
        await waitForSendButton(page);

        await page.click('.provider-trigger');
        await page.waitForSelector('.portal-provider-dropdown', { timeout: 5000 });

        // A provider's display name is derived from its URL, so the option is labelled with host and
        // port.
        await page.click('.provider-option:has-text("localhost:9998")');

        await expect(page.locator('.portal-provider-dropdown')).toBeHidden({ timeout: 5000 });

        taskData = await getTaskData(page, projectId, taskId);
        expect(taskData.model_name).toBe('model-b1');
        expect(taskData.llama_server_url).toBe('http://localhost:9998/v1');
    });

    test('should update task model when switching model in chat form', async ({ page }) => {
        const taskId = await createTaskViaApi(page, await getProjectId(page), `model-switch-test-${Date.now()}`);
        await navigateToTask(page, taskId);
        await waitForChatForm(page);

        const projectId = await page.evaluate(async () => {
            const params = new URLSearchParams(window.location.search);
            return params.get('project') || '';
        });

        let taskData = await getTaskData(page, projectId, taskId);
        expect(taskData.model_name).toBe('model-a1');

        // Creating the task started a turn, so this wait carries the turn budget.
        await expect(page.locator('.chat-form')).toBeVisible({ timeout: 15000 });
        await waitForSendButton(page);

        await page.click('.model-trigger');
        await page.waitForSelector('.portal-model-dropdown', { timeout: 5000 });

        await page.click('.model-option:has-text("model-a2")');

        await expect(page.locator('.portal-model-dropdown')).toBeHidden({ timeout: 5000 });

        taskData = await getTaskData(page, projectId, taskId);
        expect(taskData.model_name).toBe('model-a2');
    });
});


test.describe.serial('Settings Model Delete', () => {
  test.beforeEach(async ({ page }) => {
    await page.keyboard.press('Escape').catch(() => {});
    await expect(page.locator('.modal')).not.toBeVisible({ timeout: 2000 }).catch(() => {});

    // The models are seeded out of alphabetical order: the card lists them sorted, so a delete
    // that used the display position as the array index removes a model the row does not name.
    const idByName = await seedProvidersByIds(page, [
      {
        name: 'delete-test',
        display_name: 'Delete Test',
        url: 'http://delete-test:9999/v1',
        models: ['zebra', 'alpha', 'mango'],
        concurrency: 1,
      },
    ], { worker: 'delete-test', workerModel: 'alpha', utility: 'delete-test', utilityModel: 'alpha' });
    await waitForConfig(page, c =>
      c.providers && c.providers.length === 1 && c.providers[0].name === 'delete-test' && c.worker_provider === idByName['delete-test']
    );
    await gotoProject(page);
    await page.waitForSelector('.card', { timeout: 10000 });
  });

  test('should delete the correct model when models are displayed in sorted order', async ({ page }) => {
    await openProviders(page);

    const card = page.locator('.provider-card').first();
    if (!await card.locator('.provider-details').isVisible().catch(() => false)) {
      await card.locator('.provider-card-header').click();
      await expect(card.locator('.provider-details')).toBeVisible();
    }

    const modelRows = card.locator('.model-row');
    const modelCount = await modelRows.count();
    expect(modelCount).toBeGreaterThanOrEqual(2);

    const displayedNames: string[] = [];
    for (let i = 0; i < modelCount; i++) {
      const input = modelRows.nth(i).locator('.model-input');
      const label = modelRows.nth(i).locator('.model-name-label');
      if (await input.isVisible().catch(() => false)) {
        displayedNames.push(await input.inputValue());
      } else {
        displayedNames.push((await label.textContent())?.trim() || '');
      }
    }
    const sortedNames = [...displayedNames].sort();
    expect(displayedNames).toEqual(sortedNames);

    let deletedIndex = -1;
    for (let i = 0; i < displayedNames.length; i++) {
      if (displayedNames[i] === 'mango') {
        deletedIndex = i;
        break;
      }
    }
    if (deletedIndex === -1 && displayedNames.length >= 2) {
      deletedIndex = Math.floor(displayedNames.length / 2);
    }

    if (deletedIndex >= 0 && deletedIndex < displayedNames.length) {
      const deletedName = displayedNames[deletedIndex];
      await modelRows.nth(deletedIndex).locator('.btn-remove-model').click();
      await expect(modelRows).toHaveCount(modelCount - 1, { timeout: 5000 });

      const remainingNames: string[] = [];
      for (let i = 0; i < modelCount - 1; i++) {
        const input = modelRows.nth(i).locator('.model-input');
        const label = modelRows.nth(i).locator('.model-name-label');
        if (await input.isVisible().catch(() => false)) {
          remainingNames.push(await input.inputValue());
        } else {
          remainingNames.push((await label.textContent())?.trim() || '');
        }
      }
      expect(remainingNames).not.toContain(deletedName);
    }

    await page.getByRole('button', { name: 'Save' }).click();
    await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

    // A UI save clears an LLM provider's display name, which is derived from the URL, so the
    // provider is read back by its URL.
    const config = await apiGetConfig(page);
    const provider = config.providers.find((p: any) => p.url === 'http://delete-test:9999/v1');
    expect(provider).toBeDefined();
    const savedModelNames = provider.models.map((m: any) => (typeof m === 'string' ? m : m.name));
    expect(savedModelNames).toContain('alpha');
    expect(savedModelNames).toContain('zebra');
    expect(savedModelNames).not.toContain('mango');
  });
});


test.describe.serial('Reasoning effort setting', () => {
    test.beforeEach(async ({ page }) => {
        const idByName = await seedProvidersByIds(page, [{
            name: 'test-localhost-9999',
            display_name: 'Test Server',
            url: 'http://localhost:9999/v1',
            models: ['model-a', 'model-b'],
            concurrency: 2,
        }], { worker: 'test-localhost-9999', workerModel: 'model-a', utility: 'test-localhost-9999', utilityModel: 'model-a' });
        await waitForConfig(page, c =>
            c.providers && c.providers.length >= 1 && c.worker_provider === idByName['test-localhost-9999']
        );
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });
    });

    test('should show reasoning effort suggestions when the input has focus', async ({ page }) => {
        await openProviders(page);

        const providerHeader = page.locator('.provider-card-header').first();
        await providerHeader.click();
        await expect(page.locator('.reasoning-effort-input').first()).toBeVisible({ timeout: 5000 });

        const reasoningInputs = page.locator('.reasoning-effort-input');
        const modelRows = page.locator('.model-row');
        const modelCount = await modelRows.count();

        if (modelCount > 0) {
            expect(await reasoningInputs.count()).toBe(modelCount);

            await reasoningInputs.first().focus();
            const optionList = page.locator('.reasoning-effort-list');
            await expect(optionList).toBeVisible({ timeout: 5000 });
            const options = page.locator('.reasoning-effort-list .reasoning-effort-option');
            const labels = await options.evaluateAll(opts => opts.map(o => o.textContent || ''));
            // The five efforts, in order: named by key, so a rewording cannot be mistaken for the picker
            // losing an arm.
            expect(labels).toEqual([
                enText('sandbox.default'), enText('settings.preferences.none'),
                enText('effort.low'), enText('effort.medium'), enText('effort.high'),
            ]);

            await reasoningInputs.first().fill('med');
            const filtered = await options.evaluateAll(opts => opts.map(o => o.textContent || ''));
            expect(filtered).toEqual([enText('effort.medium')]);

            await reasoningInputs.first().fill('default');
            await page.keyboard.press('Escape');
            await expect(optionList).toBeHidden({ timeout: 5000 });
        }
    });

    test('should default to Default for new models', async ({ page }) => {
        await openProviders(page);

        const providerHeader = page.locator('.provider-card-header').first();
        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 3000 });

        await page.click('.btn-add-model');
        const modelInputs = page.locator('.model-input');
        const inputCount = await modelInputs.count();

        const modelInput = modelInputs.filter({ hasText: 'Model name' }).first();
        if (await modelInput.count() > 0) {
            await modelInput.fill(`test-model-${Date.now()}`);
        } else {
            await modelInputs.last().fill(`test-model-${Date.now()}`);
        }

        const allInputs = page.locator('.reasoning-effort-input');
        const lastInput = allInputs.last();
        const defaultValue = await lastInput.inputValue();
        expect(defaultValue).toBe(EFFORT_DEFAULT_VALUE);

        // Editing a model marks the Settings form dirty, so Cancel opens a discard dialog.
        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });

    test('should persist reasoning effort after save', async ({ page }) => {
        await openProviders(page);

        const providerHeader = page.locator('.provider-card-header').first();
        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 3000 });

        const reasoningInputs = page.locator('.reasoning-effort-input');
        // The seeded provider has two models, so the input is a precondition this test asserts
        // rather than a branch it can pass without: a run that shows no input persisted nothing.
        await expect(reasoningInputs.first(),
          'the seeded provider renders no reasoning-effort input to change').toBeVisible({ timeout: 5000 });

        const effortInput = reasoningInputs.first();
        await effortInput.focus();
        await page.locator('.reasoning-effort-list .reasoning-effort-option', { hasText: 'High' }).click();
        await expect(effortInput).toHaveValue('high');

        await page.click('button:has-text("Save")');
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

        await openProviders(page);

        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 3000 });

        const savedInput = page.locator('.reasoning-effort-input').first();
        const savedValue = await savedInput.inputValue();
        expect(savedValue).toBe('high');

        await savedInput.fill('default');
        await page.click('button:has-text("Save")');
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

        await openProviders(page);
        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 3000 });
        const finalValue = await page.locator('.reasoning-effort-input').first().inputValue();
        expect(finalValue).toBe(EFFORT_DEFAULT_VALUE);

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });

    test('should persist a custom reasoning effort after save', async ({ page }) => {
        await openProviders(page);

        const providerHeader = page.locator('.provider-card-header').first();
        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 5000 });

        const reasoningInputs = page.locator('.reasoning-effort-input');
        // The seeded provider has one model, so the input is a precondition this test asserts rather
        // than a branch it can return out of: a run that shows no input proves nothing about it.
        await expect(reasoningInputs.first(),
          'the seeded provider renders no reasoning-effort input to type into').toBeVisible({ timeout: 5000 });

        // xhigh matches none of the known levels, so no suggestion is offered for it.
        await reasoningInputs.first().fill('xhigh');
        await expect(reasoningInputs.first()).toHaveValue('xhigh');
        await expect(page.locator('.reasoning-effort-list')).toBeHidden();

        await page.click('button:has-text("Save")');
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

        // A UI save clears an LLM provider's display name, so the provider is read back by its URL.
        const config = await apiGetConfig(page);
        const provider = config.providers.find((p: any) => p.url === 'http://localhost:9999/v1');
        expect(provider).toBeDefined();
        const modelA = provider.models.find((m: any) => (typeof m === 'string' ? m : m.name) === 'model-a');
        expect(modelA).toBeDefined();
        expect(modelA.reasoning_effort).toBe('xhigh');

        await openProviders(page);
        await providerHeader.click();
        await expect(page.locator('.provider-details')).toBeVisible({ timeout: 5000 });
        await expect(page.locator('.reasoning-effort-input').first()).toHaveValue('xhigh');

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });
});


test.describe.serial('Primary Providers', () => {
    let workerProviderId = '';
    let utilityProviderId = '';

    test.beforeEach(async ({ page }) => {
        await page.keyboard.press('Escape').catch(() => {});
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 2000 }).catch(() => {});

        const idByName = await seedProvidersByIds(page, [
            {
                name: 'primary-a',
                display_name: 'Primary A',
                url: 'http://localhost:9999/v1',
                models: [{ name: 'model-a1' }, { name: 'model-a2' }],
                concurrency: 1,
            },
            {
                name: 'primary-b',
                display_name: 'Primary B',
                url: 'http://localhost:9998/v1',
                models: [{ name: 'model-b1' }],
                concurrency: 1,
            },
        ], { worker: 'primary-a', workerModel: 'model-a1', utility: 'primary-b', utilityModel: 'model-b1' });
        workerProviderId = idByName['primary-a'];
        utilityProviderId = idByName['primary-b'];
        await waitForConfig(page, c =>
            c.providers && c.providers.length >= 2 && c.worker_provider === workerProviderId
        );
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });
    });

    test('shows the Worker and Utility pair by provider ID, and saves the pair it shows', async ({ page }) => {
        await openProviders(page);

        await expect(page.locator('.primary-provider-row')).toHaveCount(2);
        await expect(page.locator('.primary-provider-row').nth(0)).toContainText('Worker');
        await expect(page.locator('.primary-provider-row').nth(1)).toContainText('Utility');

        // The selector holds the server-assigned provider ID, not a name the UI invented, so what
        // the row shows is what the save below must write back.
        const workerSelects = page.locator('.primary-provider-row').nth(0).locator('.primary-provider-select');
        await expect(workerSelects.nth(0)).toHaveValue(workerProviderId);
        await expect(workerSelects.nth(1)).toHaveValue('model-a1');

        const utilitySelects = page.locator('.primary-provider-row').nth(1).locator('.primary-provider-select');
        await expect(utilitySelects.nth(0)).toHaveValue(utilityProviderId);
        await expect(utilitySelects.nth(1)).toHaveValue('model-b1');

        await workerSelects.nth(1).selectOption('model-a2');

        await page.click('button:has-text("Save")');
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

        const config = await apiGetConfig(page);
        // A UI save clears an LLM provider's display name, so each reference resolves by ID and is
        // checked against the URL the provider was seeded with.
        expect(config.worker_model).toBe('model-a2');
        expect(config.utility_model).toBe('model-b1');
        const workerProvider = config.providers.find((p: any) => String(p.id) === config.worker_provider);
        const utilityProvider = config.providers.find((p: any) => String(p.id) === config.utility_provider);
        expect(workerProvider).toBeDefined();
        expect(workerProvider.url).toBe('http://localhost:9999/v1');
        expect(utilityProvider).toBeDefined();
        expect(utilityProvider.url).toBe('http://localhost:9998/v1');
    });

    test('should block save when Worker pair is not selected', async ({ page }) => {
        await openProviders(page);

        const workerProviderSelect = page.locator('.primary-provider-row').nth(0).locator('.primary-provider-select').nth(0);
        await workerProviderSelect.selectOption('');

        await page.click('button:has-text("Save")');
        await expect(page.locator('#config-error')).toBeVisible({ timeout: 5000 });
        await expect(page.locator('#config-error')).toContainText('Worker');
        await expect(page.locator('.modal')).toBeVisible();
    });
});


test.describe.serial('Provider max requests per second', () => {
    const ts = Date.now();
    const seedUrl = `http://rps-seed-${ts}/v1`;
    const seedModel = 'rps-model-a';

    /**
     * Seeds one LLM provider carrying the given max_requests_per_second. The server assigns the
     * provider a stable integer ID on the first write, so the second write sets the worker and
     * utility refs by that ID.
     */
    async function seedProviderConfig(page, maxRps: number) {
        await apiPutConfig(page, {
            providers: [
                {
                    url: seedUrl,
                    models: [{ name: seedModel }],
                    concurrency: 2,
                    max_requests_per_second: maxRps,
                },
            ],
        });
        const config = await apiGetConfig(page);
        const id = String(config?.providers?.find((p: any) => p.url === seedUrl)?.id ?? '');
        expect(id).not.toBe('');
        await apiPutConfig(page, {
            worker_provider: id,
            worker_model: seedModel,
            utility_provider: id,
            utility_model: seedModel,
        });
        await waitForConfig(page, c =>
            c.providers && c.worker_provider === id &&
            c.providers.find((p: any) => p.url === seedUrl)?.max_requests_per_second === maxRps
        );
    }

    test.beforeEach(async ({ page }) => {
        await page.keyboard.press('Escape').catch(() => {});
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 2000 }).catch(() => {});

        await seedProviderConfig(page, 5);
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });
    });

    test('should show and persist Max requests/sec in the provider card UI', async ({ page }) => {
        await openProviders(page);

        const card = page.locator('.provider-card').first();
        if (!await card.locator('.provider-details').isVisible().catch(() => false)) {
            await card.locator('.provider-card-header').click();
        }
        await expect(card.locator('.provider-details')).toBeVisible({ timeout: 5000 });

        const maxRpsInput = page.getByLabel('Max requests/sec');
        await expect(maxRpsInput).toBeVisible({ timeout: 5000 });
        await expect(maxRpsInput).toHaveValue('5');

        await maxRpsInput.fill('3');
        await page.getByRole('button', { name: 'Save' }).click();
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 10000 });

        const config = await apiGetConfig(page);
        const provider = config.providers.find((p: any) => p.url === seedUrl);
        expect(provider).toBeDefined();
        expect(provider.max_requests_per_second).toBe(3);

        await openProviders(page);
        if (!await card.locator('.provider-details').isVisible().catch(() => false)) {
            await card.locator('.provider-card-header').click();
        }
        await expect(card.locator('.provider-details')).toBeVisible({ timeout: 5000 });
        await expect(page.getByLabel('Max requests/sec')).toHaveValue('3');

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });

    test('should default to 0 for a newly added provider', async ({ page }) => {
        await openProviders(page);

        // The app expands a newly added provider card.
        await page.getByRole('button', { name: '+ Add Provider' }).click();
        const newCard = page.locator('.provider-card').last();
        await expect(newCard.locator('.provider-details')).toBeVisible({ timeout: 5000 });

        const inputs = newCard.getByLabel('Max requests/sec');
        await expect(inputs).toHaveCount(1, { timeout: 5000 });
        await expect(inputs).toHaveValue('0');

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });
});


test.describe.serial('Test connection with empty model list', () => {
    test.beforeEach(async ({ page }) => {
        await page.keyboard.press('Escape').catch(() => {});
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 2000 }).catch(() => {});

        // The provider points at the mock LLM with an empty model list, which is the state where
        // the model fetch never ran.
        const idByName = await seedProvidersByIds(page, [
            { name: 'auto-fetch', url: 'http://localhost:9999/v1', models: [], concurrency: 1 },
        ], { worker: 'auto-fetch', workerModel: 'mock-model', utility: 'auto-fetch', utilityModel: 'mock-model' });
        await waitForConfig(page, c =>
            c.providers && c.providers.length === 1 && c.worker_provider === idByName['auto-fetch']
        );
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });
    });

    test('should auto-fetch models before testing the connection', async ({ page }) => {
        // The order comes from the requests the browser itself made, so it records the app's calls.
        const requestOrder: string[] = [];
        page.on('request', req => {
            if (req.url().includes('/api/config/fetch-models')) requestOrder.push('fetch-models');
            if (req.url().includes('/api/config/test-connection')) requestOrder.push('test-connection');
        });

        await openProviders(page);

        const card = page.locator('.provider-card').first();
        if (!await card.locator('.provider-details').isVisible().catch(() => false)) {
            await card.locator('.provider-card-header').click();
        }
        await expect(card.locator('.provider-details')).toBeVisible({ timeout: 5000 });

        await expect(card.locator('.model-row')).toHaveCount(0);

        await card.locator('.btn-test').click();

        // The mock LLM serves both endpoints, so the connection test succeeds.
        await expect(card.locator('.test-result.test-success')).toBeVisible({ timeout: 15000 });
        await expect(card.locator('.test-result.test-success')).toContainText('Connection successful!');

        // The mock LLM answers the model list with three models, so three rows means the fetch ran.
        await expect(card.locator('.model-row')).toHaveCount(3, { timeout: 5000 });

        expect(requestOrder.indexOf('fetch-models')).toBeGreaterThanOrEqual(0);
        expect(requestOrder.indexOf('fetch-models')).toBeLessThan(requestOrder.indexOf('test-connection'));

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });

    test('should not re-fetch when the model list is already populated', async ({ page }) => {
        // The model list is seeded with one model, which is the state where the fetch already ran.
        await apiPutConfig(page, {
            providers: [{ name: 'pre-populated', url: 'http://localhost:9999/v1', models: [{ name: 'model-x' }], concurrency: 1 }],
        });
        const config = await apiGetConfig(page);
        const id = String(config?.providers?.find((p: any) => p.name === 'pre-populated')?.id ?? '');
        await apiPutConfig(page, {
            worker_provider: id, worker_model: 'model-x',
            utility_provider: id, utility_model: 'model-x',
        });
        await waitForConfig(page, c => c.providers && c.worker_provider === id);
        await gotoProject(page);
        await page.waitForSelector('.card', { timeout: 10000 });

        const requestOrder: string[] = [];
        page.on('request', req => {
            if (req.url().includes('/api/config/fetch-models')) requestOrder.push('fetch-models');
            if (req.url().includes('/api/config/test-connection')) requestOrder.push('test-connection');
        });

        await openProviders(page);

        const card = page.locator('.provider-card').first();
        if (!await card.locator('.provider-details').isVisible().catch(() => false)) {
            await card.locator('.provider-card-header').click();
        }
        await expect(card.locator('.provider-details')).toBeVisible({ timeout: 5000 });

        await expect(card.locator('.model-row')).toHaveCount(1);

        await card.locator('.btn-test').click();

        // The mock LLM serves the chat completion, so the test succeeds and the list keeps its row.
        await expect(card.locator('.test-result.test-success')).toBeVisible({ timeout: 15000 });
        await expect(card.locator('.model-row')).toHaveCount(1);

        expect(requestOrder).toEqual(['test-connection']);

        await page.click('button:has-text("Cancel")');
        const discardBtn = page.getByRole('button', { name: 'Discard' });
        if (await discardBtn.isVisible().catch(() => false)) {
            await discardBtn.click();
        }
        await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
    });
});
