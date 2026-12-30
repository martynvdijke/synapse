package mail

import (
	"bufio"
	"context"
	"encoding/base64"
	"mime"
	"net"
	netmail "net/mail"
	"strings"
	"testing"
	"time"
)

type capturedMessage struct {
	from   string
	rcpt   string
	auth   string
	header netmail.Header
	body   string
	raw    string
}

type fakeSMTP struct {
	addr       string
	listener   net.Listener
	messages   chan capturedMessage
	rejectRCPT bool
	noAuth     bool
	authUser   string
	authPass   string
}

func startFakeSMTP(t *testing.T, opts fakeSMTP) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake smtp: %v", err)
	}
	opts.listener = ln
	opts.addr = ln.Addr().String()
	opts.messages = make(chan capturedMessage, 4)
	t.Cleanup(func() { ln.Close() })
	go opts.serve()
	return &opts
}

func (f *fakeSMTP) serve() {
	conn, err := f.listener.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := func(line string) {
		_, _ = conn.Write([]byte(line + "\r\n"))
	}
	w("220 fake.local ESMTP")
	var msg capturedMessage
	inData := false
	var dataLines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if inData {
			if line == "." {
				inData = false
				raw := strings.Join(dataLines, "\r\n")
				if idx := strings.Index(raw, "\r\n\r\n"); idx >= 0 {
					msg.raw = raw
					msg.body = raw[idx+4:]
					if parsed, herr := netmail.ReadMessage(strings.NewReader(raw + "\r\n")); herr == nil {
						msg.header = parsed.Header
					}
				}
				f.messages <- msg
				msg = capturedMessage{}
				dataLines = nil
				w("250 queued")
				continue
			}
			if strings.HasPrefix(line, "..") {
				line = line[1:]
			}
			dataLines = append(dataLines, line)
			continue
		}
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			if f.noAuth {
				w("250-fake.local")
				w("250 SIZE 1024000")
			} else {
				w("250-fake.local")
				w("250 AUTH PLAIN")
			}
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.Fields(line)
			var payload string
			if len(parts) >= 3 {
				payload = parts[2]
			} else {
				w("334 ")
				cont, _ := r.ReadString('\n')
				payload = strings.TrimSpace(cont)
			}
			decoded, _ := base64.StdEncoding.DecodeString(payload)
			msg.auth = string(decoded)
			if f.authUser != "" {
				want := "\x00" + f.authUser + "\x00" + f.authPass
				if string(decoded) != want {
					w("535 authentication failed")
					continue
				}
			}
			w("235 authenticated")
		case strings.HasPrefix(upper, "MAIL FROM:"):
			msg.from = strings.TrimSpace(line[len("MAIL FROM:"):])
			msg.from = strings.Trim(msg.from, "<>")
			w("250 ok")
		case strings.HasPrefix(upper, "RCPT TO:"):
			if f.rejectRCPT {
				w("550 no such user")
				continue
			}
			msg.rcpt = strings.TrimSpace(line[len("RCPT TO:"):])
			msg.rcpt = strings.Trim(msg.rcpt, "<>")
			w("250 ok")
		case upper == "DATA":
			w("354 end data with <CR><LF>.<CR><LF>")
			inData = true
		case upper == "QUIT":
			w("221 bye")
			return
		default:
			w("250 ok")
		}
	}
}

