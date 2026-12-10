// @vitest-environment jsdom
import { act, cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as client from '../api/client';
import { makeHubStatus } from '../testing/fixtures';
import { RunStatus } from './RunStatus';

vi.mock('../api/client');

beforeEach(() => {
  vi.useFakeTimers({ now: new Date('2026-01-01T10:12:00Z'), shouldAdvanceTime: true });
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('RunStatus', () => {
  it('renders nothing until the first response', () => {
    vi.mocked(client.fetchRuns).mockReturnValue(new Promise(() => {}));
    const { container } = render(<RunStatus />);
    expect(container.innerHTML).toBe('');
  });

  it('shows the run summary coloured by health', async () => {
    vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus()], runs: [] });
    render(<RunStatus />);
    const status = await screen.findByRole('status');
    expect(status.textContent).toBe('Last run 7 min ago · 1 hub · 0 new · 0 errors');
    expect(status.className).toBe('run-status run-status-ok');
    expect(status.getAttribute('title')).toBeNull();
  });

  it('puts the failure detail in the tooltip', async () => {
    vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus({ error: 'boom' })], runs: [] });
    render(<RunStatus />);
    const status = await screen.findByRole('status');
    expect(status.className).toContain('run-status-bad');
    expect(status.getAttribute('title')).toBe('hub-a-1: boom');
  });

  it('shows an unavailable line when the poll fails', async () => {
    vi.mocked(client.fetchRuns).mockRejectedValue(new Error('down'));
    render(<RunStatus />);
    expect((await screen.findByRole('status')).textContent).toBe('Run status unavailable');
  });

  it('moves the age forward every minute', async () => {
    vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus()], runs: [] });
    render(<RunStatus />);
    await screen.findByText(/7 min ago/);
    await act(() => vi.advanceTimersByTimeAsync(60_000));
    expect(screen.getByRole('status').textContent).toContain('8 min ago');
  });
});
