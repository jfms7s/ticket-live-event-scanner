// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as client from '../api/client';
import { makeHubStatus, makeWatch } from '../testing/fixtures';
import { WatchesPage } from './WatchesPage';

vi.mock('../api/client');

beforeEach(() => {
  vi.mocked(client.fetchWatches).mockResolvedValue([
    makeWatch({ slug: 'hub-a-1', label: 'Hub A', enabled: true }),
    makeWatch({ slug: 'hub-b-2', label: '', enabled: false }),
  ]);
  vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus({ hub_slug: 'hub-a-1', upcoming_sessions: 1 })], runs: [] });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('WatchesPage', () => {
  it('shows a loading row, then the watches with their last run', async () => {
    render(<WatchesPage />);
    expect(screen.getByText('Loading watches...')).toBeTruthy();
    const link = await screen.findByRole('link', { name: 'Hub A' });
    expect(link.getAttribute('href')).toBe('https://www.ticketline.pt/evento/hub-a-1');
    expect(screen.getByText('1 upcoming session')).toBeTruthy();
    expect(screen.getByText('hub-b')).toBeTruthy();
    expect(screen.getByText('Disabled')).toBeTruthy();
    expect((screen.getByLabelText('Scrape Hub A') as HTMLInputElement).checked).toBe(true);
    expect((screen.getByLabelText('Scrape hub-b') as HTMLInputElement).checked).toBe(false);
  });

  it('shows an empty state', async () => {
    vi.mocked(client.fetchWatches).mockResolvedValue([]);
    render(<WatchesPage />);
    await screen.findByText('No watches yet. Add a hub page above.');
  });

  it('still lists watches when the run log fails', async () => {
    vi.mocked(client.fetchRuns).mockRejectedValue(new Error('down'));
    render(<WatchesPage />);
    await screen.findByRole('link', { name: 'Hub A' });
    expect(screen.getByText('Not scraped yet')).toBeTruthy();
    expect(screen.queryByText(/Failed to fetch watches/)).toBeNull();
  });

  it('shows an error banner when the list fails, and dismisses it', async () => {
    vi.mocked(client.fetchWatches).mockRejectedValue(new Error('API error: 500'));
    render(<WatchesPage />);
    await screen.findByText('Failed to fetch watches: API error: 500');
    await userEvent.click(screen.getByRole('button', { name: '×' }));
    expect(screen.queryByText(/Failed to fetch watches/)).toBeNull();
  });

  it('adds a watch, clears the form and reloads the list', async () => {
    vi.mocked(client.addWatch).mockResolvedValue(makeWatch());
    render(<WatchesPage />);
    await screen.findByRole('link', { name: 'Hub A' });
    const submit = screen.getByRole('button', { name: 'Add watch' }) as HTMLButtonElement;
    expect(submit.disabled).toBe(true);

    await userEvent.type(screen.getByLabelText('Hub page URL:'), '  https://www.ticketline.pt/evento/x-1  ');
    await userEvent.type(screen.getByLabelText('Label (optional):'), ' My hub ');
    expect(submit.disabled).toBe(false);
    await userEvent.click(submit);

    await waitFor(() => expect(client.addWatch).toHaveBeenCalledWith('https://www.ticketline.pt/evento/x-1', 'My hub'));
    await waitFor(() => expect((screen.getByLabelText('Hub page URL:') as HTMLInputElement).value).toBe(''));
    expect((screen.getByLabelText('Label (optional):') as HTMLInputElement).value).toBe('');
    expect(client.fetchWatches).toHaveBeenCalledTimes(2);
  });

  it('does not submit a blank URL', async () => {
    render(<WatchesPage />);
    await screen.findByRole('link', { name: 'Hub A' });
    await userEvent.type(screen.getByLabelText('Hub page URL:'), '   {enter}');
    expect(client.addWatch).not.toHaveBeenCalled();
  });

  it('shows the API error when adding fails and keeps the form', async () => {
    vi.mocked(client.addWatch).mockRejectedValue(new Error('already watching'));
    render(<WatchesPage />);
    await screen.findByRole('link', { name: 'Hub A' });
    await userEvent.type(screen.getByLabelText('Hub page URL:'), 'https://www.ticketline.pt/evento/x-1');
    await userEvent.click(screen.getByRole('button', { name: 'Add watch' }));
    await screen.findByText('already watching');
    expect((screen.getByLabelText('Hub page URL:') as HTMLInputElement).value).toBe('https://www.ticketline.pt/evento/x-1');
    expect((screen.getByRole('button', { name: 'Add watch' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('disables a watch', async () => {
    vi.mocked(client.updateWatch).mockResolvedValue(makeWatch({ slug: 'hub-a-1', label: 'Hub A', enabled: false }));
    render(<WatchesPage />);
    const box = (await screen.findByLabelText('Scrape Hub A')) as HTMLInputElement;
    await userEvent.click(box);
    await waitFor(() => expect(box.checked).toBe(false));
    expect(client.updateWatch).toHaveBeenCalledWith('hub-a-1', { enabled: false });
    expect(screen.getAllByText('Disabled')).toHaveLength(2);
  });

  it('enables a watch', async () => {
    vi.mocked(client.updateWatch).mockResolvedValue(makeWatch({ slug: 'hub-b-2', enabled: true }));
    render(<WatchesPage />);
    const box = (await screen.findByLabelText('Scrape hub-b')) as HTMLInputElement;
    await userEvent.click(box);
    await waitFor(() => expect(box.checked).toBe(true));
    expect(client.updateWatch).toHaveBeenCalledWith('hub-b-2', { enabled: true });
  });

  it('locks the checkbox while a toggle is in flight and shows a failure', async () => {
    let reject: (err: Error) => void = () => {};
    vi.mocked(client.updateWatch).mockReturnValue(new Promise((_, r) => (reject = r)));
    render(<WatchesPage />);
    const box = (await screen.findByLabelText('Scrape Hub A')) as HTMLInputElement;
    await userEvent.click(box);
    await waitFor(() => expect(box.disabled).toBe(true));
    reject(new Error('cannot disable'));
    await screen.findByText('cannot disable');
    await waitFor(() => expect(box.disabled).toBe(false));
    expect(box.checked).toBe(true);
    const row = box.closest('tr') as HTMLElement;
    expect(within(row).getByText('1 upcoming session')).toBeTruthy();
  });
});
