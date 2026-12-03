/**
 * WsConnectionStore says whether the app-level stream (`/api/stream`) is up right now. The flag follows
 * the socket, not the banner's grace period in `reconnect-banner.svelte.ts`, so a write the socket
 * cannot carry is held whether or not a bar was ever drawn. Written only by `onConnected` there — a
 * reader must never set it. Consumers such as `TaskChat` react to the false→true edge to refresh data
 * that changed while the connection was down; the value at mount is not that edge.
 */
class WsConnectionStore {
    private connectedNow = $state(false);

    get connected(): boolean {
        return this.connectedNow;
    }

    set(connected: boolean): void {
        this.connectedNow = connected;
    }
}

export const connectionStore = new WsConnectionStore();
