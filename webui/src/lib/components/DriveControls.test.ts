import { fireEvent, render, screen } from '@testing-library/svelte';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import DriveControls from './DriveControls.svelte';
import { appState } from '../state.svelte';

describe('Drive controls', () => {
    beforeEach(() => {
        appState.drives = [
            {
                id: 'extra', name: 'Extra', driver: 'badger', status: 'ready',
                createdAt: '2026-12-29T00:00:00.000000001Z', updatedAt: '2026-12-29T00:00:00.000000001Z',
            },
            {
                id: 'primary', name: 'Primary', driver: 'bbolt', status: 'ready',
                createdAt: '2026-12-29T00:00:00Z', updatedAt: '2026-12-29T00:00:00Z',
            },
        ];
        appState.defaultDriveId = 'primary';
        appState.driveId = 'extra';
    });
    afterEach(() => vi.unstubAllGlobals());

    it('adds a drive to the menu and renames the selected drive', async () => {
        const fetchMock = vi.fn()
            .mockResolvedValueOnce({
                ok: true, json: async () => ({
                    id: 'new', name: 'Files', driver: 'localstorage', status: 'ready',
                    createdAt: '2026-12-29T00:00:01Z', updatedAt: '2026-12-29T00:00:01Z',
                }),
            })
            .mockResolvedValueOnce({
                ok: true, json: async () => ({
                    ...appState.drives[0], name: 'Archive', updatedAt: '2026-12-29T00:00:02Z',
                }),
            });
        vi.stubGlobal('fetch', fetchMock);
        const onSelect = vi.fn();
        render(DriveControls, { onSelect });
        expect(screen.getAllByRole('option').map(option => option.textContent))
            .toEqual(['Primary (bbolt)', 'Extra (badger)']);

        await fireEvent.click(screen.getByRole('button', { name: 'Add drive' }));
        await fireEvent.input(screen.getByLabelText('Drive name'), { target: { value: 'Files' } });
        await fireEvent.change(screen.getByLabelText('Storage engine'), { target: { value: 'localstorage' } });
        await fireEvent.click(screen.getByRole('button', { name: 'Create drive' }));
        expect(await screen.findByRole('option', { name: 'Files (localstorage)' })).toBeInTheDocument();

        await fireEvent.click(screen.getByRole('button', { name: 'Rename' }));
        expect(screen.getByLabelText('Drive name')).toHaveValue('Extra');
        await fireEvent.input(screen.getByLabelText('Drive name'), { target: { value: 'Archive' } });
        await fireEvent.click(screen.getByRole('button', { name: 'Save name' }));
        expect(await screen.findByRole('option', { name: 'Archive (badger)' })).toBeInTheDocument();
        expect(screen.getAllByRole('option').map(option => option.textContent))
            .toEqual(['Primary (bbolt)', 'Archive (badger)', 'Files (localstorage)']);

        expect(fetchMock).toHaveBeenNthCalledWith(1, '/drives', expect.objectContaining({
            method: 'POST', body: JSON.stringify({ name: 'Files', driver: 'localstorage' }),
        }));
        expect(fetchMock).toHaveBeenNthCalledWith(2, '/drives/extra', expect.objectContaining({
            method: 'PATCH', body: JSON.stringify({ name: 'Archive' }),
        }));
        expect(onSelect).not.toHaveBeenCalled();
    });

    it('protects the default drive and confirms deletion of a different drive', async () => {
        const confirm = vi.fn().mockReturnValueOnce(false).mockReturnValueOnce(true);
        const fetchMock = vi.fn().mockResolvedValue({ ok: true });
        vi.stubGlobal('confirm', confirm);
        vi.stubGlobal('fetch', fetchMock);
        const onSelect = vi.fn();
        appState.driveId = 'primary';
        render(DriveControls, { onSelect });
        const remove = screen.getByRole('button', { name: 'Delete drive' });
        expect(remove).toBeDisabled();

        appState.driveId = 'extra';
        await fireEvent.click(remove);
        expect(fetchMock).not.toHaveBeenCalled();
        await fireEvent.click(remove);
        expect(fetchMock).toHaveBeenCalledWith('/drives/extra', { method: 'DELETE' });
        expect(onSelect).toHaveBeenCalledOnce();
    });
});
