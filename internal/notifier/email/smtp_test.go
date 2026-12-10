package email

import (
	"bufio"
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jfms7s/ticket-live-event-scanner/internal/event"
)

// fakeSMTP is a minimal scripted SMTP server on 127.0.0.1 for one
// connection. It greets with 220, answers EHLO with caps, and accepts
// MAIL/RCPT/DATA/QUIT. With silent set it greets and then never answers.
type fakeSMTP struct {
	ln     net.Listener
	caps   []string
	silent bool
	hangup bool // close the connection on EHLO
	// replies overrides the answer to a verb (upper case), e.g.
	// "MAIL": "550 no". "DATA-END" overrides the reply after the body.
	replies map[string]string

	mu   sync.Mutex
	cmds []string
	data string
}

func startFakeSMTP(t *testing.T, caps []string, silent bool) *fakeSMTP {
	t.Helper()
	return serveFakeSMTP(t, &fakeSMTP{caps: caps, silent: silent})
}

// serveFakeSMTP listens on 127.0.0.1:0 and serves s, whose script fields
// must be set before the call.
func serveFakeSMTP(t *testing.T, s *fakeSMTP) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s.ln = ln
	t.Cleanup(func() { ln.Close() })
	go s.serve()
	return s
}

func (s *fakeSMTP) cfg() SMTPConfig {
	addr := s.ln.Addr().(*net.TCPAddr)
	return SMTPConfig{Host: "127.0.0.1", Port: addr.Port, From: "noreply@example.com"}
}

func (s *fakeSMTP) commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.cmds...)
}

func (s *fakeSMTP) received() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data
}

func (s *fakeSMTP) serve() {
	conn, err := s.ln.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	reply := func(line string) { conn.Write([]byte(line + "\r\n")) }

	reply("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.record(line)
		if s.silent {
			continue // read and never answer
		}
		if s.hangup {
			return
		}
		verb := strings.ToUpper(strings.SplitN(line, " ", 2)[0])
		if override, ok := s.replies[verb]; ok {
			reply(override)
			continue
		}
		if !s.handle(verb, r, reply) {
			return
		}
	}
}

func (s *fakeSMTP) record(line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cmds = append(s.cmds, line)
}

// handle answers one command and reports whether to keep serving.
func (s *fakeSMTP) handle(verb string, r *bufio.Reader, reply func(string)) bool {
	switch verb {
	case "EHLO", "HELO":
		s.replyCaps(reply)
	case "MAIL", "RCPT", "RSET", "NOOP":
		reply("250 OK")
	case "AUTH":
		reply("235 authenticated")
	case "DATA":
		return s.receiveData(r, reply)
	case "QUIT":
		reply("221 bye")
		return false
	default:
		reply("502 not implemented")
	}
	return true
}

func (s *fakeSMTP) replyCaps(reply func(string)) {
	if len(s.caps) == 0 {
		reply("250 fake")
		return
	}
	reply("250-fake")
	for i, c := range s.caps {
		if i == len(s.caps)-1 {
			reply("250 " + c)
		} else {
			reply("250-" + c)
		}
	}
}

func (s *fakeSMTP) receiveData(r *bufio.Reader, reply func(string)) bool {
	reply("354 go ahead")
	var b strings.Builder
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return false
		}
		if l == ".\r\n" {
			break
		}
		b.WriteString(l)
	}
	s.mu.Lock()
	s.data = b.String()
	s.mu.Unlock()
	if end, ok := s.replies["DATA-END"]; ok {
		reply(end)
	} else {
		reply("250 queued")
	}
	return true
}

func hasCommand(cmds []string, prefix string) bool {
	for _, c := range cmds {
		if strings.HasPrefix(strings.ToUpper(c), prefix) {
			return true
		}
	}
	return false
}

