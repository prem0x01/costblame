package email

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// server is a small SMTP server that behaves as told and keeps what it is sent.
type server struct {
	implicitTLS, noStartTLS bool
	auth                    string // what it offers after encryption
	refuse                  string // recipient it rejects
	silent                  bool

	cert tls.Certificate
	pool *x509.CertPool
	port int

	mu     sync.Mutex
	login  string // "user/password" it was given
	inTLS  bool   // whether that came over TLS
	rcpts  []string
	bodies []string
}

func (s *server) start(t *testing.T) *server {
	t.Helper()
	ts := httptest.NewTLSServer(nil) // only for its certificate, valid for 127.0.0.1
	s.cert, s.pool = ts.TLS.Certificates[0], x509.NewCertPool()
	s.pool.AddCert(ts.Certificate())
	ts.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	s.port = l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *server) serve(c net.Conn) {
	defer c.Close()
	if s.silent {
		_, _ = io.Copy(io.Discard, c)
		return
	}
	secure := false
	if s.implicitTLS {
		c, secure = tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}}), true
	}
	r := bufio.NewReader(c)
	say := func(l string) { _, _ = io.WriteString(c, l+"\r\n") }
	read := func() string { l, _ := r.ReadString('\n'); return strings.TrimRight(l, "\r\n") }
	ask := func(q string) string {
		say("334 " + base64.StdEncoding.EncodeToString([]byte(q)))
		b, _ := base64.StdEncoding.DecodeString(read())
		return string(b)
	}
	signedIn := func(user, pass string) {
		s.mu.Lock()
		s.login, s.inTLS = user+"/"+pass, secure
		s.mu.Unlock()
		if pass != "right" {
			say("535 5.7.8 bad credentials")
			return
		}
		say("235 ok")
	}
	say("220 test")
	for {
		line := read()
		switch cmd := strings.ToUpper(line); {
		case line == "":
			return
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-test")
			if !secure && !s.noStartTLS {
				say("250-STARTTLS")
			}
			if s.auth != "" {
				say("250-AUTH " + s.auth)
			}
			say("250 8BITMIME")
		case cmd == "STARTTLS":
			say("220 go")
			tc := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{s.cert}})
			c, secure, r = tc, true, bufio.NewReader(tc)
		case strings.HasPrefix(cmd, "AUTH PLAIN "):
			b, _ := base64.StdEncoding.DecodeString(line[11:])
			p := strings.Split(string(b), "\x00")
			signedIn(p[1], p[2])
		case cmd == "AUTH LOGIN":
			signedIn(ask("Username:"), ask("Password:"))
		case strings.HasPrefix(cmd, "RCPT"):
			if s.refuse != "" && strings.Contains(line, s.refuse) {
				say("550 5.1.1 no such user")
				continue
			}
			s.mu.Lock()
			s.rcpts = append(s.rcpts, line)
			s.mu.Unlock()
			say("250 ok")
		case cmd == "DATA":
			say("354 go")
			var b strings.Builder
			for l := read(); l != "."; l = read() {
				b.WriteString(strings.TrimPrefix(l, ".") + "\r\n")
			}
			s.mu.Lock()
			s.bodies = append(s.bodies, b.String())
			s.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func notifier(t *testing.T, s *server, change func(*Config)) *Notifier {
	t.Helper()
	cfg := Config{Host: "127.0.0.1", Port: s.port, Username: "bot@example.com", Password: "right",
		From: "bot@example.com", To: []string{"a@example.com", "b@example.com"}}
	if s.implicitTLS {
		cfg.Security = SecurityTLS
	}
	if change != nil {
		change(&cfg)
	}
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	n.tls.RootCAs = s.pool
	return n
}

func causeAlert() models.Alert {
	return models.Alert{ID: "cause:1", Kind: models.AlertCause, Service: "AWS Lambda", URL: "https://cb.example.com/anomalies/1",
		ChangeURL: "https://github.com/acme/api/pull/7",
		Spike:     &models.CostSnapshot{Service: "AWS Lambda", AmountUSD: 1234.5, PrevAmountUSD: 90, DeltaPct: 1271, PeriodStart: time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)},
		Edge: &models.BlameEdge{ConfidenceScore: 0.82, DeployEvent: &models.DeployEvent{PRNumber: 7, PRAuthor: "alice",
			PRTitle: `Raise limits <img src=x onerror=alert(91234)><a href="https://evil.example">x</a>`}}}
}

func TestSend_EveryWayToSignIn(t *testing.T) {
	for name, s := range map[string]*server{
		"STARTTLS, PLAIN": {auth: "PLAIN LOGIN"},
		"STARTTLS, LOGIN": {auth: "LOGIN XOAUTH2"},
		"TLS, PLAIN":      {implicitTLS: true, auth: "PLAIN"},
	} {
		s.start(t)
		if err := notifier(t, s, nil).Send(context.Background(), causeAlert()); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if s.login != "bot@example.com/right" || !s.inTLS || len(s.rcpts) != 2 || len(s.bodies) != 1 {
			t.Errorf("%s: login %q (encrypted %v), %d recipients, %d messages", name, s.login, s.inTLS, len(s.rcpts), len(s.bodies))
		}
	}
}

