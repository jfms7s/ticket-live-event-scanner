import type { Notification } from '../types';

interface LatestNotification {
  status: string;
  notif: Notification | null;
}

export function getLatestNotificationStatus(
  notifications: Notification[] | null | undefined
): LatestNotification {
  if (!notifications || !Array.isArray(notifications) || notifications.length === 0) {
    return { status: 'none', notif: null };
  }
  const notif = notifications[0];
  if (!notif || typeof notif.status !== 'string') {
    return { status: 'none', notif: null };
  }
  return { status: notif.status, notif };
}
