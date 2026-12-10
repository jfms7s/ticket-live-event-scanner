// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import * as client from '../api/client';
import { makeHubStatus } from '../testing/fixtures';
import { useRuns } from './useRuns';

vi.mock('../api/client');

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('useRuns', () => {
  it('starts empty, then holds the latest hubs', async () => {
    vi.mocked(client.fetchRuns).mockResolvedValue({ latest: [makeHubStatus()], runs: [] });
    const { result } = renderHook(() => useRuns());
    expect(result.current.latest).toBeNull();
    await waitFor(() => expect(result.current.latest).toEqual([makeHubStatus()]));
    expect(result.current.error).toBe(false);
  });

  it('flags a failed poll, and recovers on the next one', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.mocked(client.fetchRuns).mockRejectedValueOnce(new Error('down')).mockResolvedValue({ latest: [], runs: [] });
    const { result } = renderHook(() => useRuns());
    await waitFor(() => expect(result.current.error).toBe(true));
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(result.current.error).toBe(false);
    expect(result.current.latest).toEqual([]);
  });

  it('does not flag an aborted request', async () => {
    vi.mocked(client.fetchRuns).mockRejectedValue(Object.assign(new Error('aborted'), { name: 'AbortError' }));
    const { result } = renderHook(() => useRuns());
    await waitFor(() => expect(client.fetchRuns).toHaveBeenCalled());
    await act(async () => {});
    expect(result.current.error).toBe(false);
  });
});