func TestSendViaSMTPRefusesWithoutSTARTTLS(t *testing.T) {
	srv := startFakeSMTP(t, []string{"8BITMIME"}, false)
	cfg := srv.cfg()

	err := sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
	if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("sendViaSMTP() error = %v, want one mentioning STARTTLS", err)
	}
	// Give the server a moment to record anything the client sent.
	time.Sleep(50 * time.Millisecond)
	if hasCommand(srv.commands(), "MAIL FROM") {
		t.Errorf("client sent MAIL FROM over cleartext: %v", srv.commands())
	}
}

func TestSendViaSMTPAllowPlaintextDelivers(t *testing.T) {
	srv := startFakeSMTP(t, []string{"8BITMIME"}, false)
	cfg := srv.cfg()
	cfg.AllowPlaintext = true

	err := sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
	if err != nil {
		t.Fatalf("sendViaSMTP() error = %v", err)
	}
	if !strings.Contains(srv.received(), "body") {
		t.Errorf("server did not receive the message, got %q", srv.received())
	}
}

func TestSendViaSMTPRefusesCredentialsWithoutAUTH(t *testing.T) {
	srv := startFakeSMTP(t, []string{"8BITMIME"}, false)
	cfg := srv.cfg()
	cfg.AllowPlaintext = true
	cfg.Username = "user"
	cfg.Password = "pass"

	err := sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
	if err == nil || !strings.Contains(err.Error(), "AUTH") {
		t.Fatalf("sendViaSMTP() error = %v, want one mentioning AUTH", err)
	}
	time.Sleep(50 * time.Millisecond)
	if hasCommand(srv.commands(), "MAIL FROM") {
		t.Errorf("client sent MAIL FROM without authenticating: %v", srv.commands())
	}
}

// runSend runs sendViaSMTP and fails the test if it hasn't returned within
// limit (instead of hanging the test binary).
func runSend(t *testing.T, ctx context.Context, cfg SMTPConfig, limit time.Duration) (time.Duration, error) {
	t.Helper()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- sendViaSMTP(ctx, cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
	}()
	select {
	case err := <-done:
		return time.Since(start), err
	case <-time.After(limit):
		t.Fatalf("sendViaSMTP() still running after %v", limit)
		return 0, nil
	}
}

func TestSendViaSMTPTimeoutCoversWholeConversation(t *testing.T) {
	old := smtpTimeout
	smtpTimeout = 200 * time.Millisecond
	t.Cleanup(func() { smtpTimeout = old })

	srv := startFakeSMTP(t, nil, true) // greets, then never answers EHLO
	elapsed, err := runSend(t, context.Background(), srv.cfg(), 5*time.Second)
	if err == nil {
		t.Fatal("sendViaSMTP() returned nil against a silent server")
	}
	if elapsed > 2*time.Second {
		t.Errorf("sendViaSMTP() took %v, want about smtpTimeout (200ms)", elapsed)
	}
	if strings.Contains(err.Error(), "does not offer") {
		t.Errorf("a timeout is reported as a missing extension: %v", err)
	}
}

func TestSendViaSMTPHangupOnEHLOIsNotSent(t *testing.T) {
	srv := serveFakeSMTP(t, &fakeSMTP{hangup: true})
	cfg := srv.cfg()
	cfg.AllowPlaintext = true

	err := sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
	if err == nil || !strings.Contains(err.Error(), "EHLO") {
		t.Fatalf("sendViaSMTP() error = %v, want one mentioning EHLO", err)
	}
}

func TestSendViaSMTPStopsOnContextCancel(t *testing.T) {
	srv := startFakeSMTP(t, nil, true)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	elapsed, err := runSend(t, ctx, srv.cfg(), 5*time.Second)
	if err == nil {
		t.Fatal("sendViaSMTP() returned nil after ctx was cancelled")
	}
	if elapsed > 2*time.Second {
		t.Errorf("sendViaSMTP() took %v after a 50ms cancel, want prompt return", elapsed)
	}
	if ctx.Err() == nil || !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Errorf("error %v does not say the context was cancelled", err)
	}
}

