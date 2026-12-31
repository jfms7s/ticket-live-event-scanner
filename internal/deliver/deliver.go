// Package deliver sends the notifications the outbox holds. One poller, in
// the one process, takes the rows that are due in order, sends each through
// its channel, and writes the outcome back to the row: sent, or a retry at
// the next backoff step, or parked as failed after the last attempt.
//
// A crash anywhere leaves the row pending and due, so the next start sends
// it again: a notification is never lost, and one that was sent just before
// the crash may be sent twice.
package deliver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"runtime/debug"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
	"github.com/jfms7s/ticket-live-event-scanner/internal/notifier/telegram"
	"github.com/jfms7s/ticket-live-event-scanner/internal/outbox"
)

// Senders deliver one notification each. A nil sender means that channel is
// disabled: its rows stay pending and are not touched.
type Senders struct {
	// Telegram posts a new session and returns the message id.
	Telegram func(ctx context.Context, d event.Discovered) (string, error)
	// Change posts the alert for a changed session; set whenever Telegram is.
	Change func(ctx context.Context, c event.Changed) (string, error)
	// Email sends a calendar invite and returns the Message-ID.
	Email func(ctx context.Context, p event.Purchased) (string, error)
}

// Poller sends due notifications.
type Poller struct {
	DB      *sql.DB
	Senders Senders
	// Interval is how often the table is looked at when nothing nudges.
	Interval time.Duration
	// TelegramGap is the minimum time between two Telegram sends.
	TelegramGap time.Duration
	// BatchSize bounds the rows taken per pass.
	BatchSize int
	// Now and Sleep are the clock; tests replace them.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error

	nudge          chan struct{}
	lastTelegram   time.Time
	warnedDisabled map[string]bool
}

