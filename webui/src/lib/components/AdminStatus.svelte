<script lang="ts">
    import { onMount } from "svelte";

    interface Status {
        users: number;
        openDrives: number;
        system: { items: number; size: number };
        openDriveDetails?: OpenDrive[];
    }

    interface OpenDrive {
        userId: string;
        driveId: string;
        driver: string;
    }

    interface UserEvent {
        id: string;
        username: string;
        action: string;
        status: number;
        createdAt: string;
    }

    interface SystemEntry {
        key: string;
        kind: string;
        value: unknown;
    }

    interface Page<T> {
        items: T[];
        page: number;
        total: number;
    }

    let status = $state<Status | null>(null);
    let diagnostics = $state<Record<string, unknown>>({});
    let error = $state("");
    type EntryView = "events" | "entries";

    let entryView = $state<EntryView>("events");
    let events = $state<UserEvent[]>([]);
    let entries = $state<SystemEntry[]>([]);
    let entriesLoading = $state(false);
    let entriesError = $state("");
    let entryPage = $state(1);
    let entryTotal = $state(0);
    const entryPageSize = 20;

    async function optionalJSON(path: string) {
        const res = await fetch(path);
        return res.ok ? await res.json() : "Unavailable";
    }

    async function load() {
        const res = await fetch("/admin/status");
        if (!res.ok) throw new Error(await res.text());
        status = await res.json();
        const [config, routes, variables] = await Promise.all([
            optionalJSON("/config"),
            optionalJSON("/routes"),
            optionalJSON("/debug/vars"),
        ]);
        diagnostics = { config, routes, variables };
    }

    function formatBytes(value: number) {
        if (value < 1024) return `${value} B`;
        if (value < 1024 * 1024) return `${(value / 1024).toFixed(2)} KiB`;
        return `${(value / 1024 / 1024).toFixed(2)} MiB`;
    }

    async function loadEntries(page: number, view = entryView) {
        if (entriesLoading) return;
        entriesLoading = true;
        entriesError = "";
        const path = view === "events" ? "/admin/events" : "/admin/system/entries";
        try {
            const res = await fetch(`${path}?page=${page}&pageSize=${entryPageSize}`);
            if (!res.ok) throw new Error(await res.text());
            const data: Page<UserEvent | SystemEntry> = await res.json();
            if (view === "events") {
                events = data.items as UserEvent[];
            } else {
                entries = data.items as SystemEntry[];
            }
            entryView = view;
            entryPage = data.page;
            entryTotal = data.total;
        } catch (e) {
            entriesError = e instanceof Error ? e.message : "Failed to load system database details.";
        } finally {
            entriesLoading = false;
        }
    }

    onMount(() => load().catch((e) => error = e.message));
</script>

