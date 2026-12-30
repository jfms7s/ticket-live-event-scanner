package telegram

import (
	"strings"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

func formatTelegramMessage(disc event.Discovered) string {
	var buf strings.Builder

	buf.WriteString("<b>")
	buf.WriteString(htmlEscape(disc.Title))
	buf.WriteString("</b>\n")

	if disc.Venue != "" {
		buf.WriteString("<i>")
		buf.WriteString(htmlEscape(disc.Venue))
		buf.WriteString("</i>\n")
	}

	if disc.Category != "" {
		buf.WriteString("📂 <code>")
		buf.WriteString(htmlEscape(disc.Category))
		buf.WriteString("</code>\n")
	}

	if disc.EventDate != "" {
		buf.WriteString("📅 ")
		buf.WriteString(htmlEscape(strings.Replace(disc.EventDate, "T", " ", 1)))
		buf.WriteString("\n")
	}

	if disc.URL != "" {
		buf.WriteString("<a href=\"")
		buf.WriteString(htmlEscape(disc.URL))
		buf.WriteString("\">View Event</a>")
	}

	return buf.String()
}

// maxAlertFieldLen cuts a change alert's title and venue, which keeps it well
// under Telegram's 4096-character limit.
const maxAlertFieldLen = 200

// formatChanged is the alert for a moved date or a session no longer listed.
func formatChanged(c event.Changed) string {
	title := "<b>" + htmlEscape(clip(c.Title)) + "</b>"
	link := "<a href=\"" + htmlEscape(c.URL) + "\">View Event</a>"
	if c.Kind == event.ChangeRemoved {
		text := "⚠️ No longer listed: " + title + " (was " + dayText(c.OldDate) + ")\nIt may be cancelled or moved."
		if c.Purchased {
			text += " You have a ticket."
		}
		return text + "\n" + link
	}
	text := "📅 Date moved: " + title + "\n" + dayText(c.OldDate) + " → " + dayText(c.NewDate) + "\n"
	if c.Venue != "" {
		text += "<i>" + htmlEscape(clip(c.Venue)) + "</i>\n"
	}
	return text + link
}

// dayText is the day of a stored date as "8 Nov 2026". The scraper only
// reports changes of dates it could read.
func dayText(date string) string {
	day, err := time.Parse(time.DateOnly, date[:min(len(date), len(time.DateOnly))])
	if err != nil {
		return htmlEscape(date)
	}
	return day.Format("2 Jan 2006")
}

func clip(s string) string {
	if r := []rune(s); len(r) > maxAlertFieldLen {
		return string(r[:maxAlertFieldLen]) + "…"
	}
	return s
}

func htmlEscape(s string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\"", "&quot;",
		"'", "&#39;",
	).Replace(s)
}
