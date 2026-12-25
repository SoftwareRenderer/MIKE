import { forgetDeletedTask, type ForgetTaskExplorer } from '$lib/storage';

let optionsProvider: () => ForgetTaskExplorer = () => ({});

/** Supply workspace and mounted-editor paths for deletion cleanup. */
export function configureTaskDeletion(options: () => ForgetTaskExplorer): void {
    optionsProvider = options;
}

/** Clean one task after the server's `task_deleted` frame confirms its deletion. */
export async function cleanupDeletedTask(projectId: string, taskId: string): Promise<void> {
    await forgetDeletedTask(projectId, taskId, optionsProvider());
}
