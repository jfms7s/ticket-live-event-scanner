// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as client from '../api/client';
import { makeEvent, makeNotification } from '../testing/fixtures';
import type { Event } from '../types';
import { EventRow } from './EventRow';

vi.mock('../api/client');

function renderRow(event: Event, handlers: Partial<Parameters<typeof EventRow>[0]> = {}) {
  const props = { onPurchasedChange: vi.fn(), onDeleted: vi.fn(), onError: vi.fn(), ...handlers };
  render(
    <table>
      <tbody>
        <EventRow event={event} {...props} />
      </tbody>
    </table>,
  );
  return props;
}

beforeEach(() => {
  vi.mocked(client.retriggerEvent).mockResolvedValue(undefined);
  vi.mocked(client.setPurchased).mockResolvedValue(undefined);
  vi.mocked(client.deleteEvent).mockResolvedValue(undefined);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('EventRow rendering', () => {
  it('shows the event details with a link to the event', () => {
    renderRow(makeEvent());
    const link = screen.getByRole('link', { name: 'Concert' });
    expect(link).toHaveProperty('href', 'https://example.test/event-1');
    expect(link).toHaveProperty('target', '_blank');
    expect(screen.getByText('Arena')).toBeTruthy();
    expect(screen.getByText('Music')).toBeTruthy();
    expect(screen.getByText('Active')).toBeTruthy();
    expect(screen.getByText('None yet')).toBeTruthy();
  });

  it('falls back to N/A and unknown for missing fields', () => {
    renderRow(makeEvent({ title: '', url: '', venue: null, category: null, event_date: null, status: '' }));
    expect(screen.queryByRole('link')).toBeNull();
    expect(screen.getAllByText('N/A').length).toBeGreaterThanOrEqual(4);
    expect(screen.getByText('Unknown')).toBeTruthy();
  });

  it('renders the thumbnail until it fails to load', () => {
    const { container } = render(
      <table>
        <tbody>
          <EventRow event={makeEvent({ image_url: 'https://example.test/i.png' })} onPurchasedChange={vi.fn()} onDeleted={vi.fn()} onError={vi.fn()} />
        </tbody>
      </table>,
    );
    const img = container.querySelector('img');
    expect(img?.getAttribute('src')).toBe('https://example.test/i.png');
    fireEvent.error(img as HTMLImageElement);
    expect(container.querySelector('img')).toBeNull();
  });

  it('shows the latest notification status', () => {
    renderRow(makeEvent({ notifications: [makeNotification({ status: 'sent' })] }));
    expect(screen.getByText('Sent')).toBeTruthy();
  });

  it('shows a failed notification error, truncated to 50 characters', () => {
    const error = 'x'.repeat(60);
    renderRow(makeEvent({ notifications: [makeNotification({ status: 'failed', error })] }));
    const detail = screen.getByText(`Error: ${'x'.repeat(50)}...`);
    expect(detail.getAttribute('title')).toBe(error);
  });

  it('does not add an ellipsis to a short failed notification error', () => {
    renderRow(makeEvent({ notifications: [makeNotification({ status: 'failed', error: 'boom' })] }));
    expect(screen.getByText('Error: boom')).toBeTruthy();
  });

  it('shows no error detail for a failed notification without one', () => {
    renderRow(makeEvent({ notifications: [makeNotification({ status: 'failed', error: null })] }));
    expect(screen.getByText('Failed')).toBeTruthy();
    expect(screen.queryByText(/^Error:/)).toBeNull();
  });

  it('does not show error detail for a notification that did not fail', () => {
    renderRow(makeEvent({ notifications: [makeNotification({ status: 'sent', error: 'old' })] }));
    expect(screen.queryByText(/^Error:/)).toBeNull();
  });

  it('shows the invite badge only for purchased events', () => {
    renderRow(makeEvent({ purchased: true, invite_status: 'sent' }));
    expect(screen.getByText('Invite sent')).toBeTruthy();
  });

  it('shows no invite badge for an unpurchased event', () => {
    renderRow(makeEvent({ purchased: false, invite_status: 'sent' }));
    expect(screen.queryByText('Invite sent')).toBeNull();
  });

  it('shows a failed invite error, truncated to 50 characters', () => {
    const error = 'y'.repeat(70);
    renderRow(makeEvent({ purchased: true, invite_status: 'failed', invite_error: error }));
    expect(screen.getByText('Invite failed')).toBeTruthy();
    expect(screen.getByText(`Error: ${'y'.repeat(50)}...`).getAttribute('title')).toBe(error);
  });

  it('shows a failed invite without error detail', () => {
    renderRow(makeEvent({ purchased: true, invite_status: 'failed', invite_error: null }));
    expect(screen.getByText('Invite failed')).toBeTruthy();
    expect(screen.queryByText(/^Error:/)).toBeNull();
  });

  it('shows a short failed invite error in full', () => {
    renderRow(makeEvent({ purchased: true, invite_status: 'failed', invite_error: 'smtp down' }));
    expect(screen.getByText('Error: smtp down')).toBeTruthy();
  });
});

describe('EventRow actions', () => {
  it('marks the event purchased', async () => {
    const { onPurchasedChange } = renderRow(makeEvent({ id: 7 }));
    await userEvent.click(screen.getByRole('checkbox'));
    await waitFor(() => expect(onPurchasedChange).toHaveBeenCalledWith(7, true));
    expect(client.setPurchased).toHaveBeenCalledWith(7, true);
  });

  it('unticks a purchased event', async () => {
    const { onPurchasedChange } = renderRow(makeEvent({ id: 7, purchased: true }));
    await userEvent.click(screen.getByRole('checkbox'));
    await waitFor(() => expect(onPurchasedChange).toHaveBeenCalledWith(7, false));
  });

  it('reports a purchased-update failure and re-enables the checkbox', async () => {
    vi.mocked(client.setPurchased).mockRejectedValue(new Error('nope'));
    const { onError, onPurchasedChange } = renderRow(makeEvent());
    await userEvent.click(screen.getByRole('checkbox'));
    await waitFor(() => expect(onError).toHaveBeenCalledWith('Failed to update purchased status: nope'));
    expect(onPurchasedChange).not.toHaveBeenCalled();
    expect((screen.getByRole('checkbox') as HTMLInputElement).disabled).toBe(false);
  });

  it('removes the event after confirmation', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true);
    const { onDeleted } = renderRow(makeEvent({ id: 3, title: 'Gig' }));
    await userEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(onDeleted).toHaveBeenCalledWith(3));
    expect(confirm).toHaveBeenCalledWith(expect.stringContaining('"Gig"'));
    expect(client.deleteEvent).toHaveBeenCalledWith(3);
  });

  it('does nothing when the removal is not confirmed', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(false);
    const { onDeleted } = renderRow(makeEvent());
    await userEvent.click(screen.getByRole('button', { name: 'Remove' }));
    expect(client.deleteEvent).not.toHaveBeenCalled();
    expect(onDeleted).not.toHaveBeenCalled();
  });

  it('reports a removal failure and re-enables the button', async () => {
    vi.spyOn(window, 'confirm').mockReturnValue(true);
    vi.mocked(client.deleteEvent).mockRejectedValue(new Error('denied'));
    const { onError, onDeleted } = renderRow(makeEvent());
    await userEvent.click(screen.getByRole('button', { name: 'Remove' }));
    await waitFor(() => expect(onError).toHaveBeenCalledWith('Failed to remove event: denied'));
    expect(onDeleted).not.toHaveBeenCalled();
    expect((screen.getByRole('button', { name: 'Remove' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('retriggers, shows the result and clears it after a delay', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    renderRow(makeEvent({ id: 9 }));
    const row = screen.getByRole('row');
    fireEvent.click(screen.getByRole('button', { name: 'Retrigger' }));
    await waitFor(() => expect(within(row).getByText('Retrigger sent ✓')).toBeTruthy());
    expect((screen.getByRole('button', { name: 'Retrigger' }) as HTMLButtonElement).disabled).toBe(true);
    expect(client.retriggerEvent).toHaveBeenCalledWith(9);

    await act(() => vi.advanceTimersByTimeAsync(3000));
    expect(within(row).queryByText('Retrigger sent ✓')).toBeNull();
    expect((screen.getByRole('button', { name: 'Retrigger' }) as HTMLButtonElement).disabled).toBe(false);
  });

  it('shows a retrigger failure message', async () => {
    vi.mocked(client.retriggerEvent).mockRejectedValue(new Error('Event not found'));
    renderRow(makeEvent());
    await userEvent.click(screen.getByRole('button', { name: 'Retrigger' }));
    await waitFor(() => expect(screen.getByText('Event not found')).toBeTruthy());
  });
});
