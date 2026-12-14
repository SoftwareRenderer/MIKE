// Barrel exports — the domain functions are reachable via `$lib/api`; domain modules live
// in ./projects, ./tasks, ./git and their siblings.
//
// The fetch primitives under this barrel (`apiFetch`, `apiError`, `API_BASE`, `isAborted`) and the CSRF
// token behind them are not re-exported, so a component cannot hand-roll a fetch or its header block.
// `npm run check:fetch` is what keeps that promise: scripts/check-fetch.sh fails on a `fetch(` anywhere
// else, with one named exemption.

export { generateId, setCsrfToken } from './helpers';

export { isFromCache } from './cache';

export {
    getOfflineStatus,
    setOfflineStatus,
    onQueueChanged,
    onQueueFlushed,
    loadQueue,
    clearQueue,
    adoptQueue,
    enqueueAction,
    isTransientError,
    getQueuedTaskIds,
    getQueuedDeleteTaskIds,
    getQueuedSends,
    getRefusedSends,
    getDroppedTaskIds,
    getDroppedActions,
    flushQueueNow,
    waitForFlush,
    applyQueuedActionsToBoard,
} from './queue';

// The send result is declared with the send call itself, which the queue replays.
export type { SendResult } from './raw/tasks';

export {
    getProject,
    getProjects,
    getCachedProjects,
    getProjectCounts,
    getProjectStats,
    resetProjectStats,
    createProject,
    createProjectFolder,
    cloneProject,
    CloneFailure,
    updateProject,
    deleteProject,
    getBoard,
} from './projects';

// A sandbox build is a progress stream, never a queued write, so it lives under ./raw/.
export { buildSandboxImageStream, watchSandboxImageBuild, cancelSandboxImageBuild } from './raw/projects';
export type { SandboxImageStatus } from './raw/projects';

export {
    createTask,
    getTask,
    getTaskSync,
    updateTask,
    deleteTask,
    moveTask,
    dismissMemoryAlert,
    commitAndDone,
    clearDoneTasks,
    initTask,
    startTask,
    startSubtask,
    stopTask,
    prioritizeTask,
    resumeTask,
    summarizeTask,
    compactTask,
} from './tasks';

export {
    sendTaskMessage,
    getTaskMessages,
    getTaskMessageHead,
    readCachedWindow,
    MESSAGE_JUMP_LIMIT,
    getTaskTurns,
    getTaskMessageFull,
    deleteTaskMessagesAfter,
    deleteTaskMessage,
    checkMessageDelete,
    updateTaskMessage,
} from './tasks';

// A window is what a screen holds of a conversation, so the view that reads one names what it got.
export type { MessageWindow } from './tasks';

export {
    getTaskThreads,
    switchTaskThread,
    forkTaskThread,
} from './threads';

export {
    getConfig,
    getCachedConfig,
    updateConfig,
    testConnection,
    fetchModels,
} from './config';

export {
    getTaskDiff,
    getTaskCommits,
    getDiffFile,
    stageTaskPaths,
    getGitLogFull,
    getCommitDiffFiles,
    getProjectDiffFiles,
    getProjectDiffFile,
    toDiffFiles,
    getLocalBranches,
    getSwitchableBranches,
    checkoutBranch,
    getGitStatus,
    getProjectGitAuthor,
    getProjectGitRemote,
    stageProjectPaths,
    commitProject,
    discardProjectPaths,
    revertProjectBlocks,
    revertProjectUndo,
    pullProject,
    pushProject,
    fetchProjectRemote,
    getTaskGitLog,
    getTaskCommitDiffFiles,
} from './git';
export type { TaskDiff, TaskDiffOptions, GitBatchResult, HeldBranch, RevertResult } from './git';

export { createAppStream } from './stream';
export type { AppStream } from './stream';

export { createTerminal, createProjectTerminal, isTerminalStale } from './terminal';

export { uploadTaskFile } from './task-upload';

export {
    listFsDirectory,
    imageFileURL,
    readFsFile,
    readFsArchive,
    readFsArchiveEntry,
    FsReadRefused,
    writeFsFile,
    createFsDirectory,
    initGitRepository,
    searchFsPaths,
    downloadURL,
    statFsPaths,
    getHomeDirectory,
    resolveHomeDirectory,
} from './fs';
export type { FsEntry, FsArchiveEntry, FsArchiveListing, FsStatRow, FsSearchResult } from './fs';
export { deleteFsPaths, copyFsPaths, moveFsPaths, renameFsPath } from './fs-ops';
export type { FsOpsResult } from './fs-ops';

export {
    checkSession,
    logout,
    registerPasskeyWithCode,
    signInWithPasskey,
    signInWithPairingCode,
    isPasskeyCancelled,
    listPasskeys,
    renamePasskey,
    revokePasskey,
    mintPairingCode,
    revokePairingCodes,
    // The certificate a device installs to trust this address: a link target, not a fetch.
    CA_DOWNLOAD,
} from './auth';
export type { SessionAnswer } from './auth';

export {
    listSessions,
    revokeSession,
    revokeOtherSessions,
} from './sessions';

export {
    listAPITokens,
    createAPIToken,
    revokeAPIToken,
} from './tokens';

export {
    listExtensions,
    listLocalExtensions,
    updateExtension,
    updateExtensionImage,
    deleteExtension,
    setExtensionEnabled,
    setDependencyCache,
    setAgentMount,
    getRegistryIndex,
    installExtension,
    installLocalExtension,
    checkUpdates,
    testExtensionUrl,
    scaffoldExtension,
    reloadExtensionVersion,
} from './extensions';

export type { ExtensionUrlProbe } from './extensions';

export { testMCPServer } from './mcp';
