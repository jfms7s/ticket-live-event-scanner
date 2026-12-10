import { useState } from 'react';
import { deleteEvent as apiDeleteEvent, retriggerEvent, setPurchased } from '../api/client';
import type { Event, Notification } from '../types';
import { formatDate } from '../utils/format';
import { getInviteBadge } from '../utils/invite';
import { getLatestNotificationStatus } from '../utils/notifications';
import { removeConfirmText } from '../utils/remove';
import { StatusBadge } from './StatusBadge';

const STATUS_MESSAGE_MS = 3000;

const ERROR_PREVIEW_CHARS = 50;

function ErrorDetail({ error }: { error: string }) {
  return (
    <div className="notification-error-detail" title={error}>
      Error: {error.substring(0, ERROR_PREVIEW_CHARS)}
      {error.length > ERROR_PREVIEW_CHARS ? '...' : ''}
    </div>
  );
}

function NotificationCell({ status, notif }: { status: string; notif: Notification | null }) {
  if (status === 'none') {
    return <StatusBadge status="None yet" type="none" />;
  }
  return (
    <div>
      <StatusBadge status={status} type={status} />
      {status === 'failed' && notif?.error && <ErrorDetail error={notif.error} />}
    </div>
  );
}

function InviteStatus({ invite }: { invite: NonNullable<ReturnType<typeof getInviteBadge>> }) {
  return (
    <div className="invite-status">
      <StatusBadge status={invite.label} type={invite.type} />
      {invite.error && <ErrorDetail error={invite.error} />}
    </div>
  );
}

function Thumbnail({ imageUrl }: { imageUrl: string | null }) {
  const [failed, setFailed] = useState(false);
  if (!imageUrl || failed) return null;
  return <img src={imageUrl} alt="" loading="lazy" onError={() => setFailed(true)} />;
}

function TitleCell({ title, url }: { title: string; url: string }) {
  const text = title || 'N/A';
  if (!url) return <>{text}</>;
  return (
    <a href={url} target="_blank" rel="noopener noreferrer">
      {text}
    </a>
  );
}

interface EventRowProps {
  event: Event;
  onPurchasedChange: (eventId: number, purchased: boolean) => void;
  onDeleted: (eventId: number) => void;
  onError: (message: string) => void;
}

export function EventRow({ event, onPurchasedChange, onDeleted, onError }: EventRowProps) {
  const [purchasedPending, setPurchasedPending] = useState(false);
  const [deletePending, setDeletePending] = useState(false);
  const [retrigger, setRetrigger] = useState<{ busy: boolean; message: string; kind: 'loading' | 'success' | 'error' | '' }>({
    busy: false,
    message: '',
    kind: '',
  });

  const { status: notifStatus, notif } = getLatestNotificationStatus(event.notifications);
  const invite = getInviteBadge(event);

  async function handleRetrigger() {
    setRetrigger({ busy: true, message: 'Retriggering...', kind: 'loading' });

    try {
      await retriggerEvent(event.id);
      setRetrigger({ busy: true, message: 'Retrigger sent ✓', kind: 'success' });
    } catch (err) {
      setRetrigger({ busy: true, message: (err as Error).message, kind: 'error' });
    }

    setTimeout(() => {
      setRetrigger({ busy: false, message: '', kind: '' });
    }, STATUS_MESSAGE_MS);
  }

  async function handleTogglePurchased(e: React.ChangeEvent<HTMLInputElement>) {
    const purchased = e.target.checked;
    setPurchasedPending(true);

    try {
      await setPurchased(event.id, purchased);
      onPurchasedChange(event.id, purchased);
    } catch (err) {
      onError(`Failed to update purchased status: ${(err as Error).message}`);
    }

    setPurchasedPending(false);
  }

  async function handleDelete() {
    if (!window.confirm(removeConfirmText(event.title))) {
      return;
    }

    setDeletePending(true);
    try {
      await apiDeleteEvent(event.id);
      onDeleted(event.id);
    } catch (err) {
      onError(`Failed to remove event: ${(err as Error).message}`);
      setDeletePending(false);
    }
  }

  return (
    <tr>
      <td className="event-thumb">
        <Thumbnail imageUrl={event.image_url} />
      </td>

      <td className="event-title">
        <TitleCell title={event.title} url={event.url} />
      </td>

      <td className="event-venue">{event.venue || 'N/A'}</td>
      <td>{event.category || 'N/A'}</td>
      <td>{formatDate(event.event_date)}</td>

      <td>
        <StatusBadge status={event.status || 'unknown'} type={event.status || 'unknown'} />
      </td>

      <td>
        <NotificationCell status={notifStatus} notif={notif} />
      </td>

      <td className="event-purchased">
        <input
          type="checkbox"
          checked={event.purchased}
          disabled={purchasedPending}
          onChange={handleTogglePurchased}
        />
        {invite && <InviteStatus invite={invite} />}
      </td>

      <td>
        <button className="btn-retrigger" disabled={retrigger.busy} onClick={handleRetrigger}>
          Retrigger
        </button>
        <button className="btn-delete" disabled={deletePending} onClick={handleDelete}>
          Remove
        </button>
        <div className={`retrigger-status ${retrigger.kind}`}>{retrigger.message}</div>
      </td>
    </tr>
  );
}
