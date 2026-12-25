// Package email delivers alerts by email through any SMTP server.
package email

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/pkg/models"
)

// How the connection is protected.
const (
	SecurityAuto     = "auto"     // TLS on port 465, STARTTLS on any other
	SecurityTLS      = "tls"      // encrypted from the first byte
	SecurityStartTLS = "starttls" // upgraded before anything is sent; refused if the server can't
	SecurityNone     = "none"     // not encrypted: only for a relay on a trusted network
)

// Config is how to reach the mail server and whom to write to.
type Config struct {
	Host     string
	Port     int
	Security string
	Username string // blank for a server that needs no sign-in
	Password string
	From     string
	To       []string
}

// Problems a person can act on; see live.FriendlyEmailError.
var (
	ErrNoStartTLS = errors.New("the server does not offer encryption (STARTTLS)")
	ErrNoAuth     = errors.New("the server does not offer a supported way to sign in")
	ErrPlainAuth  = errors.New("refusing to send a password over an unencrypted connection")
)

// RejectedError lists the recipients the server would not accept.
type RejectedError struct {
	Addresses []string
	Err       error // the server's answer to the last one
}

func (e *RejectedError) Error() string {
	return fmt.Sprintf("the server rejected %s: %v", strings.Join(e.Addresses, ", "), e.Err)
}
func (e *RejectedError) Unwrap() error { return e.Err }

// Notifier sends alerts by email.
type Notifier struct {
	cfg  Config
	from *mail.Address
	to   []*mail.Address
	tls  *tls.Config
	now  func() time.Time
}

// New checks cfg and returns a Notifier.
func New(cfg Config) (*Notifier, error) {
	if cfg.Host == "" {
		return nil, errors.New("email: no mail server")
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	switch cfg.Security {
	case "", SecurityAuto:
		cfg.Security = SecurityStartTLS
		if cfg.Port == 465 {
			cfg.Security = SecurityTLS
		}
	case SecurityTLS, SecurityStartTLS, SecurityNone:
	default:
		return nil, fmt.Errorf("email: unknown security %q: use auto, tls, starttls or none", cfg.Security)
	}
	n := &Notifier{cfg: cfg, now: time.Now, tls: &tls.Config{ServerName: cfg.Host, MinVersion: tls.VersionTLS12}}
	var err error
	if n.from, err = mail.ParseAddress(cfg.From); err != nil {
		return nil, fmt.Errorf("email: sender %q: %w", cfg.From, err)
	}
	if n.from.Name == "" {
		n.from.Name = "costblame"
	}
	for _, t := range cfg.To {
		a, err := mail.ParseAddress(t)
		if err != nil {
			return nil, fmt.Errorf("email: recipient %q: %w", t, err)
		}
		n.to = append(n.to, a)
	}
	if len(n.to) == 0 {
		return nil, errors.New("email: no recipients")
	}
	return n, nil
}

// Name implements notify.Notifier.
func (n *Notifier) Name() string { return "email" }

// Send emails one alert to every recipient. A recipient the server refuses does
// not keep the others from getting it.
func (n *Notifier) Send(ctx context.Context, a models.Alert) error {
	rejected, err := n.deliver(ctx, a.ID, notify.Describe(a))
	if rejected != nil {
		slog.Warn("alert email not accepted for some recipients", "rejected", len(rejected.Addresses), "err", rejected.Err)
	}
	return err
}

// Test sends a short message, and unlike Send reports any refused recipient.
func (n *Notifier) Test(ctx context.Context) error {
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return err
	}
	rejected, err := n.deliver(ctx, "test-"+hex.EncodeToString(id), notify.Message{
		Title: "costblame can send you email",
		Text:  "This is a test. Cost alerts will arrive like this one.",
	})
	if err == nil && rejected != nil {
		return rejected
	}
	return err
}

