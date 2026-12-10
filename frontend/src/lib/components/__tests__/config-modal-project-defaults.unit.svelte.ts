import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup, waitFor } from '@testing-library/svelte';
import ConfigModal from '$lib/components/ConfigModal.svelte';
import type { Config, Project } from '$lib/types';
import { updateConfig, updateProject, getProjectGitAuthor } from '$lib/api';
import { appStore } from '$lib/stores';
import { t } from '$lib/i18n';

// Stub only the two writes and the identity preview; the rest of $lib/api keeps its behaviour.
vi.mock('$lib/api', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/api')>();
    return { ...actual, updateConfig: vi.fn(), updateProject: vi.fn(), getProjectGitAuthor: vi.fn() };
});

const TRAILER_TOGGLE = 'button[aria-label="Assisted-by line in commit messages"]';
// The project's tab is named after the open project, so this is both the fixture name and the
// text the tab shows.
const PROJECT_TAB = 'Atlas';
// The two identity answers sit side by side in one block, so the field type is what tells them apart.
const NAME_INPUT = '.identity-field input[type="text"]';
const EMAIL_INPUT = '.identity-field input[type="email"]';
// The block is what tells the custom line's field from the identity name field.
const LINE_INPUT = '.assisted-by-field input[type="text"]';

beforeEach(() => {
    // Polyfill matchMedia (useIsMobile) for jsdom — desktop: never matches.
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
    vi.mocked(updateConfig).mockReset();
    vi.mocked(updateProject).mockReset();
    // The default is the empty state: nothing names an identity.
    vi.mocked(getProjectGitAuthor).mockReset();
    vi.mocked(getProjectGitAuthor).mockResolvedValue({ authorName: '', authorEmail: '' });
});

afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    appStore.selectedProject = null;
});

function makeConfig(): Config {
    return {
        workspace_dir: '/tmp/wt',
        database_path: '/tmp/db',
        version: '1.0.0',
        providers: [
            { id: 1, url: 'http://localhost:9999/v1', models: [{ name: 'model-a' }], concurrency: 1, max_requests_per_second: 0, stream_idle_seconds: 0 },
        ],
        worker_provider: '1',
        worker_model: 'model-a',
        utility_provider: '1',
        utility_model: 'model-a',
    };
}

function openProject(overrides: Partial<Project> = {}) {
    const project: Project = { id: 'proj-1', name: 'Atlas', path: '/tmp/atlas', created_at: '', updated_at: '', ...overrides };
    appStore.projects = [project];
    appStore.selectedProject = project;
    return project;
}

async function renderSettings(container: HTMLElement) {
    await waitFor(() => expect(container.querySelector('button.tab-btn')).toBeTruthy(), { timeout: 1000 });
    return Array.from(container.querySelectorAll('button.tab-btn')).map((b) => b.textContent?.trim());
}

async function openProjectTab(container: HTMLElement) {
    await renderSettings(container);
    const tabs = Array.from(container.querySelectorAll('button.tab-btn'));
    fireEvent.click(tabs.find((b) => b.textContent?.trim() === PROJECT_TAB)!);
    await waitFor(() => expect(container.querySelector(TRAILER_TOGGLE)).toBeTruthy(), { timeout: 1000 });
}

