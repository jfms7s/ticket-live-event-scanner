package channels

import (
	"context"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

var allVars = []string{
	"TELEGRAM_BOT_TOKEN", "TELEGRAM_CHAT_ID", "SMTP_HOST", "SMTP_USERNAME", "SMTP_PASSWORD", "EMAIL_FROM", "EMAIL_TO",
}

func clearAll(t *testing.T) {
	t.Helper()
	for _, k := range allVars {
		t.Setenv(k, "")
	}
}

// A process with no channel configured starts: both are disabled, not fatal.
func TestFromEnvDisablesUnconfiguredChannels(t *testing.T) {
	clearAll(t)
	c := FromEnv()
	if c.Senders.Telegram != nil || c.Senders.Email != nil || c.Digest != nil || c.Enabled["telegram"] || c.Enabled["email"] {
		t.Errorf("channels = %+v, want both disabled", c.Enabled)
	}
	if _, ok := c.Enabled["telegram"]; !ok {
		t.Error("a disabled channel must still appear in the status, as false")
	}
}

func TestFromEnvEnablesWhatIsConfigured(t *testing.T) {
	clearAll(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "tok")
	t.Setenv("TELEGRAM_CHAT_ID", "-100")
	c := FromEnv()
	if c.Senders.Telegram == nil || c.Digest == nil || !c.Enabled["telegram"] || c.Senders.Email != nil || c.Enabled["email"] {
		t.Errorf("channels = %+v, want only telegram", c.Enabled)
	}
}

// A half-configured channel is disabled too, never started with holes.
func TestFromEnvDisablesAHalfConfiguredChannel(t *testing.T) {
	clearAll(t)
	t.Setenv("SMTP_HOST", "smtp.example")
	if c := FromEnv(); c.Enabled["email"] || c.Senders.Email != nil {
		t.Error("email enabled with only SMTP_HOST set")
	}
}

// A typo in an optional value disables that channel; it must not stop the
// process (and so the dashboard).
func TestFromEnvDisablesAChannelWithAMalformedValue(t *testing.T) {
	clearAll(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "tok")
	t.Setenv("TELEGRAM_CHAT_ID", "-100")
	t.Setenv("TELEGRAM_MIN_SEND_INTERVAL", "3sec")
	t.Setenv("SMTP_HOST", "h")
	t.Setenv("SMTP_USERNAME", "u")
	t.Setenv("SMTP_PASSWORD", "p")
	t.Setenv("EMAIL_FROM", "f@x")
	t.Setenv("EMAIL_TO", "t@x")
	t.Setenv("SMTP_PORT", "submission")
	c := FromEnv()
	if c.Enabled["telegram"] || c.Enabled["email"] {
		t.Errorf("enabled %v, want both disabled", c.Enabled)
	}
}

type stubTransport func(*http.Request) (*http.Response, error)

func (f stubTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Fully configured, both channels are enabled and their senders reach the
// right backend: Telegram through a stubbed transport, email through a
// local port nothing listens on.
func TestFromEnvEnablesBothChannelsAndTheirSendersWork(t *testing.T) {
	clearAll(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	t.Setenv("TELEGRAM_BOT_TOKEN", "tok")
	t.Setenv("TELEGRAM_CHAT_ID", "-100")
	t.Setenv("SMTP_HOST", "127.0.0.1")
	t.Setenv("SMTP_PORT", strconv.Itoa(port))
	t.Setenv("SMTP_USERNAME", "u")
	t.Setenv("SMTP_PASSWORD", "p")
	t.Setenv("EMAIL_FROM", "f@example.com")
	t.Setenv("EMAIL_TO", "t@example.com")

	var paths []string
	old := http.DefaultTransport
	http.DefaultTransport = stubTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":3}}`))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })

	c := FromEnv()
	if !c.Enabled["telegram"] || !c.Enabled["email"] || c.Senders.Telegram == nil || c.Senders.Email == nil || c.Digest == nil {
		t.Fatalf("channels = %+v, want both enabled", c.Enabled)
	}

	ctx := context.Background()
	if id, err := c.Senders.Telegram(ctx, event.Discovered{EventID: 1, Title: "T", URL: "https://example.com"}); err != nil || id != "3" {
		t.Errorf("telegram sender = %q, %v", id, err)
	}
	if id, err := c.Digest(ctx, "<b>digest</b>"); err != nil || id != "3" {
		t.Errorf("digest sender = %q, %v", id, err)
	}
	if want := []string{"/bottok/sendMessage", "/bottok/sendMessage"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("telegram requests = %v, want %v", paths, want)
	}
	p := event.Purchased{EventID: 2, Title: "T", EventDate: "2026-03-15T21:00"}
	if _, err := c.Senders.Email(ctx, p); err == nil || !strings.Contains(err.Error(), "dial smtp server") {
		t.Errorf("email sender error = %v, want a dial error", err)
	}
}