// sendWith runs sendViaSMTP against a fake server with the given script
// and returns its error.
func sendWith(t *testing.T, srv *fakeSMTP, mutate func(*SMTPConfig)) error {
	t.Helper()
	cfg := srv.cfg()
	cfg.AllowPlaintext = true
	if mutate != nil {
		mutate(&cfg)
	}
	return sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, []byte("Subject: x\r\n\r\nbody\r\n"))
}

func TestSendViaSMTPErrorsAreWrappedPerStage(t *testing.T) {
	withAuth := func(c *SMTPConfig) { c.Username, c.Password = "user", "pass" }
	tests := []struct {
		name    string
		caps    []string
		replies map[string]string
		mutate  func(*SMTPConfig)
		want    string
	}{
		{"starttls rejected", []string{"STARTTLS"}, map[string]string{"STARTTLS": "454 no tls"}, nil, "starttls:"},
		{"auth rejected", []string{"AUTH PLAIN"}, map[string]string{"AUTH": "535 bad credentials"}, withAuth, "smtp auth:"},
		{"mail from rejected", nil, map[string]string{"MAIL": "550 no"}, nil, "MAIL FROM:"},
		{"rcpt rejected", nil, map[string]string{"RCPT": "550 no"}, nil, "RCPT TO a@example.com:"},
		{"data rejected", nil, map[string]string{"DATA": "554 no"}, nil, "DATA:"},
		{"body rejected", nil, map[string]string{"DATA-END": "554 spam"}, nil, "close data writer:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := serveFakeSMTP(t, &fakeSMTP{caps: tt.caps, replies: tt.replies})
			err := sendWith(t, srv, tt.mutate)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want one containing %q", err, tt.want)
			}
		})
	}
}

func TestSendViaSMTPAuthenticatesWhenOffered(t *testing.T) {
	srv := serveFakeSMTP(t, &fakeSMTP{caps: []string{"AUTH PLAIN"}})
	err := sendWith(t, srv, func(c *SMTPConfig) { c.Username, c.Password = "user", "pass" })
	// net/smtp refuses PLAIN over an unencrypted non-localhost link, but
	// 127.0.0.1 is treated as local, so the login must go through.
	if err != nil {
		t.Fatalf("sendViaSMTP() error = %v", err)
	}
	if !hasCommand(srv.commands(), "AUTH PLAIN") {
		t.Errorf("client never authenticated: %v", srv.commands())
	}
}

func TestSendViaSMTPDialFailure(t *testing.T) {
	srv := startFakeSMTP(t, nil, false)
	cfg := srv.cfg()
	srv.ln.Close()
	err := sendViaSMTP(context.Background(), cfg, []string{"a@example.com"}, nil)
	if err == nil || !strings.Contains(err.Error(), "dial smtp server:") {
		t.Fatalf("error = %v, want a dial error", err)
	}
}

func TestSendCalendarEmailDeliversAndReturnsMessageID(t *testing.T) {
	srv := startFakeSMTP(t, nil, false)
	cfg := srv.cfg()
	cfg.AllowPlaintext = true

	id, err := SendCalendarEmail(context.Background(), cfg, []string{"a@example.com"}, testPurchased())
	if err != nil {
		t.Fatalf("SendCalendarEmail() error = %v", err)
	}
	if !strings.HasPrefix(id, "<event-") || !strings.Contains(srv.received(), "Message-ID: "+id) {
		t.Errorf("message id %q not embedded in %q", id, srv.received())
	}
}

func TestSendCalendarEmailWrapsSendErrors(t *testing.T) {
	srv := startFakeSMTP(t, nil, false)
	cfg := srv.cfg() // no AllowPlaintext, no STARTTLS offered
	_, err := SendCalendarEmail(context.Background(), cfg, []string{"a@example.com"}, testPurchased())
	if err == nil || !strings.Contains(err.Error(), "send calendar email for event") {
		t.Fatalf("error = %v, want a wrapped send error", err)
	}
}

func testPurchased() event.Purchased {
	return event.Purchased{EventID: 9, Title: "Show", EventDate: "2026-03-15T21:00", URL: "https://example.com/e/9"}
}
