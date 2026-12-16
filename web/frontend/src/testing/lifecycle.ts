import { cleanup } from '@testing-library/react';
import { vi } from 'vitest';
import * as client from '../api/client';

export function mockPurchaseAndDelete() {
  vi.mocked(client.setPurchased).mockResolvedValue(undefined);
  vi.mocked(client.deleteEvent).mockResolvedValue(undefined);
}

export function resetTestEnvironment() {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
}
