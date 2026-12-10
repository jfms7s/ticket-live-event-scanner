// @vitest-environment jsdom
import { cleanup, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

beforeEach(() => {
  vi.resetModules();
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: true, json: async () => [] }));
});

afterEach(() => {
  cleanup();
  document.body.innerHTML = '';
  vi.unstubAllGlobals();
});

describe('main', () => {
  it('mounts the app into #root', async () => {
    document.body.innerHTML = '<div id="root"></div>';
    await import('./main');
    await waitFor(() => expect(document.querySelector('#root h1')?.textContent).toBe('Ticket Live Event Scanner'));
  });

  it('fails loudly when #root is missing', async () => {
    await expect(import('./main')).rejects.toThrow('Root element #root not found');
  });
});
