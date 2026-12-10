import { test, expect } from '@playwright/test';
import {
  apiGetConfig, apiGetJson, createTaskViaApi, csrfFetch, enText, findProviderByRef,
  getProjectId, gotoProject, isolatedProject, navigateToTask, runHasEnded, waitForTaskState,
} from './helpers';

// This file starts turns, so it owns its project: see helpers.ts.
isolatedProject();

/** The last words of the parent's answer (fixtures/answer_question_long.json). */
const ANSWER_TAIL = 'AUTO-ANSWER-TAIL';
/** Words only the subtask's question carries (fixtures/tool_call_ask_question.json). */
const QUESTION_MARK = 'get one of its own?';

/**
 * The answer block carries `.tool-result`, the bash transcript box, beside its own class, so its 120px cap
 * can cut an answer off with no scrollbar and no "show all" control to bring the rest back. What the block
 * holds is therefore measured against what it shows.
 */
test('an auto-answered question draws its whole answer under the question', async ({ page }) => {
  await gotoProject(page);
  const projectId = await getProjectId(page);
  const suffix = Date.now();
  const parentId = await createTaskViaApi(page, projectId, `auto-answer parent ${suffix}`);
  const config = await apiGetConfig(page);
  const provider = findProviderByRef(config?.providers || [], config?.worker_provider);
  const child = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
    method: 'POST',
    body: {
      // Starting the parent is what makes the child auto-started, and so answered for. The pin is what
      // makes its one call an ask_question.
      prompt: `auto-answer child ${suffix} llm-fixture:tool_call_ask_question`,
      parent_task_id: parentId,
      llama_server_url: provider?.url || '',
      model_name: config?.worker_model || '',
    },
  });
  expect(child.ok, `create subtask: ${JSON.stringify(child.data)}`).toBe(true);
  const childId = child.data?.id;

  const started = await csrfFetch(page, `/api/projects/${projectId}/tasks/${parentId}/start`, { method: 'POST' });
  expect(started.ok, `start parent: ${JSON.stringify(started.data)}`).toBe(true);

  // Review is where an answered question lands, once the turn that followed it asked for review. An
  // unanswered question lands there too, so the rows below are what decide.
  await waitForTaskState(page, projectId, childId, runHasEnded, 90_000);

  const rows = await apiGetJson<Array<{ role: string; tool_calls?: string; tool_result?: string }>>(
    page, `/api/projects/${projectId}/tasks/${childId}/messages?limit=25`,
  );
  const asked = (rows ?? []).find(r => r.role === 'tool_call' && (r.tool_calls || '').includes('ask_question'));
  expect(asked, 'the subtask never asked its question').toBeDefined();
  const answer = JSON.parse(asked!.tool_result || '{}').output;
  expect(answer, 'the question was handed to a person instead of answered').toContain(ANSWER_TAIL);

  await navigateToTask(page, childId, projectId);
  const card = page.locator('.tool-result-auto-answer');
  await expect(card).toBeVisible();
  await expect(card).toContainText(enText('chat.tool.autoAnswer'));
  await expect(card).toContainText(ANSWER_TAIL);
  await expect(page.locator('.tool-result-question')).toContainText(QUESTION_MARK);

  const box = await card.evaluate((el) => ({ clientHeight: el.clientHeight, scrollHeight: el.scrollHeight }));
  expect(box.scrollHeight, `the answer is taller than its ${box.clientHeight}px box, which cannot be scrolled`)
    .toBeLessThanOrEqual(box.clientHeight);
});
