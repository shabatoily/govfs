import { fireEvent, render, screen } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import AdminStatus from './AdminStatus.svelte';

describe('AdminStatus Component', () => {
    afterEach(() => vi.unstubAllGlobals());

    it('should render open drives and Badger diagnostics', async () => {
        vi.stubGlobal('fetch', vi.fn(async (input: string) => ({
            ok: input === '/admin/status',
            json: async () => ({
                users: 1,
                openDrives: 3,
                openDriveDetails: [
                    { userId: 'user-1', driveId: 'badger-1', driver: 'badger', inUse: true },
                    { userId: 'user-2', driveId: 'bolt-1', driver: 'bbolt', inUse: false },
                    { userId: 'user-3', driveId: 'local-1', driver: 'localstorage', inUse: false },
                ],
                system: { items: 2, size: 3 },
                badgerDrives: [{
                    userId: 'user-1',
                    lsmSize: 1024 * 1024,
                    vlogSize: 2 * 1024 * 1024,
                    blockCacheMaxCost: 256 * 1024 * 1024,
                    indexCacheMaxCost: 100 * 1024 * 1024,
                }],
            }),
        })));

        render(AdminStatus);

        expect(await screen.findByText('bbolt')).toBeInTheDocument();
        expect(screen.getByText('localstorage')).toBeInTheDocument();
        expect(screen.getByText('badger')).toBeInTheDocument();
        expect(screen.getByText('1.00 MiB')).toBeInTheDocument();
        expect(screen.getByText('256.00 MiB')).toBeInTheDocument();
        expect(screen.getByText('100.00 MiB')).toBeInTheDocument();
        for (const name of ['Badger diagnostics', 'System DB details']) {
            const summary = screen.getByText(name);
            const section = summary.closest('details')!;
            expect(section.open).toBe(false);
            await fireEvent.click(summary);
            expect(section.open).toBe(true);
            await fireEvent.click(summary);
            expect(section.open).toBe(false);
        }
    });
});
