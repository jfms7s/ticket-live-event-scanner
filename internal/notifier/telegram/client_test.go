package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// TestSendTelegramMessageSuccess tests successful Telegram API response
func TestSendTelegramMessageSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify request method and path
		if r.Method != "POST" {
			t.Errorf("expected POST, got %s", r.Method)
		}

		// Verify form data
		if err := r.ParseForm(); err != nil {
			t.Fatalf("failed to parse form: %v", err)
		}

		if r.FormValue("chat_id") != "test-chat-id" {
			t.Errorf("unexpected chat_id: %s", r.FormValue("chat_id"))
		}

		if r.FormValue("parse_mode") != "HTML" {
			t.Errorf("unexpected parse_mode: %s", r.FormValue("parse_mode"))
		}

		// Respond with success
		resp := map[string]interface{}{
			"ok": true,
			"result": map[string]interface{}{
				"message_id": int64(12345),
			},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	// Replace default client with test server
	originalClient := http.DefaultClient
	http.DefaultClient.Transport = &http.Transport{
		DisableKeepAlives: true,
	}
	defer func() { http.DefaultClient = originalClient }()

	// Create a test request to use server URL
	ctx := context.Background()
	disc := event.Discovered{
		EventID:   123,
		Title:     "Test Event",
		Venue:     "Test Venue",
		Category:  "Test Category",
		EventDate: "2026-08-22",
		URL:       "https://example.com/event",
	}

	// Manually call the API using a custom client
	messageID, err := sendTelegramMessage(ctx, http.DefaultClient, server.URL, "test-chat-id", disc)
	if err != nil {
		t.Fatalf("SendTelegramMessage failed: %v", err)
	}

	if messageID != "12345" {
		t.Errorf("expected messageID '12345', got '%s'", messageID)
	}
}

// TestSendTelegramMessageWithImage tests that an event with an image is
// sent via sendPhoto (poster inline) with the formatted message as its
// caption, rather than a plain sendMessage.
func TestSendTelegramMessageWithImage(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path

		if err := r.ParseForm(); err != nil {
			t.Fatalf("failed to parse form: %v", err)
		}

		if r.FormValue("photo") != "https://example.com/poster.jpg" {
			t.Errorf("expected photo URL in form, got %q", r.FormValue("photo"))
		}
		if r.FormValue("caption") == "" {
			t.Error("expected non-empty caption")
		}
		if r.FormValue("text") != "" {
			t.Errorf("expected no 'text' field on a photo message, got %q", r.FormValue("text"))
		}

		resp := map[string]interface{}{
			"ok":     true,
			"result": map[string]interface{}{"message_id": int64(999)},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	ctx := context.Background()
	disc := event.Discovered{
		EventID:  123,
		Title:    "Test Event",
		Venue:    "Test Venue",
		URL:      "https://example.com/event",
		ImageURL: "https://example.com/poster.jpg",
	}

	messageID, err := sendTelegramMessage(ctx, http.DefaultClient, server.URL, "test-chat-id", disc)
	if err != nil {
		t.Fatalf("sendTelegramMessage failed: %v", err)
	}
	if messageID != "999" {
		t.Errorf("expected messageID '999', got '%s'", messageID)
	}
	if gotPath != "/sendPhoto" {
		t.Errorf("expected request to /sendPhoto, got %q", gotPath)
	}
}

// TestSendTelegramMessageImageCaptionTooLong tests that an event with an
// image but a message too long for Telegram's photo caption limit falls
// back to a plain sendMessage instead of failing outright.
func TestSendTelegramMessageImageCaptionTooLong(t *testing.T) {
	var gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		resp := map[string]interface{}{
			"ok":     true,
			"result": map[string]interface{}{"message_id": int64(1)},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	ctx := context.Background()
	disc := event.Discovered{
		EventID:  123,
		Title:    strings.Repeat("A very long title ", 100), // well over 1024 chars
		URL:      "https://example.com/event",
		ImageURL: "https://example.com/poster.jpg",
	}

	if _, err := sendTelegramMessage(ctx, http.DefaultClient, server.URL, "test-chat-id", disc); err != nil {
		t.Fatalf("sendTelegramMessage failed: %v", err)
	}
	if gotPath != "/sendMessage" {
		t.Errorf("expected fallback to /sendMessage for an oversized caption, got %q", gotPath)
	}
}

// TestSendTelegramMessageFailures covers the replies that must come back
// as an error with an empty message id.
func TestSendTelegramMessageFailures(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"non-2xx HTTP status", http.StatusUnauthorized, "unauthorized"},
		{"ok=false", http.StatusOK, `{"ok":false,"error_code":400}`},
		{"malformed JSON", http.StatusOK, "not valid json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body))
			}))
			defer server.Close()

			disc := event.Discovered{EventID: 123, Title: "Test Event", URL: "https://example.com/event"}
			messageID, err := sendTelegramMessage(context.Background(), http.DefaultClient, server.URL, "test-chat-id", disc)
			if err == nil {
				t.Errorf("expected error, got success with messageID %s", messageID)
			}
			if messageID != "" {
				t.Errorf("expected empty messageID on error, got %s", messageID)
			}
		})
	}
}

