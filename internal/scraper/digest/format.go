package digest

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxMessageLen is Telegram's sendMessage limit, in characters.
const MaxMessageLen = 4096

// Format renders d as one Telegram HTML message. Every piece of stored
// text is escaped and cut to maxTitleLen, and every list is capped, which
// keeps it well under MaxMessageLen (Send still checks).
func Format(d Digest) string {
	var b strings.Builder

	fmt.Fprintf(&b, "🗓 <b>Ticket scanner · week of %s</b>\n", weekRange(d))
	writeUpcoming(&b, d)
	writeNew(&b, d)
	writeHubs(&b, d)
	writeRuns(&b, d)

	return strings.TrimRight(b.String(), "\n")
}

func writeUpcoming(b *strings.Builder, d Digest) {
	b.WriteString("\n<b>Next 14 days</b>\n")
	if d.UpcomingTotal == 0 {
		b.WriteString("No sessions in the next 14 days\n")
	}
	for _, s := range d.Upcoming {
		b.WriteString(upcomingLine(s))
	}
	if more := d.UpcomingTotal - len(d.Upcoming); more > 0 {
		fmt.Fprintf(b, "+%d more\n", more)
	}
}

func upcomingLine(s Session) string {
	var b strings.Builder
	b.WriteString(s.Day.Format("Mon 2 Jan"))
	if s.Time != "" {
		b.WriteString(" " + s.Time)
	}
	b.WriteString(" · " + escape(cut(s.Title)))
	if s.Venue != "" {
		b.WriteString(" · " + escape(cut(s.Venue)))
	}
	if s.Purchased {
		b.WriteString(" ✅")
	}
	b.WriteString("\n")
	return b.String()
}

func writeNew(b *strings.Builder, d Digest) {
	if d.NewCount == 0 {
		b.WriteString("\n<b>Nothing new this week</b>\n")
		return
	}
	fmt.Fprintf(b, "\n<b>New this week: %d</b>\n", d.NewCount)
	for _, t := range d.NewTitles {
		b.WriteString("• " + escape(cut(t)) + "\n")
	}
	if more := d.NewCount - len(d.NewTitles); more > 0 {
		fmt.Fprintf(b, "+%d more\n", more)
	}
}

func writeHubs(b *strings.Builder, d Digest) {
	if len(d.Hubs) == 0 {
		return
	}
	b.WriteString("\n<b>Hubs</b>\n")
	for i, h := range d.Hubs {
		if i == maxHubs {
			fmt.Fprintf(b, "+%d more\n", len(d.Hubs)-maxHubs)
			break
		}
		b.WriteString(escape(cut(HubName(h.Slug))) + ": ")
		if h.Failed {
			fmt.Fprintf(b, "last run failed (%d upcoming before)\n", h.Upcoming)
		} else {
			fmt.Fprintf(b, "%d upcoming\n", h.Upcoming)
		}
	}
}

// writeRuns is always shown: a quiet week and a dead scraper must not read alike.
func writeRuns(b *strings.Builder, d Digest) {
	if d.Runs == 0 {
		b.WriteString("\n⚠️ <b>No scraper run in the last 7 days</b>: the scanner is not watching anything.\n")
		return
	}
	fmt.Fprintf(b, "\n<b>Runs</b>: %s, %d failed\n", plural(d.Runs, "run"), d.FailedRuns)
}

// weekRange is "27 Oct – 2 Nov", or "3 – 9 Nov" within one month.
func weekRange(d Digest) string {
	if d.WeekStart.Month() == d.WeekEnd.Month() {
		return fmt.Sprintf("%d – %s", d.WeekStart.Day(), d.WeekEnd.Format("2 Jan"))
	}
	return d.WeekStart.Format("2 Jan") + " – " + d.WeekEnd.Format("2 Jan")
}

var trailingID = regexp.MustCompile(`-\d+$`)

// HubName turns a hub slug into a name: "auchan-live-academia-maia-98164"
// is "Auchan Live Academia Maia".
func HubName(slug string) string {
	words := strings.Fields(strings.ReplaceAll(trailingID.ReplaceAllString(slug, ""), "-", " "))
	for i, w := range words {
		r, size := utf8.DecodeRuneInString(w)
		words[i] = string(unicode.ToUpper(r)) + w[size:]
	}
	if len(words) == 0 {
		return slug
	}
	return strings.Join(words, " ")
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// cut shortens s to maxTitleLen characters.
func cut(s string) string {
	if utf8.RuneCountInString(s) <= maxTitleLen {
		return s
	}
	r := []rune(s)
	return string(r[:maxTitleLen-1]) + "…"
}

var htmlEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

// escape escapes text for Telegram's HTML parse mode.
func escape(s string) string { return htmlEscaper.Replace(s) }
