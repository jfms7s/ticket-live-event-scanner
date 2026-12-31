package telegram

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

func TestFormatChanged(t *testing.T) {
	base := event.Changed{Title: `Tom & <Jerry>`, Venue: `"Casa" <1>`, URL: "https://x.test/e?a=1&b=2",
		OldDate: "2026-11-08T21:00", NewDate: "2026-11-15T21:00"}
	const title, link = "<b>Tom &amp; &lt;Jerry&gt;</b>", `<a href="https://x.test/e?a=1&amp;b=2">View Event</a>`

	moved := base
	moved.Kind = event.ChangeDate
	gone := base
	gone.Kind = event.ChangeRemoved
	owned := gone
	owned.Purchased = true

	for name, tc := range map[string]struct {
		in   event.Changed
		want string
	}{
		"moved": {moved, "📅 Date moved: " + title + "\n8 Nov 2026 → 15 Nov 2026\n<i>&quot;Casa&quot; &lt;1&gt;</i>\n" + link},
		"gone":  {gone, "⚠️ No longer listed: " + title + " (was 8 Nov 2026)\nIt may be cancelled or moved.\n" + link},
		"owned": {owned, "⚠️ No longer listed: " + title + " (was 8 Nov 2026)\nIt may be cancelled or moved. You have a ticket.\n" + link},
	} {
		if got := formatChanged(tc.in); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}

func TestFormatChangedFitsTelegram(t *testing.T) {
	long := strings.Repeat("é&", 5000)
	got := formatChanged(event.Changed{Kind: event.ChangeDate, Title: long, Venue: long, OldDate: "2026-11-08", NewDate: "2026-11-15"})
	if n := utf8.RuneCountInString(got); n > 4096 || !utf8.ValidString(got) {
		t.Errorf("message is %d characters", n)
	}
}

func TestSendChangedIsAPlainMessage(t *testing.T) {
	var path, text, preview string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, text, preview = r.URL.Path, r.FormValue("text"), r.FormValue("disable_web_page_preview")
		io.WriteString(w, `{"ok":true,"result":{"message_id":7}}`)
	}))
	defer srv.Close()

	c := event.Changed{Kind: event.ChangeRemoved, Title: "T", OldDate: "2026-11-08"}
	id, err := sendChanged(context.Background(), srv.Client(), srv.URL, "1", c)
	if err != nil || id != "7" || path != "/sendMessage" || text != formatChanged(c) || preview != "true" {
		t.Errorf("id %q err %v path %q text %q preview %q", id, err, path, text, preview)
	}
}

// The public sender; the cancelled context stops it before any request.
func TestSendChangedWithACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SendChanged(ctx, "tok", "1", event.Changed{OldDate: "soon"}); err == nil {
		t.Error("SendChanged = nil error")
	}
}