// stubDefaultTransport answers every request the exported senders make to
// api.telegram.org with a canned Bot API reply, and returns the paths seen.
func stubDefaultTransport(t *testing.T, body string) *[]string {
	t.Helper()
	var paths []string
	old := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Host+r.URL.Path)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = old })
	return &paths
}

func TestExportedSendersPostToTheBotAPI(t *testing.T) {
	paths := stubDefaultTransport(t, `{"ok":true,"result":{"message_id":5}}`)

	id, err := SendTelegramMessage(context.Background(), "tok", "chat", event.Discovered{EventID: 1, Title: "T", URL: "https://example.com"})
	if err != nil || id != "5" {
		t.Fatalf("SendTelegramMessage() = %q, %v", id, err)
	}
	id, err = SendText(context.Background(), "tok", "chat", "<b>hi</b>")
	if err != nil || id != "5" {
		t.Fatalf("SendText() = %q, %v", id, err)
	}
	want := []string{"api.telegram.org/bottok/sendMessage", "api.telegram.org/bottok/sendMessage"}
	if !reflect.DeepEqual(*paths, want) {
		t.Errorf("requests = %v, want %v", *paths, want)
	}
}

// A 2xx reply that cannot be read as Telegram's answer probably means the
// message went out: the outcome is unknown, so a caller does not post it
// again. ok=false is Telegram saying the message was not sent: a known
// failure, safe to retry.
func TestSendTextOutcomeOfA2xxReply(t *testing.T) {
	for name, tc := range map[string]struct {
		body        string
		wantUnknown bool
	}{
		"not JSON":                 {body: "<html>upstream proxy</html>", wantUnknown: true},
		"truncated":                {body: `{"ok":true,"result":{"message_id":7`, wantUnknown: true},
		"empty":                    {body: "", wantUnknown: true},
		"ok=false with error code": {body: `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`, wantUnknown: false},
		"ok=false, no error code":  {body: `{"ok":false}`, wantUnknown: false},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			id, err := sendText(context.Background(), server.Client(), server.URL+"/botTOKEN", "chat", "hi")
			if err == nil {
				t.Fatalf("sendText = %q, nil; want an error", id)
			}
			if got := errors.Is(err, ErrDeliveryUnknown); got != tc.wantUnknown {
				t.Errorf("errors.Is(%v, ErrDeliveryUnknown) = %v, want %v", err, got, tc.wantUnknown)
			}
		})
	}
}