describe('Settings project tab', () => {
    it('names no project tab while no project is open', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        appStore.selectedProject = null;
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });

        expect(await renderSettings(container)).not.toContain(PROJECT_TAB);
    });

    it('puts the project tab ahead of Task and keeps the whole name on the element', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ name: 'atlas-platform-services' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });

        const tabs = await renderSettings(container);
        expect(tabs.indexOf('atlas-platform-services')).toBeLessThan(tabs.indexOf('Task'));
        // The tab truncates in CSS, so the full name stays on the element; the icon adds only the
        // whitespace inside its own `<svg>`.
        const projectTab = container.querySelector<HTMLButtonElement>('button.tab-btn-project')!;
        expect(projectTab.textContent?.trim()).toBe('atlas-platform-services');
        expect(projectTab.getAttribute('title')).toBe('atlas-platform-services');
        expect(projectTab.querySelector('.tab-icon svg')).toBeTruthy();
    });

    it('reads a project row that never answered as off', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject();
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        expect(container.querySelector(TRAILER_TOGGLE)?.getAttribute('aria-checked')).toBe('false');
    });

    it('reads a project row that said yes as on', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ commit_assisted_by: true });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        expect(container.querySelector(TRAILER_TOGGLE)?.getAttribute('aria-checked')).toBe('true');
    });

    it('writes the project row the answer was changed on', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject({ commit_assisted_by: false }));
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        expect(container.querySelector(TRAILER_TOGGLE)?.getAttribute('aria-checked')).toBe('false');

        fireEvent.click(container.querySelector(TRAILER_TOGGLE)!);
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(vi.mocked(updateProject).mock.calls[0]).toEqual(['proj-1', { commit_assisted_by: true }]);
        expect(appStore.selectedProject?.commit_assisted_by).toBe(true);
    });

    it('sends no project write when the row was never touched', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject({ commit_assisted_by: false }));
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateConfig).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(updateProject).not.toHaveBeenCalled();
    });

    it('reads the line the open row wrote for itself', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ commit_assisted_by: true, commit_assisted_by_line: 'Assisted-by: MyTool:v2' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        expect((container.querySelector(LINE_INPUT) as HTMLInputElement).value).toBe('Assisted-by: MyTool:v2');
    });

    it('shows the prefill the server writes where the line was left blank', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ commit_assisted_by: true });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        // The placeholder mirrors buildAssistedBy (backend/exec/context.go); a blank answer is that line.
        expect((container.querySelector(LINE_INPUT) as HTMLInputElement).placeholder).toBe('Assisted-by: MIKE:<model>');
        expect((container.querySelector(LINE_INPUT) as HTMLInputElement).value).toBe('');
    });

    it('keeps the line shut while the trailer is not owed', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ commit_assisted_by: false, commit_assisted_by_line: 'Assisted-by: MyTool:v2' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        const line = container.querySelector(LINE_INPUT) as HTMLInputElement;
        expect(line.disabled).toBe(true);
        expect(line.value).toBe('Assisted-by: MyTool:v2');

        fireEvent.click(container.querySelector(TRAILER_TOGGLE)!);
        await waitFor(() => expect(line.disabled).toBe(false), { timeout: 1000 });
    });

    it('writes only the line that was typed', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject({ commit_assisted_by: true }));
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(LINE_INPUT)!, { target: { value: 'Co-authored-by: Jane <jane@example.com>' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(vi.mocked(updateProject).mock.calls[0]).toEqual(['proj-1', { commit_assisted_by_line: 'Co-authored-by: Jane <jane@example.com>' }]);
        expect(appStore.selectedProject?.commit_assisted_by_line).toBe('Co-authored-by: Jane <jane@example.com>');
    });

    it('writes the empty value a cleared line leaves behind', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject({ commit_assisted_by: true, commit_assisted_by_line: 'Assisted-by: MyTool:v2' }));
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(LINE_INPUT)!, { target: { value: '' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(vi.mocked(updateProject).mock.calls[0]).toEqual(['proj-1', { commit_assisted_by_line: '' }]);
        expect(appStore.selectedProject?.commit_assisted_by_line).toBe('');
    });

    it('reads a line padded by the form as the line the row already holds', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ commit_assisted_by: true, commit_assisted_by_line: 'Assisted-by: MyTool:v2' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(LINE_INPUT)!, { target: { value: '  Assisted-by: MyTool:v2  ' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateConfig).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(updateProject).not.toHaveBeenCalled();
    });

    it('reads the commit identity the open row names', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ git_author_name: 'Ada Lovelace', git_author_email: 'ada@example.com' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        expect((container.querySelector(NAME_INPUT) as HTMLInputElement).value).toBe('Ada Lovelace');
        expect((container.querySelector(EMAIL_INPUT) as HTMLInputElement).value).toBe('ada@example.com');
    });

    it('writes only the identity half that was typed', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject());
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(NAME_INPUT)!, { target: { value: 'Ada Lovelace' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(vi.mocked(updateProject).mock.calls[0]).toEqual(['proj-1', { git_author_name: 'Ada Lovelace' }]);
        expect(appStore.selectedProject?.git_author_name).toBe('Ada Lovelace');
        // The address was never typed, so the row keeps the answer it had — which here is none.
        expect(appStore.selectedProject?.git_author_email).toBeUndefined();
    });

    it('writes the empty value a cleared address leaves behind', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject({ git_author_email: 'ada@example.com' }));
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(EMAIL_INPUT)!, { target: { value: '' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(vi.mocked(updateProject).mock.calls[0]).toEqual(['proj-1', { git_author_email: '' }]);
        expect(appStore.selectedProject?.git_author_email).toBe('');
    });

    it('previews the identity the server would commit as', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject();
        vi.mocked(getProjectGitAuthor).mockResolvedValue({ authorName: 'Ada Lovelace', authorEmail: 'ada@example.com' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        await waitFor(() => expect(getProjectGitAuthor).toHaveBeenCalledWith('proj-1'), { timeout: 1000 });
        expect((container.querySelector(NAME_INPUT) as HTMLInputElement).placeholder).toBe('Ada Lovelace');
        expect((container.querySelector(EMAIL_INPUT) as HTMLInputElement).placeholder).toBe('ada@example.com');
        // A preview is not an answer: the row still names no identity.
        expect((container.querySelector(NAME_INPUT) as HTMLInputElement).value).toBe('');
    });

    it('names the empty state where no identity is configured', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject();
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        await waitFor(() => expect(getProjectGitAuthor).toHaveBeenCalledWith('proj-1'), { timeout: 1000 });
        expect((container.querySelector(NAME_INPUT) as HTMLInputElement).placeholder).toBe(t('settings.project.gitAuthorUnset'));
        expect((container.querySelector(EMAIL_INPUT) as HTMLInputElement).placeholder).toBe(t('settings.project.gitAuthorUnset'));
    });

    it('re-reads the preview once a Save has moved an identity half', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        vi.mocked(updateProject).mockResolvedValue(openProject());
        vi.mocked(getProjectGitAuthor).mockResolvedValue({ authorName: 'Ada Lovelace', authorEmail: 'ada@example.com' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);
        await waitFor(() => expect(getProjectGitAuthor).toHaveBeenCalledTimes(1), { timeout: 1000 });

        fireEvent.input(container.querySelector(NAME_INPUT)!, { target: { value: 'Ada Lovelace' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateProject).toHaveBeenCalledTimes(1), { timeout: 1000 });

        // A row that names a name changes what the blank email falls back to.
        await waitFor(() => expect(getProjectGitAuthor).toHaveBeenCalledTimes(2), { timeout: 1000 });
    });

    it('reads a name padded by the form as the name the row already holds', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        openProject({ git_author_name: 'Ada Lovelace' });
        const { container } = render(ConfigModal, { props: { config: makeConfig(), onClose: vi.fn(), onSaved: vi.fn() } });
        await openProjectTab(container);

        fireEvent.input(container.querySelector(NAME_INPUT)!, { target: { value: '  Ada Lovelace  ' } });
        fireEvent.click(container.querySelector('button[title="Save settings"]')!);
        await waitFor(() => expect(updateConfig).toHaveBeenCalledTimes(1), { timeout: 1000 });

        expect(updateProject).not.toHaveBeenCalled();
    });
});