func TestSenderSendPlainSMTP(t *testing.T) {
	fake := startFakeSMTP(t, fakeSMTP{authUser: "user", authPass: "pass"})
	host, port := splitHostPort(t, fake.addr)
	sender, err := NewSender(Config{
		Host:      host,
		Port:      port,
		Username:  "user",
		Password:  "pass",
		FromEmail: "noreply@example.com",
		FromName:  "Synapse Tëst",
		Security:  "none",
	})
	if err != nil {
		t.Fatalf("new sender: %v", err)
	}
	subject := "Vérification de votre adresse"
	body := "Hello,\n\nVerify here:\nhttps://synapse.example.com/verify-email?token=abc\n"
	if err := sender.Send(context.Background(), "Invitee@Example.com", subject, body); err != nil {
		t.Fatalf("send: %v", err)
	}
	select {
	case msg := <-fake.messages:
		if msg.from != "noreply@example.com" {
			t.Fatalf("MAIL FROM = %q", msg.from)
		}
		if msg.rcpt != "Invitee@Example.com" {
			t.Fatalf("RCPT TO = %q", msg.rcpt)
		}
		if msg.auth != "\x00user\x00pass" {
			t.Fatalf("auth payload = %q", msg.auth)
		}
		if got := msg.header.Get("From"); !strings.Contains(got, "<noreply@example.com>") {
			t.Fatalf("From header = %q", got)
		}
		decodedSubject, err := new(mime.WordDecoder).DecodeHeader(msg.header.Get("Subject"))
		if err != nil {
			t.Fatalf("decode subject: %v", err)
		}
		if decodedSubject != subject {
			t.Fatalf("subject = %q, want %q", decodedSubject, subject)
		}
		// The From display name is RFC 2047 encoded and round-trips.
		fromAddr, err := netmail.ParseAddress(msg.header.Get("From"))
		if err != nil {
			t.Fatalf("parse From: %v", err)
		}
		if fromAddr.Name != "Synapse Tëst" || fromAddr.Address != "noreply@example.com" {
			t.Fatalf("From parsed = %+v", fromAddr)
		}
		if !strings.Contains(msg.body, "https://synapse.example.com/verify-email?token=abc") {
			t.Fatalf("body missing link: %q", msg.body)
		}
		if !strings.Contains(msg.raw, "MIME-Version: 1.0") || !strings.Contains(msg.raw, "Content-Type: text/plain; charset=UTF-8") {
			t.Fatalf("missing MIME headers: %q", msg.raw)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fake smtp message")
	}
}

func TestSenderFailureBehavior(t *testing.T) {
	t.Run("connection refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		host, port := splitHostPort(t, ln.Addr().String())
		ln.Close()
		sender, err := NewSender(Config{Host: host, Port: port, FromEmail: "a@example.com", Security: "none", Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if err := sender.Send(context.Background(), "b@example.com", "subject", "body"); err == nil {
			t.Fatal("expected connection error")
		}
	})

	t.Run("rcpt rejected", func(t *testing.T) {
		fake := startFakeSMTP(t, fakeSMTP{rejectRCPT: true})
		host, port := splitHostPort(t, fake.addr)
		sender, err := NewSender(Config{Host: host, Port: port, FromEmail: "a@example.com", Security: "none", Timeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		err = sender.Send(context.Background(), "b@example.com", "subject", "body")
		if err == nil || !strings.Contains(err.Error(), "RCPT") {
			t.Fatalf("expected RCPT failure, got %v", err)
		}
	})

	t.Run("starttls unsupported", func(t *testing.T) {
		fake := startFakeSMTP(t, fakeSMTP{})
		host, port := splitHostPort(t, fake.addr)
		sender, err := NewSender(Config{Host: host, Port: port, FromEmail: "a@example.com", Security: "starttls", Timeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		err = sender.Send(context.Background(), "b@example.com", "subject", "body")
		if err == nil || !strings.Contains(err.Error(), "STARTTLS") {
			t.Fatalf("expected STARTTLS error, got %v", err)
		}
	})
}

func TestNewSenderValidation(t *testing.T) {
	cases := []Config{
		{FromEmail: "a@example.com"},
		{Host: "smtp.example.com"},
		{Host: "smtp.example.com", FromEmail: "not-an-email"},
		{Host: "smtp.example.com", FromEmail: "a@example.com", Security: "bogus"},
		{Host: "smtp.example.com", FromEmail: "a@example.com", Port: 70000},
	}
	for _, tc := range cases {
		if _, err := NewSender(tc); err == nil {
			t.Errorf("NewSender(%+v) expected error", tc)
		}
	}
	sender, err := NewSender(Config{Host: "smtp.example.com", FromEmail: "a@example.com"})
	if err != nil {
		t.Fatalf("default security/port: %v", err)
	}
	if sender.cfg.Security != "starttls" || sender.cfg.Port != 587 {
		t.Fatalf("defaults = %+v", sender.cfg)
	}
}

func splitHostPort(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("split %q: %v", addr, err)
	}
	port := 0
	for _, c := range portStr {
		port = port*10 + int(c-'0')
	}
	return host, port
}
