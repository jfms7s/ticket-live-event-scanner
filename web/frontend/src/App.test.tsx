// @vitest-environment jsdom
import { act, cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { App } from './App';
import * as client from './api/client';
import { makeEvent, makeHubStatus, makeNotification, makeWatch } from './testing/fixtures';
import type { Event } from './types';

vi.mock('./api/client');

const EVENTS: Event[] = [
  makeEvent({ id: 1, title: 'Bravo', venue: 'Coliseu', hub_slug: 'hub-a-1', purchased: true, status: 'active', event_date: '2026-03-01T20:00:00Z', notifications: [makeNotification({ status: 'sent' })] }),
  makeEvent({ id: 2, title: 'Alpha', venue: 'Arena', hub_slug: 'hub-b-2', purchased: false, status: 'active', event_date: '2026-01-01T20:00:00Z', notifications: [makeNotification({ status: 'failed' })] }),
  makeEvent({ id: 3, title: 'Charlie', venue: 'Arena', hub_slug: null, purchased: false, status: 'finished', event_date: '2026-02-01T20:00:00Z' }),
];

function titles(): string[] {
  return screen.getAllByRole('row').slice(1).map((row) => row.querySelector('.event-title')?.textContent ?? '');
}

async function renderApp() {
  render(<App />);
  await screen.findByText('Bravo');
}

beforeEach(() => {
  window.location.hash = '';
  vi.mocked(client.fetchEvents).mockResolvedValue(EVENTS);
  vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus()], runs: [] });
  vi.mocked(client.fetchWatches).mockResolvedValue([makeWatch()]);
  vi.mocked(client.setPurchased).mockResolvedValue(undefined);
  vi.mocked(client.deleteEvent).mockResolvedValue(undefined);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('App events view', () => {
  it('shows a loading row, then the events', async () => {
    render(<App />);
    expect(screen.getByText('Loading events...')).toBeTruthy();
    await screen.findByText('Bravo');
    expect(titles()).toEqual(['Bravo', 'Alpha', 'Charlie']);
    expect(client.fetchEvents).toHaveBeenCalledWith('', expect.any(AbortSignal));
  });

  it('shows an empty-state row when there are no events', async () => {
    vi.mocked(client.fetchEvents).mockResolvedValue([]);
    render(<App />);
    await screen.findByText('No events found');
  });

  it('shows an error banner when the fetch fails, and dismisses it', async () => {
    vi.mocked(client.fetchEvents).mockRejectedValue(new Error('API error: 500'));
    render(<App />);
    await screen.findByText('Failed to fetch events: API error: 500');
    await userEvent.click(screen.getByRole('button', { name: '×' }));
    expect(screen.queryByText(/Failed to fetch events/)).toBeNull();
  });

  it('refetches with the event status filter', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Event Status:'), 'finished');
    await waitFor(() => expect(client.fetchEvents).toHaveBeenLastCalledWith('finished', expect.any(AbortSignal)));
  });

  it('refetches when Refresh is clicked', async () => {
    await renderApp();
    const before = vi.mocked(client.fetchEvents).mock.calls.length;
    await userEvent.click(screen.getByRole('button', { name: /refresh/i }));
    await waitFor(() => expect(vi.mocked(client.fetchEvents).mock.calls.length).toBe(before + 1));
  });

  it('filters by notification status', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Notification Status:'), 'failed');
    expect(titles()).toEqual(['Alpha']);
    await userEvent.selectOptions(screen.getByLabelText('Notification Status:'), 'none');
    expect(titles()).toEqual(['Charlie']);
  });

  it('filters by venue', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Venue:'), 'Arena');
    expect(titles()).toEqual(['Alpha', 'Charlie']);
  });

  it('filters by hub, including events with an unknown hub', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Hub:'), 'hub-b-2');
    expect(titles()).toEqual(['Alpha']);
    await userEvent.selectOptions(screen.getByLabelText('Hub:'), 'Unknown hub');
    expect(titles()).toEqual(['Charlie']);
  });

  it('filters by bought', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Bought:'), 'yes');
    expect(titles()).toEqual(['Bravo']);
    await userEvent.selectOptions(screen.getByLabelText('Bought:'), 'no');
    expect(titles()).toEqual(['Alpha', 'Charlie']);
  });

  it('resets a venue filter that no longer matches any event', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Venue:'), 'Coliseu');
    expect(titles()).toEqual(['Bravo']);
    vi.mocked(client.fetchEvents).mockResolvedValue([EVENTS[1]]);
    await userEvent.click(screen.getByRole('button', { name: /refresh/i }));
    await waitFor(() => expect(titles()).toEqual(['Alpha']));
    expect((screen.getByLabelText('Venue:') as HTMLSelectElement).value).toBe('');
  });

  it('resets a hub filter whose hub disappeared', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Hub:'), 'hub-a-1');
    vi.mocked(client.fetchEvents).mockResolvedValue([EVENTS[1]]);
    await userEvent.click(screen.getByRole('button', { name: /refresh/i }));
    await waitFor(() => expect(titles()).toEqual(['Alpha']));
    expect((screen.getByLabelText('Hub:') as HTMLSelectElement).value).toBe('');
  });

  it('resets the unknown-hub filter when no event lacks a hub any more', async () => {
    await renderApp();
    await userEvent.selectOptions(screen.getByLabelText('Hub:'), 'Unknown hub');
    vi.mocked(client.fetchEvents).mockResolvedValue([EVENTS[0], EVENTS[1]]);
    await userEvent.click(screen.getByRole('button', { name: /refresh/i }));
    await waitFor(() => expect(titles()).toEqual(['Bravo', 'Alpha']));
  });

  it('sorts by a column, toggling direction, and switching columns', async () => {
    await renderApp();
    await userEvent.click(screen.getByRole('columnheader', { name: /^Title/ }));
    expect(titles()).toEqual(['Alpha', 'Bravo', 'Charlie']);
    expect(screen.getByRole('columnheader', { name: /^Title/ }).textContent).toContain('▲');

    await userEvent.click(screen.getByRole('columnheader', { name: /^Title/ }));
    expect(titles()).toEqual(['Charlie', 'Bravo', 'Alpha']);
    expect(screen.getByRole('columnheader', { name: /^Title/ }).textContent).toContain('▼');

    await userEvent.click(screen.getByRole('columnheader', { name: /^Date/ }));
    expect(titles()).toEqual(['Alpha', 'Charlie', 'Bravo']);
  });

  it('keeps the original order of equal sort values', async () => {
    await renderApp();
    await userEvent.click(screen.getByRole('columnheader', { name: /^Venue/ }));
    expect(titles()).toEqual(['Alpha', 'Charlie', 'Bravo']);
  });

  it('marks an event purchased and shows its invite as pending', async () => {
    await renderApp();
    const row = screen.getByText('Alpha').closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('checkbox'));
    await within(row).findByText('Invite pending');
    expect((within(row).getByRole('checkbox') as HTMLInputElement).checked).toBe(true);
    expect(client.setPurchased).toHaveBeenCalledWith(2, true);
  });

  it('unticks a purchased event without touching its invite', async () => {
    vi.mocked(client.fetchEvents).mockResolvedValue([makeEvent({ id: 5, title: 'Echo', purchased: true, invite_status: 'sent' })]);
    render(<App />);
    const row = (await screen.findByText('Echo')).closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('checkbox'));
    await waitFor(() => expect((within(row).getByRole('checkbox') as HTMLInputElement).checked).toBe(false));
  });

  it('removes a deleted event from the table', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    await renderApp();
    const row = screen.getByText('Alpha').closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(screen.queryByText('Alpha')).toBeNull());
    expect(titles()).toEqual(['Bravo', 'Charlie']);
  });

  it('shows an action error in the banner and dismisses it', async () => {
    vi.mocked(client.setPurchased).mockRejectedValue(new Error('API error: 500'));
    await renderApp();
    const row = screen.getByText('Alpha').closest('tr') as HTMLElement;
    await userEvent.click(within(row).getByRole('checkbox'));
    await screen.findByText('Failed to update purchased status: API error: 500');
    await userEvent.click(screen.getByRole('button', { name: '×' }));
    expect(screen.queryByText(/Failed to update/)).toBeNull();
  });

  it('polls for events every 30 seconds', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    render(<App />);
    await screen.findByText('Bravo');
    const before = vi.mocked(client.fetchEvents).mock.calls.length;
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(vi.mocked(client.fetchEvents).mock.calls.length).toBe(before + 1);
  });
});

describe('App views', () => {
  it('marks the events tab current by default', async () => {
    await renderApp();
    expect(screen.getByRole('link', { name: 'Events' }).getAttribute('aria-current')).toBe('page');
    expect(screen.getByRole('link', { name: 'Watches' }).getAttribute('aria-current')).toBeNull();
  });

  it('opens the watches view from the hash', async () => {
    window.location.hash = '#watches';
    render(<App />);
    await screen.findByRole('region', { name: 'Watches' });
    expect(screen.getByRole('link', { name: 'Watches' }).getAttribute('aria-current')).toBe('page');
    expect(screen.queryByLabelText('Event Status:')).toBeNull();
  });

  it('switches view when the hash changes', async () => {
    await renderApp();
    act(() => {
      window.location.hash = '#watches';
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });
    await screen.findByRole('region', { name: 'Watches' });
    act(() => {
      window.location.hash = '#events';
      window.dispatchEvent(new HashChangeEvent('hashchange'));
    });
    await screen.findByLabelText('Event Status:');
  });
});