// A non-2xx reply is a known failure only when it is Telegram's own
// ok=false answer below 500 (or a 429, rate limited). A 5xx, from Telegram's
// front end or a proxy, says nothing about whether the message went out, nor
// does a reply that is not Telegram's JSON: the outcome is unknown.
func TestSendTextOutcomeOfANon2xxReply(t *testing.T) {
	const okFalse = `{"ok":false,"error_code":%d,"description":"Bad Gateway"}`
	type tc struct {
		status      int
		body        string
		wantUnknown bool
		wantLimited bool
	}
	cases := map[string]tc{
		"400 ok=false":             {status: 400, body: `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`},
		"403 ok=false":             {status: 403, body: `{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked"}`},
		"400 HTML":                 {status: 400, body: "<html>400 Bad Request</html>", wantUnknown: true},
		"401 plain text":           {status: 401, body: "unauthorized", wantUnknown: true},
		"404 empty":                {status: 404, body: "", wantUnknown: true},
		"400 JSON without ok":      {status: 400, body: `{"error":"bad"}`, wantUnknown: true},
		"429 with retry_after":     {status: 429, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":7}}`, wantLimited: true},
		"429 HTML":                 {status: 429, body: "<html>slow down</html>", wantLimited: true},
		"200 ok=false still known": {status: 200, body: `{"ok":false,"error_code":400}`},
	}
	for _, status := range []int{500, 502, 503, 504} {
		cases[fmt.Sprintf("%d HTML", status)] = tc{status: status, body: "<html><body>Bad Gateway</body></html>", wantUnknown: true}
		cases[fmt.Sprintf("%d empty", status)] = tc{status: status, body: "", wantUnknown: true}
		cases[fmt.Sprintf("%d JSON ok=false", status)] = tc{status: status, body: fmt.Sprintf(okFalse, status), wantUnknown: true}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()

			id, err := sendText(context.Background(), server.Client(), server.URL+"/botSECRET-TOKEN", "chat", "hi")
			if err == nil {
				t.Fatalf("sendText = %q, nil; want an error", id)
			}
			if got := errors.Is(err, ErrDeliveryUnknown); got != tc.wantUnknown {
				t.Errorf("errors.Is(%v, ErrDeliveryUnknown) = %v, want %v", err, got, tc.wantUnknown)
			}
			var rl *RateLimitedError
			if got := errors.As(err, &rl); got != tc.wantLimited {
				t.Errorf("errors.As(%v, *RateLimitedError) = %v, want %v", err, got, tc.wantLimited)
			}
			if !tc.wantLimited && tc.status != 200 && !strings.Contains(err.Error(), fmt.Sprint(tc.status)) {
				t.Errorf("error %q does not name the status %d", err, tc.status)
			}
			if strings.Contains(err.Error(), "SECRET-TOKEN") {
				t.Errorf("error %q contains the token", err)
			}
		})
	}
}

// A body that echoes the request URL does not leak the token into the error.
func TestSendTextNon2xxErrorRedactsTheToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintf(w, "<html>upstream error for %s</html>", r.URL.Path)
	}))
	defer server.Close()

	_, err := sendText(context.Background(), server.Client(), server.URL+"/botSECRET-TOKEN", "chat", "hi")
	if !errors.Is(err, ErrDeliveryUnknown) {
		t.Fatalf("err = %v, want ErrDeliveryUnknown", err)
	}
	if strings.Contains(err.Error(), "SECRET-TOKEN") || !strings.Contains(err.Error(), "<redacted>") {
		t.Errorf("error %q, want the token redacted", err)
	}
}

func TestSendTextSendsHTMLWithoutPreviews(t *testing.T) {
	var form map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("path = %s, want sendMessage", r.URL.Path)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		form = map[string]string{}
		for k := range r.PostForm {
			form[k] = r.PostForm.Get(k)
		}
		fmt.Fprint(w, `{"ok":true,"result":{"message_id":77}}`)
	}))
	defer server.Close()

	id, err := sendText(context.Background(), server.Client(), server.URL+"/botTOKEN", "chat", "<b>Week</b>")
	if err != nil || id != "77" {
		t.Fatalf("sendText = %q, %v", id, err)
	}
	if form["text"] != "<b>Week</b>" || form["parse_mode"] != "HTML" || form["disable_web_page_preview"] != "true" || form["chat_id"] != "chat" {
		t.Errorf("form = %v", form)
	}
}
