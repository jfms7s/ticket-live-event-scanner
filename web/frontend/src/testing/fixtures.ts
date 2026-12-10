import type { Event, HubStatus, Notification, Watch } from '../types';

export function makeNotification(overrides: Partial<Notification> = {}): Notification {
  return {
    id: 1,
    status: 'sent',
    telegram_message_id: null,
    attempted_at: '2026-01-01T10:00:00Z',
    confirmed_at: null,
    error: null,
    triggered_by: 'scraper',
    ...overrides,
  };
}

export function makeEvent(overrides: Partial<Event> = {}): Event {
  return {
    id: 1,
    slug: 'event-1',
    title: 'Concert',
    venue: 'Arena',
    category: 'Music',
    event_date: '2026-06-01T20:00:00Z',
    url: 'https://example.test/event-1',
    image_url: null,
    hub_slug: 'hub-a-1',
    discovered_at: '2026-01-01T00:00:00Z',
    purchased: false,
    status: 'active',
    notifications: [],
    invite_status: null,
    invite_error: null,
    ...overrides,
  };
}

export function makeHubStatus(overrides: Partial<HubStatus> = {}): HubStatus {
  return {
    run_id: 'run-1',
    hub_id: 1,
    hub_slug: 'hub-a-1',
    started_at: '2026-01-01T10:00:00Z',
    finished_at: '2026-01-01T10:05:00Z',
    sessions_seen: 3,
    future_sessions: 3,
    new_events: 0,
    last_success_at: '2026-01-01T10:05:00Z',
    upcoming_sessions: 3,
    consecutive_empty_runs: 0,
    ...overrides,
  };
}

export function makeWatch(overrides: Partial<Watch> = {}): Watch {
  return {
    slug: 'hub-a-1',
    label: '',
    enabled: true,
    added_at: '2026-01-01T00:00:00Z',
    hub_id: 1,
    ...overrides,
  };
}
