// Package telegram sends event notifications through the Telegram Bot API.
package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// maxPhotoCaptionLen is Telegram's limit on sendPhoto captions — shorter
// than sendMessage's 4096-char text limit, so a message that doesn't fit
// falls back to a plain text message instead of a captioned photo.
const maxPhotoCaptionLen = 1024

// SendTelegramMessage sends a message to Telegram and returns the message_id on success.
func SendTelegramMessage(ctx context.Context, botToken, chatID string, disc event.Discovered) (string, error) {
	// A stuck request must not hold the poller.
	client := &http.Client{Timeout: 20 * time.Second}
	apiBaseURL := fmt.Sprintf("https://api.telegram.org/bot%s", botToken)
	return sendTelegramMessage(ctx, client, apiBaseURL, chatID, disc)
}

// sendTelegramMessage sends disc to chatID via the Telegram Bot API rooted
// at apiBaseURL, returning the resulting message_id. When disc has an
// image and the formatted message fits Telegram's caption limit, it's sent
// as a photo with the event details as its caption (so the poster shows
// inline in the chat); otherwise it falls back to a plain text message.
func sendTelegramMessage(ctx context.Context, client *http.Client, apiBaseURL, chatID string, disc event.Discovered) (string, error) {
	messageText := formatTelegramMessage(disc)

	method := "sendMessage"
	data := url.Values{
		"chat_id":    {chatID},
		"text":       {messageText},
		"parse_mode": {"HTML"},
	}

	if disc.ImageURL != "" && len(messageText) <= maxPhotoCaptionLen {
		method = "sendPhoto"
		data = url.Values{
			"chat_id":    {chatID},
			"photo":      {disc.ImageURL},
			"caption":    {messageText},
			"parse_mode": {"HTML"},
		}
	}

	return post(ctx, client, apiBaseURL, method, data)
}

// SendText sends text (Telegram HTML, already escaped by the caller) as a
// plain message with link previews off, and returns its message_id. It is
// for the weekly digest.
func SendText(ctx context.Context, botToken, chatID, text string) (string, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	apiBaseURL := fmt.Sprintf("https://api.telegram.org/bot%s", botToken)
	return sendText(ctx, client, apiBaseURL, chatID, text)
}

func sendText(ctx context.Context, client *http.Client, apiBaseURL, chatID, text string) (string, error) {
	return post(ctx, client, apiBaseURL, "sendMessage", url.Values{
		"chat_id":                  {chatID},
		"text":                     {text},
		"parse_mode":               {"HTML"},
		"disable_web_page_preview": {"true"},
	})
}

// SendChanged posts the alert for a change to a stored session, as a plain
// message, and returns its message_id.
func SendChanged(ctx context.Context, botToken, chatID string, c event.Changed) (string, error) {
	client := &http.Client{Timeout: 20 * time.Second}
	apiBaseURL := fmt.Sprintf("https://api.telegram.org/bot%s", botToken)
	return sendChanged(ctx, client, apiBaseURL, chatID, c)
}

func sendChanged(ctx context.Context, client *http.Client, apiBaseURL, chatID string, c event.Changed) (string, error) {
	return sendText(ctx, client, apiBaseURL, chatID, formatChanged(c))
}

