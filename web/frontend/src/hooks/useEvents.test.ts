// @vitest-environment jsdom
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import * as client from '../api/client';
import { makeEvent } from '../testing/fixtures';
import type { Event, EventStatusFilter } from '../types';
import { useEvents } from './useEvents';

vi.mock('../api/client');

beforeEach(() => {
  vi.mocked(client.fetchEvents).mockResolvedValue([makeEvent()]);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
});

describe('useEvents', () => {
  it('loads events and clears the loading flag', async () => {
    const { result } = renderHook(() => useEvents(''));
    expect(result.current.loading).toBe(true);
    await waitFor(() => expect(result.current.loading).toBe(false));
    expect(result.current.events).toEqual([makeEvent()]);
    expect(result.current.error).toBeNull();
  });

  it('reports a fetch failure', async () => {
    vi.mocked(client.fetchEvents).mockRejectedValue(new Error('API error: 503'));
    const { result } = renderHook(() => useEvents(''));
    await waitFor(() => expect(result.current.error).toBe('Failed to fetch events: API error: 503'));
    expect(result.current.loading).toBe(false);
  });

  it('clears the error after a later success', async () => {
    vi.mocked(client.fetchEvents).mockRejectedValueOnce(new Error('x'));
    const { result } = renderHook(() => useEvents(''));
    await waitFor(() => expect(result.current.error).not.toBeNull());
    await act(() => result.current.refresh());
    expect(result.current.error).toBeNull();
    expect(result.current.events).toHaveLength(1);
  });

  it('lets the caller set events and the error', async () => {
    const { result } = renderHook(() => useEvents(''));
    await waitFor(() => expect(result.current.loading).toBe(false));
    act(() => {
      result.current.setEvents([]);
      result.current.setError('oops');
    });
    expect(result.current.events).toEqual([]);
    expect(result.current.error).toBe('oops');
  });

  it('refetches with the new filter', async () => {
    const { rerender } = renderHook(({ filter }: { filter: EventStatusFilter }) => useEvents(filter), {
      initialProps: { filter: '' as EventStatusFilter },
    });
    await waitFor(() => expect(client.fetchEvents).toHaveBeenCalledWith('', expect.any(AbortSignal)));
    rerender({ filter: 'active' });
    await waitFor(() => expect(client.fetchEvents).toHaveBeenCalledWith('active', expect.any(AbortSignal)));
  });

  it('ignores a slow response that a newer request superseded', async () => {
    const resolvers: Array<(events: Event[]) => void> = [];
    vi.mocked(client.fetchEvents).mockImplementation(() => new Promise((resolve) => resolvers.push(resolve)));
    const { result } = renderHook(() => useEvents(''));
    await waitFor(() => expect(resolvers).toHaveLength(1));
    act(() => {
      void result.current.refresh();
    });
    await waitFor(() => expect(resolvers).toHaveLength(2));

    await act(async () => resolvers[1]([makeEvent({ id: 2 })]));
    await act(async () => resolvers[0]([makeEvent({ id: 1 })]));
    expect(result.current.events.map((e) => e.id)).toEqual([2]);
  });

  it('ignores an abort error', async () => {
    const abort = Object.assign(new Error('aborted'), { name: 'AbortError' });
    vi.mocked(client.fetchEvents).mockRejectedValue(abort);
    const { result } = renderHook(() => useEvents(''));
    await waitFor(() => expect(client.fetchEvents).toHaveBeenCalled());
    await act(async () => {});
    expect(result.current.error).toBeNull();
  });

  it('polls every 30 seconds while visible and stops on unmount', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { result, unmount } = renderHook(() => useEvents(''));
    await waitFor(() => expect(result.current.loading).toBe(false));
    const calls = () => vi.mocked(client.fetchEvents).mock.calls.length;
    const before = calls();
    await act(() => vi.advanceTimersByTimeAsync(30_000));
    expect(calls()).toBe(before + 1);
    unmount();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(calls()).toBe(before + 1);
  });
});
