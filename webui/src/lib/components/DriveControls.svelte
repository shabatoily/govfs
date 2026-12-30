<script lang="ts">
    import { appState, type Drive } from "../state.svelte";

    let { onSelect }: { onSelect: (id?: string) => void } = $props();
    let mode = $state<"create" | "rename" | null>(null);
    let name = $state("");
    let driver = $state("");
    let busy = $state(false);
    let error = $state("");
    const orderedDrives = $derived([...appState.drives].sort((a, b) => {
        // UTC 타임스탬프의 Z를 제외하고 비교해 밀리초보다 작은 단위도 구분합니다.
        const first = a.createdAt.slice(0, -1);
        const second = b.createdAt.slice(0, -1);
        return first < second ? -1 : first > second ? 1 : a.id.localeCompare(b.id);
    }));
    const selected = $derived(appState.drives.find(drive => drive.id === appState.driveId));

    function openForm(next: "create" | "rename") {
        mode = next;
        name = next === "rename" ? selected?.name ?? "" : "";
        driver = "";
        error = "";
    }

    async function save() {
        if (busy || !mode || !name.trim()) return;
        const creating = mode === "create";
        const action = creating ? "create" : "rename";
        busy = true;
        error = "";
        try {
            const response = await fetch(creating ? "/drives" : `/drives/${appState.driveId}`, {
                method: creating ? "POST" : "PATCH",
                headers: { "Content-Type": "application/json" },
                body: JSON.stringify(creating ? { name: name.trim(), driver } : { name: name.trim() }),
            });
            if (!response.ok) {
                if (response.status === 409) {
                    throw new Error(creating ? "The name is already in use or the drive limit was reached." : "The name is already in use.");
                }
                if (creating && response.status === 400) {
                    throw new Error("Check the drive name and choose a storage engine allowed by the server.");
                }
                throw new Error(`Failed to ${action} drive (${response.status}).`);
            }
            const drive: Drive = await response.json();
            appState.drives = creating
                ? [...appState.drives, drive]
                : appState.drives.map(item => item.id === drive.id ? drive : item);
            mode = null;
        } catch (cause) {
            error = cause instanceof Error ? cause.message : `Failed to ${action} drive.`;
        } finally {
            busy = false;
        }
    }

    async function remove() {
        const drive = selected;
        if (busy || !drive || drive.id === appState.defaultDriveId) return;
        if (!confirm(`Permanently delete "${drive.name}" and all its files?`)) return;
        busy = true;
        error = "";
        try {
            const response = await fetch(`/drives/${drive.id}`, { method: "DELETE" });
            if (!response.ok) throw new Error(`Failed to delete drive (${response.status}).`);
            onSelect();
        } catch (cause) {
            error = cause instanceof Error ? cause.message : "Failed to delete drive.";
        } finally {
            busy = false;
        }
    }
</script>

<div class="shrink-0">
    <div class="flex min-h-12 flex-wrap items-center gap-2 border-b border-gray-700 px-2 py-1.5">
        <label class="flex min-w-0 items-center gap-2">
            Drive
            <select class="min-w-0 rounded border border-gray-700 bg-gray-900 px-2 py-1"
                value={appState.driveId} disabled={busy} onchange={(event) => onSelect(event.currentTarget.value)}>
                {#each orderedDrives as drive (drive.id)}
                    <option value={drive.id}>{drive.name} ({drive.driver})</option>
                {/each}
            </select>
        </label>
        <button class="rounded bg-gray-800 px-2 py-1 text-sm hover:bg-gray-700" disabled={busy}
            onclick={() => openForm("create")}>Add drive</button>
        <button class="rounded bg-gray-800 px-2 py-1 text-sm hover:bg-gray-700 disabled:opacity-50" disabled={busy || !selected}
            onclick={() => openForm("rename")}>Rename</button>
        <button class="rounded px-2 py-1 text-sm text-red-300 hover:bg-gray-800 disabled:opacity-50"
            disabled={busy || !selected || selected.id === appState.defaultDriveId}
            title={selected?.id === appState.defaultDriveId ? "The default drive cannot be deleted" : undefined}
            onclick={remove}>Delete drive</button>
    </div>

    {#if mode}
        <form class="flex flex-wrap items-end gap-2 border-b border-gray-700 p-2" onsubmit={(event) => { event.preventDefault(); void save(); }}>
            <label class="grid gap-1 text-sm">
                Drive name
                <input class="rounded border border-gray-700 bg-gray-900 px-2 py-1" required bind:value={name} disabled={busy} />
            </label>
            {#if mode === "create"}
                <label class="grid gap-1 text-sm">
                    Storage engine
                    <select class="rounded border border-gray-700 bg-gray-900 px-2 py-1" required bind:value={driver} disabled={busy}>
                        <option value="" disabled>Select an engine</option>
                        <option value="bbolt">bbolt</option>
                        <option value="badger">BadgerDB</option>
                        <option value="localstorage">LocalStorage</option>
                    </select>
                </label>
            {/if}
            <button type="submit" class="rounded bg-blue-600 px-3 py-1 text-sm text-white disabled:opacity-50"
                disabled={busy || !name.trim() || (mode === "create" && !driver)}>{mode === "create" ? "Create drive" : "Save name"}</button>
            <button type="button" class="rounded px-2 py-1 text-sm hover:bg-gray-800" disabled={busy}
                onclick={() => { mode = null; error = ""; }}>Cancel</button>
        </form>
    {/if}
    {#if error}<p class="px-2 py-1.5 text-sm text-red-300" role="alert">{error}</p>{/if}
</div>