// post calls a Bot API method with form data and returns the sent
// message's message_id.
func post(ctx context.Context, client *http.Client, apiBaseURL, method string, data url.Values) (string, error) {
	apiURL := fmt.Sprintf("%s/%s", apiBaseURL, method)

	req, err := http.NewRequestWithContext(ctx, "POST", apiURL, strings.NewReader(data.Encode()))
	if err != nil {
		return "", requestError(method, apiBaseURL, err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrDeliveryUnknown, requestError(method, apiBaseURL, err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("%w: read response body: %w", ErrDeliveryUnknown, err)
	}

	if resp.StatusCode == http.StatusTooManyRequests {
		return "", rateLimited(body)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", statusFailure(resp.StatusCode, body, apiBaseURL)
	}
	return parseMessageID(body)
}

// statusFailure is the error for a non-2xx, non-429 reply.
func statusFailure(status int, body []byte, apiBaseURL string) error {
	statusErr := redactToken(fmt.Errorf("telegram API returned %d: %s", status, string(body)), apiBaseURL)
	// Only Telegram's own ok=false answer says the message was not sent.
	// A 5xx (Telegram's front end or a proxy timing out on the request)
	// or a reply that is not Telegram's JSON says nothing about it.
	if status >= 500 || !refused(body) {
		return fmt.Errorf("%w: %w", ErrDeliveryUnknown, statusErr)
	}
	return statusErr
}

// parseMessageID reads the message_id out of a 2xx Bot API reply.
func parseMessageID(body []byte) (string, error) {
	var telegramResp struct {
		OK     bool `json:"ok"`
		Error  int  `json:"error_code"`
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}

	// A 2xx reply that is not Telegram's JSON (cut off, or a proxy's page)
	// most likely follows a message that went out: the outcome is unknown.
	if err := json.Unmarshal(body, &telegramResp); err != nil {
		return "", fmt.Errorf("%w: parse telegram response: %w", ErrDeliveryUnknown, err)
	}

	// ok=false is Telegram's answer that the request failed and the message
	// was not sent: a known failure.
	if !telegramResp.OK {
		if telegramResp.Error != 0 {
			return "", fmt.Errorf("telegram error code %d", telegramResp.Error)
		}
		return "", fmt.Errorf("telegram API returned ok=false")
	}

	return strconv.FormatInt(telegramResp.Result.MessageID, 10), nil
}

// refused reports whether body is Telegram's JSON answer with ok=false.
func refused(body []byte) bool {
	var r struct {
		OK *bool `json:"ok"`
	}
	return json.Unmarshal(body, &r) == nil && r.OK != nil && !*r.OK
}

// ErrDeliveryUnknown marks a failure after the request may have reached
// Telegram (a transport error or timeout, a cut-off response, a 2xx reply
// that cannot be parsed, a 5xx, a non-2xx reply that is not Telegram's
// ok=false): the message may have been delivered. sendMessage has no
// idempotency key, so a caller that must not post twice should not retry
// these.
var ErrDeliveryUnknown = errors.New("telegram delivery unknown")

// requestError wraps a request-creation or transport error without the
// request URL, which embeds the bot token. net/http returns these as
// *url.Error, whose text includes the full URL, so it's unwrapped to its
// cause; redactToken is a backstop for any cause that repeats the URL.
func requestError(method, apiBaseURL string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return redactToken(fmt.Errorf("telegram %s request failed: %w", method, err), apiBaseURL)
}

// redactToken replaces the bot token (the part of apiBaseURL after "/bot")
// in err's text with "<redacted>".
func redactToken(err error, apiBaseURL string) error {
	i := strings.LastIndex(apiBaseURL, "/bot")
	if i < 0 {
		return err
	}
	token := apiBaseURL[i+len("/bot"):]
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "<redacted>"))
}

// defaultRetryAfter is used when a 429 doesn't say how long to wait.
const defaultRetryAfter = 30 * time.Second

// RateLimitedError is Telegram's 429 Too Many Requests: the bot must wait
// RetryAfter before sending again. Its text carries no URL or token.
type RateLimitedError struct {
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("telegram rate limited, retry after %v", e.RetryAfter)
}

// rateLimited builds the RateLimitedError for a 429 response body
// ({"parameters":{"retry_after":N}}, N in seconds).
func rateLimited(body []byte) error {
	var resp struct {
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	retryAfter := defaultRetryAfter
	if err := json.Unmarshal(body, &resp); err == nil && resp.Parameters.RetryAfter > 0 {
		retryAfter = time.Duration(resp.Parameters.RetryAfter) * time.Second
	}
	return &RateLimitedError{RetryAfter: retryAfter}
}