// New returns a Poller with the usual settings.
func New(db *sql.DB, s Senders, telegramGap time.Duration) *Poller {
	return &Poller{
		DB: db, Senders: s, Interval: 5 * time.Second, TelegramGap: telegramGap, BatchSize: 20,
		Now: time.Now, Sleep: sleep,
		nudge: make(chan struct{}, 1), warnedDisabled: map[string]bool{},
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Nudge asks the poller to look at the table now. It never blocks.
func (p *Poller) Nudge() {
	select {
	case p.nudge <- struct{}{}:
	default:
	}
}

// Run polls until ctx is cancelled. A send in flight when that happens
// still has its outcome recorded, so a deploy does not repeat it.
func (p *Poller) Run(ctx context.Context) {
	for ctx.Err() == nil {
		if n, err := p.pass(ctx); err != nil && ctx.Err() == nil {
			log.Printf("ERROR delivering notifications: %v", err)
		} else if n == p.BatchSize {
			continue // a full batch: there may be more due already
		}
		timer := time.NewTimer(p.Interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-p.nudge:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// pass is one ProcessDue that turns a panic into an error: the poller shares
// a process with the HTTP API, and one bad row must not take both down.
// A sender's panic is already an error from sendRecovering; this is the last
// resort for a panic anywhere else.
func (p *Poller) pass(ctx context.Context) (n int, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v\n%s", r, debug.Stack())
		}
	}()
	return p.ProcessDue(ctx)
}

type row struct {
	id       int64
	eventID  int64
	channel  string
	attempts int
	// changeID is the event_changes row announced, if not the event itself.
	changeID sql.NullInt64
}

// ProcessDue sends every notification that is due, up to BatchSize, and
// returns how many it took.
func (p *Poller) ProcessDue(ctx context.Context) (int, error) {
	channels := p.enabledChannels()
	if len(channels) == 0 {
		p.warnDisabled(outbox.ChannelTelegram)
		return 0, nil
	}
	if p.Senders.Telegram == nil {
		p.warnDisabled(outbox.ChannelTelegram)
	}
	if p.Senders.Email == nil {
		p.warnDisabled(outbox.ChannelEmail)
	}
	due, err := p.selectDue(ctx, channels)
	if err != nil {
		return 0, err
	}

	n := 0
	for _, r := range due {
		if ctx.Err() != nil {
			break
		}
		p.process(ctx, r)
		n++
	}
	return n, nil
}

// enabledChannels lists the channels that have a sender. Only their rows
// are taken: a disabled channel's rows must neither fill the batch nor keep
// the poller spinning.
func (p *Poller) enabledChannels() []any {
	var channels []any
	if p.Senders.Telegram != nil {
		channels = append(channels, outbox.ChannelTelegram)
	}
	if p.Senders.Email != nil {
		channels = append(channels, outbox.ChannelEmail)
	}
	return channels
}

// selectDue reads up to BatchSize due rows of the given channels, oldest
// first.
func (p *Poller) selectDue(ctx context.Context, channels []any) ([]row, error) {
	args := append([]any{outbox.Format(p.Now())}, channels...)
	args = append(args, p.BatchSize)
	rows, err := p.DB.QueryContext(ctx, `
		SELECT id, event_id, channel, attempts, change_id FROM notifications
		WHERE status = 'pending' AND next_attempt_at IS NOT NULL AND next_attempt_at <= ?
		  AND channel IN (`+strings.TrimSuffix(strings.Repeat("?,", len(channels)), ",")+`)
		ORDER BY id LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("select due notifications: %w", err)
	}
	defer rows.Close()
	var due []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.eventID, &r.channel, &r.attempts, &r.changeID); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		due = append(due, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return due, nil
}

// process makes one attempt at r.
func (p *Poller) process(ctx context.Context, r row) {
	send, enabled := p.sender(r)
	if !enabled {
		p.warnDisabled(r.channel)
		return
	}

	// Count the attempt before making it: a crash during the send then
	// shows as an attempt, and the row stays due.
	started := outbox.Format(p.Now())
	if _, err := p.DB.ExecContext(ctx, `
		UPDATE notifications SET attempts = attempts + 1, last_attempt_started_at = ?, attempted_at = ?
		WHERE id = ? AND status = 'pending'`, started, started, r.id); err != nil {
		log.Printf("ERROR starting notification %d: %v", r.id, err)
		return
	}
	attempts := r.attempts + 1

	id, err := sendRecovering(ctx, send, r)
	// The outcome is written even when a shutdown has cancelled ctx: the send
	// may have gone out, and losing the record would repeat it after restart.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	p.recordOutcome(ctx, rctx, r, attempts, id, err)
}

// recordOutcome writes the result of an attempt to the row, on rctx; ctx is
// the poller's.
func (p *Poller) recordOutcome(ctx, rctx context.Context, r row, attempts int, id string, err error) {
	switch {
	case err == nil:
		p.recordSuccess(rctx, r, id)
	case errors.Is(err, errWithdrawn):
		p.withdraw(rctx, r)
	case ctx.Err() == nil:
		p.recordFailure(rctx, r, attempts, err)
	}
	// Otherwise it was cut short by the shutdown: the row stays due.
}

// sendRecovering calls send and turns a panic in it into an error, so the
// row goes through recordFailure like any failed attempt: it backs off and
// is parked after MaxAttempts. Left to the recover in pass, it would stay
// first in line and block every row behind it. The panic value and the stack
// go to the log; the error, which is stored on the row and for an invite
// served by the API, names only the value's type.
//
// runtime.Goexit cannot be stopped: it is logged, and the row, its attempt
// already counted, stays due for the next start.
func sendRecovering(ctx context.Context, send func(context.Context, int64) (string, error), r row) (id string, err error) {
	returned := false
	defer func() {
		if returned {
			return
		}
		// recover is never nil for a panic: panic(nil) gives a
		// *runtime.PanicNilError. nil means runtime.Goexit.
		v := recover()
		if v == nil {
			log.Printf("ERROR the %s sender called runtime.Goexit on notification %d; the poller stops", r.channel, r.id)
			return
		}
		err = errors.New(panicReason(v))
		log.Printf("ERROR the %s sender panicked on notification %d: %s\n%s", r.channel, r.id, panicLogValue(v), debug.Stack())
	}()
	id, err = send(ctx, r.eventID)
	returned = true
	return id, err
}

// panicReason is the stored error for a sender that panicked with v. The
// value's text could hold anything (an SMTP URL with its password, a token),
// and an invite's error is served by the API, so only the type is kept.
func panicReason(v any) string {
	return fmt.Sprintf("sender panicked (%T)", v)
}

// maxPanicLogLen bounds the panic value written to the log.
const maxPanicLogLen = 500

// botToken matches a Telegram bot token, bare, as the "/bot<token>" part of
// an API URL, or URL-encoded ("%3A" for the colon). Senders keep tokens out
// of their errors; a panic value has not been through that, so it is
// scrubbed before it is logged.
var botToken = regexp.MustCompile(`\d+(?::|%3[Aa])[A-Za-z0-9_-]{30,}`)

// panicLogValue is v as logged: bot tokens redacted, length bounded.
func panicLogValue(v any) string {
	s := botToken.ReplaceAllString(fmt.Sprint(v), "<redacted>")
	if len(s) > maxPanicLogLen {
		n := maxPanicLogLen
		for n > 0 && !utf8.RuneStart(s[n]) { // cut on a rune boundary
			n--
		}
		s = s[:n] + "…"
	}
	return s
}

func (p *Poller) warnDisabled(channel string) {
	if !p.warnedDisabled[channel] {
		p.warnedDisabled[channel] = true
		log.Printf("WARN the %s channel is disabled; its queued notifications wait", channel)
	}
}

// sender returns the function that sends row r and whether its channel is
// enabled.
func (p *Poller) sender(r row) (func(ctx context.Context, eventID int64) (string, error), bool) {
	switch r.channel {
	case outbox.ChannelTelegram:
		if p.Senders.Telegram == nil {
			return nil, false
		}
		return p.telegramSender(r), true
	case outbox.ChannelEmail:
		if p.Senders.Email == nil {
			return nil, false
		}
		return func(ctx context.Context, eventID int64) (string, error) {
			d, err := p.loadDiscovered(ctx, eventID)
			if err != nil {
				return "", err
			}
			return p.Senders.Email(ctx, event.Purchased{
				EventID: d.EventID, Slug: d.Slug, Title: d.Title, Venue: d.Venue, Category: d.Category,
				EventDate: d.EventDate, URL: d.URL, ImageURL: d.ImageURL, PurchasedAt: p.Now().UTC(),
			})
		}, true
	}
	return func(context.Context, int64) (string, error) {
		return "", fmt.Errorf("unknown notification channel %q", r.channel)
	}, true
}

// telegramSender sends the event's announcement, or the alert for r's change
// when it has one.
func (p *Poller) telegramSender(r row) func(ctx context.Context, eventID int64) (string, error) {
	return func(ctx context.Context, eventID int64) (string, error) {
		send, err := p.telegramMessage(ctx, eventID, r.changeID)
		if err != nil {
			return "", err
		}
		if err := p.paceTelegram(ctx); err != nil {
			return "", err
		}
		if err := p.stillWanted(ctx, r); err != nil {
			return "", err
		}
		// Deferred so that a panic counts too: the sender may have
		// posted before it panicked.
		defer func() { p.lastTelegram = p.Now() }()
		return send(ctx)
	}
}

// errWithdrawn means a change alert is not to be sent after all.
var errWithdrawn = errors.New("the alert is withdrawn")

// stillWanted is the last look before a change alert goes out: its row may
// have been withdrawn since it was selected, or its event removed on the
// dashboard.
func (p *Poller) stillWanted(ctx context.Context, r row) error {
	if !r.changeID.Valid {
		return nil
	}
	var one int
	err := p.DB.QueryRowContext(ctx, `
		SELECT 1 FROM notifications AS n JOIN events AS e ON e.id = n.event_id
		WHERE n.id = ? AND n.status = 'pending' AND e.hidden = 0`, r.id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return errWithdrawn
	}
	return err
}

// withdraw deletes a row that is not to be sent: it is no failure.
func (p *Poller) withdraw(ctx context.Context, r row) {
	if _, err := p.DB.ExecContext(ctx, `DELETE FROM notifications WHERE id = ? AND status = 'pending'`, r.id); err != nil {
		log.Printf("ERROR withdrawing notification %d: %v", r.id, err)
		return
	}
	log.Printf("Withdrew the change alert %d for event %d", r.id, r.eventID)
}

// telegramMessage loads what is to be sent and returns the call that sends it.
func (p *Poller) telegramMessage(ctx context.Context, eventID int64, changeID sql.NullInt64) (func(context.Context) (string, error), error) {
	d, err := p.loadDiscovered(ctx, eventID)
	if err != nil {
		return nil, err
	}
	if !changeID.Valid {
		return func(ctx context.Context) (string, error) { return p.Senders.Telegram(ctx, *d) }, nil
	}
	c := event.Changed{EventID: eventID, Title: d.Title, Venue: d.Venue, URL: d.URL}
	err = p.DB.QueryRowContext(ctx, `
		SELECT c.kind, COALESCE(c.old_date, ''), COALESCE(c.new_date, ''), e.purchased
		FROM event_changes c JOIN events e ON e.id = c.event_id WHERE c.id = ?`, changeID.Int64).
		Scan(&c.Kind, &c.OldDate, &c.NewDate, &c.Purchased)
	if err != nil {
		return nil, fmt.Errorf("load change %d: %w", changeID.Int64, err)
	}
	return func(ctx context.Context) (string, error) { return p.Senders.Change(ctx, c) }, nil
}

// paceTelegram waits until TelegramGap has passed since the last send.
func (p *Poller) paceTelegram(ctx context.Context) error {
	if p.TelegramGap <= 0 || p.lastTelegram.IsZero() {
		return nil
	}
	return p.Sleep(ctx, p.TelegramGap-p.Now().Sub(p.lastTelegram))
}

// errEventGone means the event row a notification points at no longer
// exists; retrying cannot help.
var errEventGone = errors.New("the event is gone")

func (p *Poller) loadDiscovered(ctx context.Context, eventID int64) (*event.Discovered, error) {
	var d event.Discovered
	var venue, category, date, image, hub sql.NullString
	err := p.DB.QueryRowContext(ctx, `
		SELECT id, slug, title, venue, category, event_date, url, image_url, hub_slug FROM events WHERE id = ?`, eventID).
		Scan(&d.EventID, &d.Slug, &d.Title, &venue, &category, &date, &d.URL, &image, &hub)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errEventGone
	}
	if err != nil {
		return nil, fmt.Errorf("load event %d: %w", eventID, err)
	}
	d.Venue, d.Category, d.EventDate, d.ImageURL, d.HubSlug = venue.String, category.String, date.String, image.String, hub.String
	d.Reason = event.ReasonDiscovered
	return &d, nil
}

func (p *Poller) recordSuccess(ctx context.Context, r row, messageID string) {
	now := outbox.Format(p.Now())
	var msg any
	if r.channel == outbox.ChannelTelegram {
		msg = messageID
	}
	changed, err := p.finish(ctx, r, `
		UPDATE notifications SET status = 'sent', telegram_message_id = ?, confirmed_at = ?, error = NULL, next_attempt_at = NULL
		WHERE id = ? AND status = 'pending'`, []any{msg, now, r.id}, "sent", nil)
	if err != nil {
		// The message went out; the row stays due and goes out again after
		// a restart. Say so loudly: this is the duplicate window.
		log.Printf("ERROR notification %d (%s, event %d) was sent but not recorded: %v", r.id, r.channel, r.eventID, err)
		return
	}
	if changed {
		log.Printf("Sent %s notification %d for event %d", r.channel, r.id, r.eventID)
	}
}

// finish updates the notification row and, for an invite, the event's invite
// state in one transaction, so a crash cannot leave one without the other.
// The event shows the newest invite row's outcome: an older row finishing
// late (after an untick and a tick) does not overwrite it.
func (p *Poller) finish(ctx context.Context, r row, query string, args []any, inviteStatus string, inviteErr *string) (bool, error) {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	if r.channel == outbox.ChannelEmail {
		if _, err := tx.ExecContext(ctx, `
			UPDATE events SET invite_status = ?, invite_error = ?
			WHERE id = ? AND ? = (SELECT MAX(id) FROM notifications WHERE event_id = ? AND channel = 'email')`,
			inviteStatus, inviteErr, r.eventID, r.id, r.eventID); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func (p *Poller) recordFailure(ctx context.Context, r row, attempts int, cause error) {
	now := p.Now()
	msg := cause.Error()
	if errors.Is(cause, errEventGone) || attempts >= outbox.MaxAttempts {
		changed, err := p.finish(ctx, r, `
			UPDATE notifications SET status = 'failed', error = ?, confirmed_at = ?, next_attempt_at = NULL
			WHERE id = ? AND status = 'pending'`, []any{msg, outbox.Format(now), r.id}, "failed", &msg)
		if err != nil {
			log.Printf("ERROR parking notification %d: %v", r.id, err)
			return
		}
		if changed {
			log.Printf("Giving up on %s notification %d for event %d after %d attempt(s): %v", r.channel, r.id, r.eventID, attempts, cause)
		}
		return
	}

	wait := outbox.BackoffAfter(attempts)
	var rl *telegram.RateLimitedError
	if errors.As(cause, &rl) {
		wait = max(wait, rl.RetryAfter+time.Second)
	}
	if _, err := p.DB.ExecContext(ctx, `
		UPDATE notifications SET error = ?, next_attempt_at = ? WHERE id = ? AND status = 'pending'`,
		msg, outbox.Format(now.Add(wait)), r.id); err != nil {
		log.Printf("ERROR scheduling the retry of notification %d: %v", r.id, err)
		return
	}
	log.Printf("Failed to send %s notification %d for event %d (attempt %d/%d): %v. Retrying in %v",
		r.channel, r.id, r.eventID, attempts, outbox.MaxAttempts, cause, wait)
}
