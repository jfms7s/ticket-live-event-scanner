// Package event defines the notification message schemas shared by the
// outbox poller and the notifiers.
package event

import "time"

// Reason values for Discovered.Reason.
const (
	ReasonDiscovered  = "discovered"
	ReasonManualRetry = "manual-retry"
)

// Discovered is what the Telegram sender is given for a discovered session:
// the scraper builds it when it finds one (Reason=ReasonDiscovered), and the
// poller rebuilds it from the events row when it sends.
type Discovered struct {
	EventID   int64  `json:"event_id"`
	Slug      string `json:"slug"`
	Title     string `json:"title"`
	Venue     string `json:"venue,omitempty"`
	Category  string `json:"category,omitempty"`
	EventDate string `json:"event_date,omitempty"` // YYYY-MM-DD or YYYY-MM-DDTHH:MM
	URL       string `json:"url"`
	ImageURL  string `json:"image_url,omitempty"`
	Reason    string `json:"reason"`
	// HubSlug is the tracked hub page that listed this session (empty on a
	// manual retry of an event stored before hubs were recorded).
	HubSlug string `json:"hub_slug,omitempty"`
	// MultipleSessions marks a hub card that stands for several dates, so
	// its date says nothing about the stored one. Set on cards only.
	MultipleSessions bool `json:"-"`
}

// Kinds of change to a stored session, as event_changes stores them.
const (
	ChangeDate    = "date_changed"
	ChangeRemoved = "removed_from_hub"
	// ChangeBack records a removed session listed again; nothing is sent.
	ChangeBack = "back_on_hub"
)

// Changed is a change to a stored session. The scraper fills EventID, Kind
// and the dates; the poller adds the rest from the events row when it sends.
type Changed struct {
	EventID int64
	Kind    string
	Title   string
	Venue   string
	URL     string
	// OldDate is the stored date before the change; NewDate is set for
	// ChangeDate only.
	OldDate   string
	NewDate   string
	Purchased bool
	// Quiet saves the change without an alert.
	Quiet bool
}

// NotificationSent is the result of a Telegram send that Telegram confirmed
// (HTTP 2xx). The outbox records results in the notifications table, so
// nothing in the services uses this type now.
type NotificationSent struct {
	EventID           int64     `json:"event_id"`
	TelegramMessageID string    `json:"telegram_message_id"`
	SentAt            time.Time `json:"sent_at"`
	// DeliverySeq identifies which discovery message this result is for.
	// 0 (omitted) means unknown.
	DeliverySeq uint64 `json:"delivery_seq,omitempty"`
}

// NotificationFailed is the result of a Telegram send that gave up after
// its retries. Like NotificationSent, nothing in the services uses it now.
type NotificationFailed struct {
	EventID  int64     `json:"event_id"`
	Error    string    `json:"error"`
	FailedAt time.Time `json:"failed_at"`
	Attempts int       `json:"attempts"`
	// DeliverySeq: as on NotificationSent.
	DeliverySeq uint64 `json:"delivery_seq,omitempty"`
}

// Purchased is what the email sender is given when an event is marked
// purchased via PATCH /api/events/{id}/purchased.
type Purchased struct {
	EventID     int64     `json:"event_id"`
	Slug        string    `json:"slug"`
	Title       string    `json:"title"`
	Venue       string    `json:"venue,omitempty"`
	Category    string    `json:"category,omitempty"`
	EventDate   string    `json:"event_date,omitempty"` // YYYY-MM-DD or YYYY-MM-DDTHH:MM
	URL         string    `json:"url"`
	ImageURL    string    `json:"image_url,omitempty"`
	PurchasedAt time.Time `json:"purchased_at"`
}

// EmailSent is the result of a calendar-invite email the SMTP server
// accepted. Nothing in the services uses this type now.
type EmailSent struct {
	EventID   int64     `json:"event_id"`
	MessageID string    `json:"message_id"`
	SentAt    time.Time `json:"sent_at"`
}

// EmailFailed is the result of a calendar-invite email that gave up after
// its retries. Nothing in the services uses this type now.
type EmailFailed struct {
	EventID  int64     `json:"event_id"`
	Error    string    `json:"error"`
	FailedAt time.Time `json:"failed_at"`
	Attempts int       `json:"attempts"`
}

// Digest is the weekly digest message, sent by the Telegram channel as is.
// Nothing in the services uses this type now.
type Digest struct {
	// Week is the ISO week it covers, e.g. "2026-W45"; it is also the
	// message ID, so a second publish for the same week is dropped.
	Week string `json:"week"`
	// Text is the message in Telegram HTML, escaped and under 4096
	// characters.
	Text string `json:"text"`
	// GeneratedAt is when it was built; the Telegram channel drops a digest
	// too old to be news (held while it was down).
	GeneratedAt time.Time `json:"generated_at"`
}
