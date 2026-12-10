import type { Event, SortKey } from '../types';
import { getLatestNotificationStatus } from './notifications';

const SORT_VALUES: Record<SortKey, (event: Event) => string | number> = {
  title: (event) => (event.title || '').toLowerCase(),
  venue: (event) => (event.venue || '').toLowerCase(),
  category: (event) => (event.category || '').toLowerCase(),
  event_date: (event) => event.event_date || '',
  status: (event) => (event.status || '').toLowerCase(),
  notification: (event) => getLatestNotificationStatus(event.notifications).status,
  purchased: (event) => (event.purchased ? 1 : 0),
};

export function getSortValue(event: Event, key: SortKey): string | number {
  // A key outside SortKey (untyped callers), including one inherited from
  // Object.prototype such as 'toString', sorts as the empty string.
  if (!Object.prototype.hasOwnProperty.call(SORT_VALUES, key)) return '';
  return SORT_VALUES[key](event);
}
