import { afterEach, describe, expect, it, vi } from 'vitest';
import { addWatch, deleteEvent, fetchEvents, fetchRuns, fetchWatches, retriggerEvent, setPurchased, updateWatch } from './client';

function stubFetch(response: Partial<Response>) {
  const fetchMock = vi.fn().mockResolvedValue(response);
  vi.stubGlobal('fetch', fetchMock);
  return fetchMock;
}

afterEach(() => {
  vi.unstubAllGlobals();
});

describe('api client', () => {
  it('adds the status filter', async () => {
    const fetchMock = stubFetch({ ok: true, status: 200, json: async () => [] });

    await expect(fetchEvents('active')).resolves.toEqual([]);
    expect(fetchMock).toHaveBeenCalledWith('/api/events?status=active', { signal: undefined });
  });

  it('forwards the abort signal to fetch', async () => {
    const fetchMock = stubFetch({ ok: true, status: 200, json: async () => [] });
    const controller = new AbortController();

    await fetchEvents('', controller.signal);
    expect(fetchMock).toHaveBeenCalledWith('/api/events', { signal: controller.signal });
  });

  it('rejects with the status on a server error', async () => {
    stubFetch({ ok: false, status: 500 });

    await expect(fetchEvents('')).rejects.toThrow('API error: 500');
  });

  it('treats a 404 on delete as success', async () => {
    const fetchMock = stubFetch({ ok: false, status: 404 });

    await expect(deleteEvent(42)).resolves.toBeUndefined();
    expect(fetchMock).toHaveBeenCalledWith(
      '/api/events/42',
      expect.objectContaining({ method: 'DELETE' }),
    );
  });

  it('fetches the run log and fills missing lists', async () => {
    const fetchMock = stubFetch({ ok: true, status: 200, json: async () => ({ latest: null }) });

    await expect(fetchRuns()).resolves.toEqual({ latest: [], runs: [] });
    expect(fetchMock.mock.calls[0][0]).toBe('/api/runs?limit=24');
  });

  it('rejects when the run log is unavailable', async () => {
    stubFetch({ ok: false, status: 503 });

    await expect(fetchRuns()).rejects.toThrow(/API error: 503/);
  });
});

describe('watch cap', () => {
  // The Watches page shows these messages in its error banner.
  const capError = 'at most 20 hub pages can be watched at once: disable one first';

  it('shows the cap error when adding a watch past the cap', async () => {
    stubFetch({ ok: false, status: 409, json: async () => ({ error: capError }) });

    await expect(addWatch('fado-hub-500', '')).rejects.toThrow(capError);
  });

  it('shows the cap error when re-enabling a watch past the cap', async () => {
    stubFetch({ ok: false, status: 409, json: async () => ({ error: capError }) });

    await expect(updateWatch('fado-hub-500', { enabled: true })).rejects.toThrow(capError);
  });

  it('keeps the rate limit error apart from the cap error', async () => {
    stubFetch({ ok: false, status: 429, json: async () => ({ error: 'too many requests, try again later' }) });

    await expect(addWatch('fado-hub-500', '')).rejects.toThrow('too many requests, try again later');
  });
});

describe('mutating calls', () => {
  const header = { 'X-Requested-With': 'ticket-scanner' };

  it('retriggers with the custom header and accepts 202', async () => {
    const fetchMock = stubFetch({ ok: true, status: 202 });

    await expect(retriggerEvent(5)).resolves.toBeUndefined();
    expect(fetchMock).toHaveBeenCalledWith('/api/events/5/retrigger', { method: 'POST', headers: header });
  });

  it('names a missing event on retrigger', async () => {
    stubFetch({ ok: false, status: 404 });

    await expect(retriggerEvent(5)).rejects.toThrow('Event not found');
  });

  it('reports other retrigger failures by status', async () => {
    stubFetch({ ok: false, status: 500 });

    await expect(retriggerEvent(5)).rejects.toThrow('Error: 500');
  });

  it('sets purchased with a JSON body and the custom header', async () => {
    const fetchMock = stubFetch({ ok: true, status: 200 });

    await setPurchased(5, true);
    expect(fetchMock).toHaveBeenCalledWith('/api/events/5/purchased', {
      method: 'PATCH',
      headers: { ...header, 'Content-Type': 'application/json' },
      body: JSON.stringify({ purchased: true }),
    });
  });

  it('rejects when setting purchased fails', async () => {
    stubFetch({ ok: false, status: 500 });

    await expect(setPurchased(5, false)).rejects.toThrow('API error: 500');
  });

  it('sends the custom header when deleting, and rejects other failures', async () => {
    const fetchMock = stubFetch({ ok: true, status: 204 });
    await deleteEvent(5);
    expect(fetchMock).toHaveBeenCalledWith('/api/events/5', { method: 'DELETE', headers: header });

    stubFetch({ ok: false, status: 500 });
    await expect(deleteEvent(5)).rejects.toThrow('API error: 500');
  });
});

describe('watch calls', () => {
  const header = { 'X-Requested-With': 'ticket-scanner' };

  it('lists watches, treating a null body as none', async () => {
    const fetchMock = stubFetch({ ok: true, status: 200, json: async () => null });

    await expect(fetchWatches()).resolves.toEqual([]);
    expect(fetchMock).toHaveBeenCalledWith('/api/watches', { signal: undefined });
  });

  it('rejects when listing watches fails', async () => {
    stubFetch({ ok: false, status: 500 });

    await expect(fetchWatches()).rejects.toThrow('API error: 500');
  });

  it('adds a watch with a JSON body and the custom header', async () => {
    const watch = { slug: 'x-1' };
    const fetchMock = stubFetch({ ok: true, status: 201, json: async () => watch });

    await expect(addWatch('https://x', 'Label')).resolves.toBe(watch);
    expect(fetchMock).toHaveBeenCalledWith('/api/watches', {
      method: 'POST',
      headers: { ...header, 'Content-Type': 'application/json' },
      body: JSON.stringify({ url: 'https://x', label: 'Label' }),
    });
  });

  it('updates a watch by its encoded slug', async () => {
    const watch = { slug: 'a/b' };
    const fetchMock = stubFetch({ ok: true, status: 200, json: async () => watch });

    await expect(updateWatch('a/b', { enabled: false })).resolves.toBe(watch);
    expect(fetchMock).toHaveBeenCalledWith('/api/watches/a%2Fb', {
      method: 'PATCH',
      headers: { ...header, 'Content-Type': 'application/json' },
      body: JSON.stringify({ enabled: false }),
    });
  });

  it('falls back to the status when the error body has no message', async () => {
    stubFetch({ ok: false, status: 502, json: async () => ({}) });
    await expect(addWatch('u', '')).rejects.toThrow('API error: 502');

    stubFetch({
      ok: false,
      status: 500,
      json: async () => {
        throw new SyntaxError('not json');
      },
    });
    await expect(updateWatch('s', {})).rejects.toThrow('API error: 500');
  });
});
