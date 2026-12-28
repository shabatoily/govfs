import { fireEvent, render, screen } from '@testing-library/svelte';
import { afterEach, describe, expect, it, vi } from 'vitest';
import AdminStatus from './AdminStatus.svelte';

describe('AdminStatus Component', () => {
    afterEach(() => vi.unstubAllGlobals());

    const status = {
        users: 1,
        openDrives: 3,
        openDriveDetails: [
            { userId: 'user-1', driveId: 'badger-1', driver: 'badger', inUse: true },
            { userId: 'user-2', driveId: 'bolt-1', driver: 'bbolt', inUse: false },
            { userId: 'user-3', driveId: 'local-1', driver: 'localstorage', inUse: false },
        ],
        system: { items: 2, size: 3 },
    };

    it('shows open drives with common columns', async () => {
        vi.stubGlobal('fetch', vi.fn(async (input: string) => ({
            ok: input === '/admin/status',
            json: async () => status,
        })));

        render(AdminStatus);

        expect(await screen.findByText('bbolt')).toBeInTheDocument();
        expect(screen.getByText('localstorage')).toBeInTheDocument();
        expect(screen.getByText('badger')).toBeInTheDocument();
        expect(screen.queryByText('Badger diagnostics')).not.toBeInTheDocument();
        expect(screen.queryByRole('columnheader', { name: 'In use' })).not.toBeInTheDocument();
    });

    it('pages through the latest events and can open raw entries', async () => {
        const first = '/admin/events?page=1&pageSize=20';
        const second = '/admin/events?page=2&pageSize=20';
        const raw = '/admin/system/entries?page=1&pageSize=20';
        const responses = {
            '/admin/status': status,
            [first]: {
                items: [
                    { id: 'new', username: 'alice', action: 'auth.login', status: 200, createdAt: '2026-12-28T12:00:00Z' },
                    { id: 'previous', username: 'bob', action: 'vfs.create', status: 201, createdAt: '2026-12-28T11:00:00Z' },
                ],
                page: 1,
                total: 21,
            },
            [second]: {
                items: [{ id: 'old', username: 'bob', action: 'vfs.delete', status: 204, createdAt: '2026-12-28T10:00:00Z' }],
                page: 2,
                total: 21,
            },
            [raw]: {
                items: [{ key: 'user:alice', kind: 'user', value: { username: 'alice' } }],
                page: 1,
                total: 1,
            },
        };
        const fetchMock = vi.fn(async (input: string) => ({
            ok: input in responses,
            json: async () => responses[input as keyof typeof responses],
        }));
        vi.stubGlobal('fetch', fetchMock);

        render(AdminStatus);

        const summary = await screen.findByText('System DB details');
        expect(fetchMock).not.toHaveBeenCalledWith(first);
        await fireEvent.click(summary);
        await screen.findByText('alice · auth.login');
        expect([...summary.closest('details')!.querySelectorAll('time')].map(time => time.dateTime))
            .toEqual(['2026-12-28T12:00:00Z', '2026-12-28T11:00:00Z']);

        await fireEvent.click(screen.getByRole('button', { name: 'Next' }));
        expect(await screen.findByText('bob · vfs.delete')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled();

        await fireEvent.click(screen.getByRole('button', { name: 'Raw entries' }));
        expect(await screen.findByText('user:alice')).toBeInTheDocument();
        expect(screen.getByText('1 keys · page 1')).toBeInTheDocument();
        for (const route of [first, second, raw]) {
            expect(fetchMock).toHaveBeenCalledWith(route);
        }
    });
});