// deliver returns the recipients that were refused, if others were not.
func (n *Notifier) deliver(ctx context.Context, id string, m notify.Message) (*RejectedError, error) {
	msg, err := n.compose(id, m)
	if err != nil {
		return nil, fmt.Errorf("email: writing the message: %w", err)
	}
	c, stop, err := n.connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("email: %w", err)
	}
	defer stop()

	if err := c.Mail(n.from.Address); err != nil {
		return nil, fmt.Errorf("email: sender refused: %w", err)
	}
	var rejected *RejectedError
	accepted := 0
	for _, to := range n.to {
		if err := c.Rcpt(to.Address); err != nil {
			var reply *textproto.Error
			if !errors.As(err, &reply) { // the connection broke; this is no verdict on the address
				return nil, fmt.Errorf("email: %w", err)
			}
			if rejected == nil {
				rejected = &RejectedError{}
			}
			rejected.Addresses, rejected.Err = append(rejected.Addresses, to.Address), err
			continue
		}
		accepted++
	}
	if accepted == 0 {
		return nil, fmt.Errorf("email: %w", rejected)
	}
	w, err := c.Data()
	if err != nil {
		return nil, fmt.Errorf("email: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		return nil, fmt.Errorf("email: %w", err)
	}
	if err := w.Close(); err != nil { // the server takes responsibility here
		return nil, fmt.Errorf("email: message refused: %w", err)
	}
	_ = c.Quit() // the message is accepted; a clumsy goodbye must not cause a resend
	return rejected, nil
}

// connect dials, encrypts and signs in. The connection closes when ctx ends.
func (n *Notifier) connect(ctx context.Context) (_ *smtp.Client, _ func(), err error) {
	addr := net.JoinHostPort(n.cfg.Host, strconv.Itoa(n.cfg.Port))
	conn, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting: %w", err)
	}
	unhook := context.AfterFunc(ctx, func() { conn.Close() })
	stop := func() { unhook(); conn.Close() }
	defer func() {
		if err != nil {
			stop()
			if ctx.Err() != nil {
				err = fmt.Errorf("%w: %w", ctx.Err(), err)
			}
		}
	}()

	wire := conn
	if n.cfg.Security == SecurityTLS {
		tc := tls.Client(conn, n.tls)
		if err = tc.HandshakeContext(ctx); err != nil {
			return nil, nil, fmt.Errorf("encrypting the connection: %w", err)
		}
		wire = tc
	}
	c, err := smtp.NewClient(wire, n.cfg.Host)
	if err != nil {
		return nil, nil, fmt.Errorf("greeting: %w", err)
	}
	if n.cfg.Security == SecurityStartTLS {
		// Never carry on in the clear: whoever is in between could have removed
		// the offer to encrypt.
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return nil, nil, ErrNoStartTLS
		}
		if err = c.StartTLS(n.tls); err != nil {
			return nil, nil, fmt.Errorf("encrypting the connection: %w", err)
		}
	}
	if n.cfg.Username != "" {
		if err = n.signIn(c); err != nil {
			return nil, nil, err
		}
	}
	return c, stop, nil
}

func (n *Notifier) signIn(c *smtp.Client) error {
	if _, encrypted := c.TLSConnectionState(); !encrypted && !loopback(n.cfg.Host) {
		return ErrPlainAuth
	}
	_, offered := c.Extension("AUTH")
	methods := strings.Fields(strings.ToUpper(offered))
	has := func(m string) bool {
		for _, x := range methods {
			if x == m {
				return true
			}
		}
		return false
	}
	var auth smtp.Auth
	switch {
	case has("PLAIN"):
		auth = plainAuth{n.cfg.Username, n.cfg.Password}
	case has("LOGIN"): // what Microsoft 365 offers
		auth = &loginAuth{username: n.cfg.Username, password: n.cfg.Password}
	default:
		return ErrNoAuth
	}
	if err := c.Auth(auth); err != nil {
		return fmt.Errorf("signing in: %w", err)
	}
	return nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

// plainAuth is smtp.PlainAuth without its encryption check, which signIn made.
type plainAuth struct{ username, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}
func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected question from the server")
	}
	return nil, nil
}

type loginAuth struct {
	username, password string
	asked              int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }
func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.asked++
	switch a.asked { // servers word the questions differently but always ask in this order
	case 1:
		return []byte(a.username), nil
	case 2:
		return []byte(a.password), nil
	}
	return nil, errors.New("unexpected question from the server")
}

// header makes text safe for a header line: a line break would start another
// header, and with it another recipient or a different body.
func header(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' }), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return mime.QEncoding.Encode("utf-8", s)
}

