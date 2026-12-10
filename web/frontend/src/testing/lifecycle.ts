import { cleanup } from '@testing-library/react';
import { vi } from 'vitest';
import * as client from '../api/client';

// Stubs the purchase and delete calls of the (module-mocked) API client.
export function mockPurchaseAndDelete() {
  vi.mocked(client.setPurchased).mockResolvedValue(undefined);
  vi.mocked(client.deleteEvent).mockResolvedValue(undefined);
}

// Undoes a test's DOM, fake timers and mocks.
export function resetTestEnvironment() {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.resetAllMocks();
}
