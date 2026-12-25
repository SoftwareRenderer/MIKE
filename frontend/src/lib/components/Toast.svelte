<script lang="ts">
    import { dialogStore } from '$lib/stores';

    // The store owns the lifetime: `showToast` already schedules its own clearing after
    // TOAST_DURATION_MS, so a second timer here would only be able to disagree with it.
    let toast = $derived(dialogStore.toast);
</script>

{#if toast}
    <div class={["toast", (toast.type === 'error') && 'error', (toast.type === 'success') && 'success']} role="alert">
        {toast.message}
        {#if toast.action}
            <button
                type="button"
                class="toast-action"
                onclick={() => {
                    // Read the action before the dismissal: `toast` is derived from the store, and the
                    // dismissal takes this node's own props away with it.
                    const run = toast.action?.run;
                    dialogStore.dismissToast();
                    run?.();
                }}
            >{toast.action.label}</button>
        {/if}
    </div>
{/if}

<style>
    /* Above every dialog: a fault the user has to see must not be hidden by the dialog that
       raised it. Nothing the app itself opens belongs above this. */
    .toast {
        position: fixed;
        bottom: 24px;
        left: 50%;
        transform: translateX(-50%);
        color: var(--color-text-primary);
        padding: 10px 20px;
        border-radius: var(--radius-md);
        font-size: var(--text-base);
        z-index: var(--z-toast);
        box-shadow: var(--shadow-popover);
        animation: slide-up var(--dur-md) ease-out;
        max-width: 90vw;
        text-align: center;
    }
    .toast.error {
        background: var(--color-status-red-dark);
    }
    .toast.success {
        background: var(--color-status-green);
    }

    /* The Undo a toast can offer. It is the only thing in a toast that answers to a click, and it wears the
       toast's own colour rather than a button's. */
    .toast-action {
        margin-left: 12px;
        background: none;
        border: none;
        padding: 0 2px;
        font: inherit;
        font-weight: 600;
        color: inherit;
        text-decoration: underline;
        text-underline-offset: 2px;
        cursor: pointer;
        white-space: nowrap;
    }
    .toast-action:hover {
        text-decoration-thickness: 2px;
    }
    @keyframes slide-up {
        from {
            opacity: 0;
            transform: translateX(-50%) translateY(12px);
        }
        to {
            opacity: 1;
            transform: translateX(-50%) translateY(0);
        }
    }
</style>