<div class="h-full overflow-auto bg-gray-800 p-6">
    <div class="mx-auto max-w-5xl">
        <h2 class="mb-5 text-xl font-bold text-white">Server status</h2>
        {#if error}<p class="mb-3 text-sm text-red-300">{error}</p>{/if}
        {#if status}
            <div class="grid grid-cols-4 gap-3 mb-5">
                <div class="rounded bg-gray-900 p-3">Users<br /><strong>{status.users}</strong></div>
                <div class="rounded bg-gray-900 p-3">Open drives<br /><strong>{status.openDrives}</strong></div>
                <div class="rounded bg-gray-900 p-3">System items<br /><strong>{status.system.items}</strong></div>
                <div class="rounded bg-gray-900 p-3">System size<br /><strong>{formatBytes(status.system.size)}</strong></div>
            </div>
            <section class="mb-5 overflow-hidden rounded bg-gray-900 text-sm">
                <h3 class="p-3 font-semibold text-white">Open drives</h3>
                {#if status.openDriveDetails?.length}
                    <div class="overflow-auto">
                        <table class="w-full text-left">
                            <thead class="text-gray-400">
                                <tr>
                                    <th class="p-3">User ID</th>
                                    <th class="p-3">Drive ID</th>
                                    <th class="p-3">Engine</th>
                                </tr>
                            </thead>
                            <tbody>
                                {#each status.openDriveDetails as drive (drive.driveId)}
                                    <tr class="border-t border-gray-700">
                                        <td class="p-3 font-mono text-xs">{drive.userId}</td>
                                        <td class="p-3 font-mono text-xs">{drive.driveId}</td>
                                        <td class="p-3">{drive.driver}</td>
                                    </tr>
                                {/each}
                            </tbody>
                        </table>
                    </div>
                {:else}
                    <p class="px-3 pb-3 text-gray-400">
                        {status.openDriveDetails ? "No open drives" : "Open drive details are unavailable on this server"}
                    </p>
                {/if}
            </section>
            <details class="mb-5 overflow-hidden rounded bg-gray-900 text-sm"
                ontoggle={(event) => {
                    if (event.currentTarget.open) void loadEntries(1);
                }}>
                <summary class="cursor-pointer p-3 font-semibold text-white">System DB details</summary>
                <div class="flex gap-3 px-3 pb-3">
                    <button aria-pressed={entryView === "events"} disabled={entriesLoading}
                        class="text-blue-300 aria-pressed:font-semibold aria-pressed:text-white"
                        onclick={() => loadEntries(1, "events")}>Event log</button>
                    <button aria-pressed={entryView === "entries"} disabled={entriesLoading}
                        class="text-blue-300 aria-pressed:font-semibold aria-pressed:text-white"
                        onclick={() => loadEntries(1, "entries")}>Raw entries</button>
                </div>
                {#if entriesError}<p class="px-3 pb-3 text-red-300" role="alert">{entriesError}</p>{/if}
                {#if entryView === "events"}
                    {#each events as event (event.id)}
                        <div class="flex flex-wrap gap-x-3 gap-y-1 border-t border-gray-700 px-3 py-2">
                            <time datetime={event.createdAt} class="text-gray-400">{new Date(event.createdAt).toLocaleString()}</time>
                            <span class="break-all">{event.username} · {event.action}</span>
                            <span class={["ml-auto", event.status >= 400 && "text-red-300"]}>{event.status}</span>
                        </div>
                    {:else}
                        {#if !entriesLoading && !entriesError}<p class="px-3 pb-3 text-gray-400">No events</p>{/if}
                    {/each}
                {:else}
                    {#each entries as entry (entry.key)}
                        <div class="border-t border-gray-700 p-3">
                            <div class="mb-1 flex gap-3"><span class="text-blue-300">{entry.kind}</span><code class="break-all">{entry.key}</code></div>
                            <pre class="overflow-auto text-xs text-gray-400">{JSON.stringify(entry.value, null, 2)}</pre>
                        </div>
                    {/each}
                {/if}
                <div class="flex items-center justify-end gap-3 p-3">
                    <span class="text-gray-400">{entryTotal} {entryView === "events" ? "events" : "keys"} · page {entryPage}</span>
                    <button class="text-blue-300 disabled:text-gray-600" disabled={entriesLoading || entryPage <= 1} onclick={() => loadEntries(entryPage - 1)}>Previous</button>
                    <button class="text-blue-300 disabled:text-gray-600" disabled={entriesLoading || entryPage * entryPageSize >= entryTotal} onclick={() => loadEntries(entryPage + 1)}>Next</button>
                </div>
            </details>
            <div class="flex gap-3 mb-3 text-sm">
                <a class="text-blue-300" href="/debug/pprof/" target="_blank">pprof</a>
                <a class="text-blue-300" href="/debug/vars" target="_blank">expvar</a>
                <a class="text-blue-300" href="/config" target="_blank">config</a>
                <a class="text-blue-300" href="/routes" target="_blank">routes</a>
            </div>
            {#each Object.entries(diagnostics) as [name, value]}
                <details class="mb-2 rounded bg-gray-900 p-3">
                    <summary class="cursor-pointer text-white">{name}</summary>
                    <pre class="mt-2 overflow-auto text-xs">{JSON.stringify(value, null, 2)}</pre>
                </details>
            {/each}
        {/if}
    </div>
</div>
