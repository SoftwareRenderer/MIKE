import { appStore, dialogStore } from '$lib/stores';
import { t } from '$lib/i18n';
import type { DraftAttachment } from '$lib/storage';
import { useFileDropZone } from './use-file-drop-zone.svelte';
import {
    MAX_IMAGES,
    describeRejectedImages,
    readImageAttachments,
    readTextFile,
    sortTransferFiles,
    takeTransfer,
    type DecodeImage,
    type TransferBuckets,
} from '$lib/utils/attachments';

/**
 * The paste, drop and picker handling of one message input: a raster a provider can be shown
 * becomes an attachment, a text document is inlined where the cursor is, and anything else is
 * written into the task's own environment and named by path — including an image the tray cannot
 * hold, which reaches the task as a file.
 */
export interface ImageAttachmentsOptions {
    getTextarea: () => HTMLTextAreaElement | null | undefined;
    getValue: () => string;
    setValue: (value: string) => void;
    held: () => number;
    addImages: (accepted: DraftAttachment[]) => void;
    /**
     * Read as a closure, never as a value captured at construction: `projectId`/`taskId` are
     * props, and a surface can gain its task (or lose it) after this is built.
     */
    uploadFile?: (file: File) => Promise<string>;
    /** Defer a file until its task has a worktree. */
    deferFile?: (file: File) => void | Promise<void>;
    /** False where there is no task environment to write into (the create-task modal). */
    hasTask?: () => boolean;
    /**
     * Handed to `readImageAttachments`. The browser's decoder is the default; a test passes one that needs no
     * canvas.
     */
    decode?: DecodeImage;
}

export function useImageAttachments(options: ImageAttachmentsOptions) {
    function insert(text: string) {
        const value = options.getValue();
        const textarea = options.getTextarea();
        const start = textarea?.selectionStart ?? value.length;
        const end = textarea?.selectionEnd ?? value.length;
        options.setValue(value.slice(0, start) + text + value.slice(end));
        const caret = start + text.length;
        try {
            textarea?.setSelectionRange(caret, caret);
        } catch {
            // A field that lost focus has no selection to restore; the text still landed.
        }
    }

    function report(message: string) {
        dialogStore.showToast(message, 'error');
    }

    function deferredFileProblem(file: File): string | null {
        if (file.size === 0) return t('attachments.fileEmpty', { name: file.name });
        const limit = appStore.fileSizeLimitBytes;
        if (file.size > limit) {
            return t('attachments.fileTooLarge', { name: file.name, limit: Math.round(limit / (1024 * 1024)) });
        }
        return null;
    }

    async function takeImages(files: File[]): Promise<File[]> {
        // The server's ceiling, read at the gesture: an image over it has no upload path either, so both
        // refusals quote one number.
        const limit = appStore.fileSizeLimitBytes;
        const picked = await readImageAttachments(files, MAX_IMAGES - options.held(), options.decode, limit);
        if (options.deferFile) {
            const kept: typeof picked.asFiles = [];
            for (const entry of picked.asFiles) {
                const problem = deferredFileProblem(entry.file);
                if (problem) report(problem);
                else kept.push(entry);
            }
            picked.asFiles = kept;
        }
        if (picked.accepted.length > 0) options.addImages(picked.accepted);
        // Only say the bytes became a file when they can still land somewhere; with no task to write into,
        // takeFiles reports the refusal.
        const canUpload = !!options.uploadFile && !!options.hasTask?.();
        const problem = describeRejectedImages(picked, canUpload || !!options.deferFile, limit);
        if (problem) report(problem);
        return picked.asFiles.map(({ file }) => file);
    }

    async function takeTexts(files: File[]) {
        for (const file of files) {
            try {
                const { content, droppedBytes } = await readTextFile(file);
                insert(`\n\n${t('attachments.inlinedFile', { name: file.name })}\n\`\`\`\n${content}\n\`\`\`\n`);
                if (droppedBytes > 0) {
                    insert(`\n${t('attachments.truncatedText', { name: file.name, kb: Math.round(droppedBytes / 1024) })}\n`);
                }
            } catch (err) {
                console.error('Failed to read text document:', err);
                report(t('attachments.couldNotRead', { name: file.name }));
            }
        }
    }

    async function takeFiles(files: File[]) {
        if (options.deferFile) {
            for (const file of files) {
                const problem = deferredFileProblem(file);
                if (problem) {
                    report(problem);
                    continue;
                }
                try {
                    await options.deferFile(file);
                } catch (err) {
                    console.error('Failed to keep file for the new task:', err);
                    report(err instanceof Error && err.message ? err.message : t('attachments.deferFailed', { name: file.name }));
                }
            }
            return;
        }
        if (!options.uploadFile || !options.hasTask?.()) {
            report(t('attachments.fileNeedsTask', { count: files.length }));
            return;
        }
        for (const file of files) {
            try {
                insert(`\n\n${t('attachments.uploadedFile', { name: file.name, path: await options.uploadFile(file) })}\n`);
            } catch (err) {
                console.error('Failed to upload file:', err);
                report(err instanceof Error && err.message ? err.message : t('attachments.uploadFailed', { name: file.name }));
            }
        }
    }

    async function intake(buckets: TransferBuckets) {
        const fallback = buckets.images.length > 0 ? await takeImages(buckets.images) : [];
        if (buckets.texts.length > 0) await takeTexts(buckets.texts);
        const files = [...buckets.files, ...fallback];
        if (files.length > 0) await takeFiles(files);
    }

    function handlePaste(e: ClipboardEvent) {
        const taken = takeTransfer(e);
        if (!taken) return;
        void intake(taken);
    }

    function handlePicked(e: Event) {
        const input = e.target as HTMLInputElement;
        const files = Array.from(input.files ?? []);
        // A value left behind means picking the same file twice sends change once.
        input.value = '';
        if (files.length === 0) return;
        void intake(sortTransferFiles(files));
    }

    const dropZone = useFileDropZone((e) => {
        const taken = takeTransfer(e);
        if (!taken) return;
        void intake(taken);
    });
    const { handleDragEnter, handleDragOver, handleDragLeave, handleDrop } = dropZone;

    return {
        get isOver() {
            return dropZone.isOver;
        },
        insert,
        handlePaste,
        handlePicked,
        handleDragEnter,
        handleDragOver,
        handleDragLeave,
        handleDrop,
    };
}