func TestSend_TheMessage(t *testing.T) {
	s := (&server{auth: "PLAIN"}).start(t)
	if err := notifier(t, s, nil).Send(context.Background(), causeAlert()); err != nil {
		t.Fatal(err)
	}
	m, err := mail.ReadMessage(strings.NewReader(s.bodies[0]))
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Header.Get("Subject"); got != "Cost spike: AWS Lambda (+1271%)" {
		t.Errorf("subject = %q", got)
	}
	if to, err := m.Header.AddressList("To"); err != nil || len(to) != 2 {
		t.Errorf("To = %v, %v", to, err)
	}
	if m.Header.Get("Message-Id") != "<costblame.cause-1@example.com>" || m.Header.Get("Auto-Submitted") != "auto-generated" {
		t.Errorf("headers = %v", m.Header)
	}
	_, params, _ := mime.ParseMediaType(m.Header.Get("Content-Type"))
	mr := multipart.NewReader(m.Body, params["boundary"])
	var parts []string
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(quotedprintable.NewReader(p))
		parts = append(parts, string(b))
	}
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want text and HTML", len(parts))
	}
	for _, want := range []string{"$1,235", "PR #7", "82%", "https://github.com/acme/api/pull/7", "https://cb.example.com/anomalies/1"} {
		if !strings.Contains(parts[0], want) || !strings.Contains(parts[1], want) {
			t.Errorf("%q is missing from the text or the HTML", want)
		}
	}
	// Anyone who can open a pull request writes its title.
	if strings.Contains(parts[1], "<img") || strings.Contains(parts[1], `href="https://evil.example"`) || !strings.Contains(parts[1], "&lt;img") {
		t.Errorf("a pull request title became markup:\n%s", parts[1])
	}
}

func TestCompose_NoHeaderInjection(t *testing.T) {
	s := (&server{}).start(t)
	a := causeAlert()
	a.Service, a.ID = "Lambda\r\nBcc: victim@example.com\r\n\r\nbody", "x>\r\nBcc: v@example.com"
	n := notifier(t, s, func(c *Config) { c.Username = "" })
	if err := n.Send(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	m, err := mail.ReadMessage(strings.NewReader(s.bodies[0]))
	if err != nil {
		t.Fatal(err)
	}
	if m.Header.Get("Bcc") != "" || !strings.HasPrefix(m.Header.Get("Content-Type"), "multipart/") {
		t.Errorf("a line break in a service name changed the headers: %v", m.Header)
	}
	for _, bad := range []string{"a@example.com\r\nBcc: v@example.com", "nobody", ""} {
		if _, err := New(Config{Host: "h", From: bad, To: []string{"a@example.com"}}); err == nil {
			t.Errorf("sender %q was accepted", bad)
		}
		if _, err := New(Config{Host: "h", From: "a@example.com", To: []string{bad}}); err == nil {
			t.Errorf("recipient %q was accepted", bad)
		}
	}
}

func TestSend_NeverInTheClear(t *testing.T) {
	// Someone in between can remove the offer to encrypt.
	s := (&server{noStartTLS: true, auth: "PLAIN"}).start(t)
	if err := notifier(t, s, nil).Send(context.Background(), causeAlert()); !errors.Is(err, ErrNoStartTLS) {
		t.Errorf("no STARTTLS: err = %v", err)
	}
	// A certificate nobody vouches for.
	s2 := (&server{auth: "PLAIN"}).start(t)
	n := notifier(t, s2, nil)
	n.tls.RootCAs = x509.NewCertPool()
	var bad *tls.CertificateVerificationError
	if err := n.Send(context.Background(), causeAlert()); !errors.As(err, &bad) {
		t.Errorf("unknown certificate: err = %v", err)
	}
	if s.login+s2.login != "" || len(s.bodies)+len(s2.bodies) != 0 {
		t.Error("the password or the message was sent anyway")
	}
	if loopback("mail.example.com") || !loopback("127.0.0.1") {
		t.Error("only this machine is safe without encryption")
	}
}

func TestSend_OneBadAddressDoesNotStopTheRest(t *testing.T) {
	s := (&server{auth: "PLAIN", refuse: "b@example.com"}).start(t)
	n := notifier(t, s, nil)
	if err := n.Send(context.Background(), causeAlert()); err != nil || len(s.bodies) != 1 {
		t.Errorf("err = %v, messages = %d; the other address should still get it", err, len(s.bodies))
	}
	var rej *RejectedError
	if err := n.Test(context.Background()); !errors.As(err, &rej) || strings.Join(rej.Addresses, "") != "b@example.com" {
		t.Errorf("a test must name the refused address, got %v", err)
	}
	n = notifier(t, s, func(c *Config) { c.To = []string{"b@example.com"} })
	if err := n.Send(context.Background(), causeAlert()); !errors.As(err, &rej) {
		t.Errorf("nobody got it, so it must count as failed: %v", err)
	}
}

func TestSend_Failures(t *testing.T) {
	s := (&server{auth: "PLAIN"}).start(t)
	err := notifier(t, s, func(c *Config) { c.Password = "wr0ng-pass" }).Send(context.Background(), causeAlert())
	if err == nil || strings.Contains(err.Error(), "wr0ng-pass") || !strings.Contains(err.Error(), "535") {
		t.Errorf("wrong password: %v", err)
	}
	quiet := (&server{silent: true}).start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	begun := time.Now()
	if err := notifier(t, quiet, nil).Send(ctx, causeAlert()); !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) > 3*time.Second {
		t.Errorf("a silent server: %v after %v", err, time.Since(begun))
	}
}