// compose writes the message as plain text and HTML.
func (n *Notifier) compose(id string, m notify.Message) ([]byte, error) {
	var html, body bytes.Buffer
	if err := page.Execute(&html, m); err != nil {
		return nil, err
	}
	mp := multipart.NewWriter(&body)
	for _, part := range []struct{ kind, text string }{{"text/plain", plain(m)}, {"text/html", html.String()}} {
		w, err := mp.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {part.kind + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"quoted-printable"},
		})
		if err != nil {
			return nil, err
		}
		q := quotedprintable.NewWriter(w)
		if _, err := q.Write([]byte(part.text)); err != nil {
			return nil, err
		}
		if err := q.Close(); err != nil {
			return nil, err
		}
	}
	if err := mp.Close(); err != nil {
		return nil, err
	}

	var to []string
	for _, a := range n.to {
		to = append(to, a.String())
	}
	_, domain, _ := strings.Cut(n.from.Address, "@")
	var out bytes.Buffer
	for _, h := range [][2]string{
		{"From", n.from.String()},
		{"To", strings.Join(to, ",\r\n ")},
		{"Subject", header(m.Title)},
		{"Date", n.now().Format(time.RFC1123Z)},
		// The same alert keeps its ID, so a copy sent again after a crash can be
		// recognised as one.
		{"Message-ID", "<" + messageID(id) + "@" + domain + ">"},
		{"Auto-Submitted", "auto-generated"}, // no out-of-office replies
		{"MIME-Version", "1.0"},
		{"Content-Type", `multipart/alternative; boundary="` + mp.Boundary() + `"`},
	} {
		out.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	out.WriteString("\r\n")
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

// messageID keeps only characters allowed in a Message-ID.
func messageID(id string) string {
	return "costblame." + strings.Map(func(r rune) rune {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '.') {
			return r
		}
		return '-'
	}, id)
}

func plain(m notify.Message) string {
	var b strings.Builder
	b.WriteString(m.Title + "\n\n" + m.Text + "\n")
	if len(m.Facts) > 0 {
		b.WriteString("\n")
	}
	for _, f := range m.Facts {
		b.WriteString(f.Label + ": " + f.Value + "\n")
		if f.URL != "" {
			b.WriteString("  " + f.URL + "\n")
		}
	}
	if m.URL != "" {
		b.WriteString("\nOpen in costblame: " + m.URL + "\n")
	}
	return b.String()
}

// page is laid out with tables and inline styles because mail programs support
// little else. It loads nothing from the network.
var page = template.Must(template.New("email").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"><meta name="color-scheme" content="light dark"><title>{{.Title}}</title></head>
<body style="margin:0;padding:0;background:#f3f5f8">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f3f5f8"><tr><td align="center" style="padding:32px 16px">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:560px;background:#ffffff;border:1px solid #dfe4ea;border-radius:12px;font-family:-apple-system,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;color:#0d141c">
<tr><td style="padding:28px 28px 0;font-size:20px;line-height:1.35;font-weight:700">{{.Title}}</td></tr>
<tr><td style="padding:10px 28px 0;font-size:15px;line-height:1.55;color:#3d4957">{{.Text}}</td></tr>
{{if .Facts}}<tr><td style="padding:18px 28px 0"><table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="font-size:14px;line-height:1.5">
{{range .Facts}}<tr><td valign="top" width="120" style="padding:9px 12px 9px 0;border-top:1px solid #e6eaef;color:#5b6876">{{.Label}}</td><td valign="top" style="padding:9px 0;border-top:1px solid #e6eaef">{{if .URL}}<a href="{{.URL}}" style="color:#1257c4">{{.Value}}</a>{{else}}{{.Value}}{{end}}</td></tr>
{{end}}</table></td></tr>{{end}}
{{if .URL}}<tr><td style="padding:22px 28px 0"><a href="{{.URL}}" style="display:inline-block;padding:11px 18px;border-radius:8px;background:#0d141c;color:#ffffff;font-size:14px;font-weight:600;text-decoration:none">Open in costblame</a></td></tr>{{end}}
<tr><td style="padding:26px 28px 24px;font-size:12px;color:#6b7785">Sent by costblame. An administrator can change who gets these in Setup, under Alerts &amp; AI.</td></tr>
</table></td></tr></table></body></html>
`))
