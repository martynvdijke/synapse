// Package mail sends plain-text email through SMTP. It supports implicit TLS,
// STARTTLS and unencrypted SMTP (for local test servers) and optional AUTH
// PLAIN. It intentionally uses only the standard library.
package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	netmail "net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

const defaultTimeout = 15 * time.Second

// Config describes an SMTP connection and the sender identity.
type Config struct {
	Host      string
	Port      int
	Username  string
	Password  string
	FromEmail string
	FromName  string
	Security  string // starttls (default), tls, or none
	Timeout   time.Duration
}

// Sender sends email using a validated Config.
type Sender struct {
	cfg Config
}

// NewSender validates config and applies defaults.
func NewSender(cfg Config) (*Sender, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.FromEmail = strings.TrimSpace(cfg.FromEmail)
	cfg.FromName = strings.TrimSpace(cfg.FromName)
	cfg.Security = strings.ToLower(strings.TrimSpace(cfg.Security))
	if cfg.Security == "" {
		cfg.Security = "starttls"
	}
	switch cfg.Security {
	case "starttls", "tls", "none":
	default:
		return nil, fmt.Errorf("invalid SMTP security mode %q (use starttls, tls, or none)", cfg.Security)
	}
	if cfg.Host == "" {
		return nil, errors.New("SMTP host is required")
	}
	if strings.ContainsAny(cfg.Host, "\r\n") {
		return nil, errors.New("invalid SMTP host")
	}
	if cfg.Port == 0 {
		cfg.Port = 587
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid SMTP port %d", cfg.Port)
	}
	if cfg.FromEmail == "" {
		return nil, errors.New("SMTP from email is required")
	}
	addr, err := netmail.ParseAddress(cfg.FromEmail)
	if err != nil || strings.ContainsAny(cfg.FromEmail, "\r\n") {
		return nil, errors.New("invalid SMTP from email")
	}
	cfg.FromEmail = addr.Address
	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	return &Sender{cfg: cfg}, nil
}

// Send delivers a plain-text message. The context deadline (or the configured
// timeout, whichever comes first) bounds the whole SMTP conversation.
func (s *Sender) Send(ctx context.Context, to, subject, body string) error {
	to = strings.TrimSpace(to)
	if to == "" || strings.ContainsAny(to, "\r\n") {
		return errors.New("recipient email is required")
	}
	recipient, err := netmail.ParseAddress(to)
	if err != nil || strings.ContainsAny(recipient.Address, "\r\n") {
		return fmt.Errorf("invalid recipient email %q", to)
	}

	timeout := s.cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	dialer := &net.Dialer{Timeout: timeout}
	var conn net.Conn
	if s.cfg.Security == "tls" {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config: &tls.Config{
				ServerName: s.cfg.Host,
				MinVersion: tls.VersionTLS12,
			},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("smtp connect: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(deadline); err != nil {
		return fmt.Errorf("smtp deadline: %w", err)
	}

	client, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return fmt.Errorf("smtp greeting: %w", err)
	}
	defer client.Close()

	if s.cfg.Security == "starttls" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return errors.New("smtp server does not support STARTTLS")
		}
		if err := client.StartTLS(&tls.Config{
			ServerName: s.cfg.Host,
			MinVersion: tls.VersionTLS12,
		}); err != nil {
			return fmt.Errorf("smtp starttls: %w", err)
		}
	}

	if s.cfg.Username != "" {
		if err := client.Auth(&plainAuth{
			username: s.cfg.Username,
			password: s.cfg.Password,
			host:     s.cfg.Host,
		}); err != nil {
			return fmt.Errorf("smtp auth: %w", err)
		}
	}

	if err := client.Mail(s.cfg.FromEmail); err != nil {
		return fmt.Errorf("smtp MAIL FROM: %w", err)
	}
	if err := client.Rcpt(recipient.Address); err != nil {
		return fmt.Errorf("smtp RCPT TO: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA: %w", err)
	}
	if _, err := w.Write(buildMessage(s.cfg, recipient.Address, subject, body)); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp send: %w", err)
	}
	// Once DATA was accepted the message is delivered; a QUIT hiccup should
	// not turn that into a reported failure.
	_ = client.Quit()
	return nil
}

// plainAuth implements AUTH PLAIN without net/smtp's localhost-only
// restriction, because an operator may explicitly select Security "none" for
// a local relay. TLS deployments still negotiate TLS before AUTH.
type plainAuth struct {
	username string
	password string
	host     string
}

func (a *plainAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if server == nil {
		return "", nil, errors.New("smtp server info missing")
	}
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (a *plainAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected SMTP auth challenge")
	}
	return nil, nil
}

func sanitizeHeader(v string) string {
	v = strings.ReplaceAll(v, "\r", " ")
	v = strings.ReplaceAll(v, "\n", " ")
	return strings.TrimSpace(v)
}

func isASCII(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] >= 128 || v[i] < 32 {
			return false
		}
	}
	return true
}

func formatFrom(name, email string) string {
	name = sanitizeHeader(name)
	if name == "" {
		return email
	}
	if !isASCII(name) {
		return mimeQEncode(name) + " <" + email + ">"
	}
	if strings.ContainsAny(name, `()<>[]:;@\,."`) {
		escaped := strings.ReplaceAll(name, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		name = `"` + escaped + `"`
	}
	return name + " <" + email + ">"
}

func mimeQEncode(v string) string {
	// mime.QEncoding.Encode returns plain ASCII unchanged and RFC 2047
	// Q-encodes strings that need it (non-ASCII or special whitespace).
	return mime.QEncoding.Encode("utf-8", v)
}

func buildMessage(cfg Config, to, subject, body string) []byte {
	var b strings.Builder
	b.WriteString("From: ")
	b.WriteString(formatFrom(cfg.FromName, cfg.FromEmail))
	b.WriteString("\r\n")
	b.WriteString("To: ")
	b.WriteString(to)
	b.WriteString("\r\n")
	b.WriteString("Subject: ")
	b.WriteString(mimeQEncode(sanitizeHeader(subject)))
	b.WriteString("\r\n")
	b.WriteString("Date: ")
	b.WriteString(time.Now().Format(time.RFC1123Z))
	b.WriteString("\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	b.WriteString("\r\n")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	body = strings.ReplaceAll(body, "\n", "\r\n")
	if !strings.HasSuffix(body, "\r\n") {
		body += "\r\n"
	}
	b.WriteString(body)
	return []byte(b.String())
}
