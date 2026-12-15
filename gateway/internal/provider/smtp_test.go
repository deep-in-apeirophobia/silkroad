package provider

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var _ Provider = (*SMTP)(nil)

// fakeSMTP is a one-message-per-connection SMTP server for tests.
type fakeSMTP struct {
	// Behaviour.
	implicitTLS bool
	noStartTLS  bool
	noAuth      bool
	authReply   string // default "235 ok"
	rcptReply   string // default "250 ok"
	dataReply   string // reply after the final dot; default "250 queued"

	ln     net.Listener
	server *tls.Config
	client *tls.Config

	mu       sync.Mutex
	auth     string // decoded AUTH PLAIN payload
	authTLS  bool   // AUTH arrived on an encrypted connection
	mailFrom string
	rcptTo   string   // last RCPT TO
	rcpts    []string // every RCPT TO
	data     string
}

func startFakeSMTP(t *testing.T, f *fakeSMTP) *fakeSMTP {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake smtp"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	f.server = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	f.client = &tls.Config{RootCAs: pool}

	f.ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.ln.Close() })
	go func() {
		for {
			conn, err := f.ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	encrypted := false
	if f.implicitTLS {
		tc := tls.Server(conn, f.server)
		if tc.Handshake() != nil {
			return
		}
		conn, encrypted = tc, true
	}
	r := bufio.NewReader(conn)
	say := func(s string) { io.WriteString(conn, s+"\r\n") }
	or := func(s, def string) string {
		if s != "" {
			return s
		}
		return def
	}
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(verb, "EHLO"):
			io.WriteString(conn, "250-fake\r\n")
			if !encrypted && !f.noStartTLS {
				io.WriteString(conn, "250-STARTTLS\r\n")
			}
			if !f.noAuth {
				io.WriteString(conn, "250-AUTH PLAIN\r\n")
			}
			say("250 8BITMIME")
		case verb == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(conn, f.server)
			if tc.Handshake() != nil {
				return
			}
			conn, encrypted = tc, true
			r = bufio.NewReader(conn)
		case strings.HasPrefix(verb, "AUTH PLAIN "):
			raw, _ := base64.StdEncoding.DecodeString(line[len("AUTH PLAIN "):])
			f.mu.Lock()
			f.auth, f.authTLS = string(raw), encrypted
			f.mu.Unlock()
			say(or(f.authReply, "235 ok"))
		case strings.HasPrefix(verb, "MAIL FROM:"):
			f.mu.Lock()
			f.mailFrom = line[len("MAIL FROM:"):]
			f.mu.Unlock()
			say("250 ok")
		case strings.HasPrefix(verb, "RCPT TO:"):
			f.mu.Lock()
			f.rcptTo = line[len("RCPT TO:"):]
			f.rcpts = append(f.rcpts, f.rcptTo)
			f.mu.Unlock()
			say(or(f.rcptReply, "250 ok"))
		case verb == "DATA":
			say("354 send it")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(strings.TrimPrefix(l, "."))
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			say(or(f.dataReply, "250 queued"))
		case verb == "QUIT":
			say("221 bye")
			return
		default:
			say("502 unknown")
		}
	}
}

func (f *fakeSMTP) provider(t *testing.T) *SMTP {
	t.Helper()
	_, port, _ := net.SplitHostPort(f.ln.Addr().String())
	s, err := NewSMTP("127.0.0.1", port, "agents@example.com", "s3cret-pass", "Agents <agents@example.com>")
	if err != nil {
		t.Fatal(err)
	}
	s.TLSConfig = f.client
	s.Timeout = 5 * time.Second
	return s
}

func TestSMTPSend(t *testing.T) {
	f := startFakeSMTP(t, &fakeSMTP{})
	s := f.provider(t)
	body := "all green ✓\n.leading dot\nlong " + strings.Repeat("x", 200)
	id, err := s.Send(context.Background(), Message{
		To: "owner@example.com", Subject: "Build done ✓\r\nBcc: evil@example.com", Body: body, Link: "https://t3.example/thread/1",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authTLS || f.auth != "\x00agents@example.com\x00s3cret-pass" {
		t.Errorf("auth %q over TLS=%v", f.auth, f.authTLS)
	}
	if !strings.HasPrefix(f.mailFrom, "<agents@example.com>") || !strings.HasPrefix(f.rcptTo, "<owner@example.com>") {
		t.Errorf("envelope from %q to %q", f.mailFrom, f.rcptTo)
	}
	msg, err := mail.ReadMessage(strings.NewReader(f.data))
	if err != nil {
		t.Fatalf("unparseable message: %v\n%s", err, f.data)
	}
	if got := msg.Header.Get("Message-ID"); got != "<"+id+">" || !strings.HasSuffix(id, "@example.com") {
		t.Errorf("Message-ID %q, returned id %q", got, id)
	}
	if got := msg.Header.Get("From"); got != `"Agents" <agents@example.com>` {
		t.Errorf("From %q", got)
	}
	if got := msg.Header.Get("To"); got != "<owner@example.com>" {
		t.Errorf("To %q", got)
	}
	if msg.Header.Get("Bcc") != "" {
		t.Errorf("subject injected a header: %v", msg.Header)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || subject != "Build done ✓ Bcc: evil@example.com" {
		t.Errorf("Subject %q (%v)", subject, err)
	}
	if _, err := msg.Header.Date(); err != nil {
		t.Errorf("Date: %v", err)
	}
	decoded, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.ReplaceAll(body+"\n\nThread: https://t3.example/thread/1", "\n", "\r\n")
	if got := strings.TrimRight(string(decoded), "\r\n"); got != want {
		t.Errorf("body\n got %q\nwant %q", got, want)
	}
	for _, line := range strings.Split(f.data, "\r\n") {
		if len(line) > 998 {
			t.Errorf("line of %d bytes exceeds the SMTP limit", len(line))
		}
	}
}

func TestSMTPSendSeveralRecipients(t *testing.T) {
	f := startFakeSMTP(t, &fakeSMTP{})
	s := f.provider(t)
	// send delivers one message and returns its RCPT TO lines and data,
	// read under the lock and never held across a Send.
	send := func(to string) ([]string, string) {
		t.Helper()
		f.mu.Lock()
		before := len(f.rcpts)
		f.mu.Unlock()
		if _, err := s.Send(context.Background(), Message{To: to, Body: "hi"}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.rcpts[before:]), f.data
	}

	rcpts, data := send("a@example.com,b@example.org")
	if len(rcpts) != 2 || !strings.HasPrefix(rcpts[0], "<a@example.com>") || !strings.HasPrefix(rcpts[1], "<b@example.org>") {
		t.Errorf("RCPT TO %q", rcpts)
	}
	msg, err := mail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	to, err := msg.Header.AddressList("To")
	if err != nil || len(to) != 2 || to[0].Address != "a@example.com" || to[1].Address != "b@example.org" {
		t.Errorf("To %q (%v)", msg.Header.Get("To"), err)
	}

	// Four valid 254-byte addresses on one line would pass the 998-byte limit.
	long := strings.Repeat("a", 61) + "@" + strings.Repeat(strings.Repeat("b", 59)+".", 3) + "example.com"
	addrs := []string{"w" + long, "x" + long, "y" + long, "z" + long}
	for _, a := range addrs {
		if _, err := NormalizeEmail(a); err != nil || len(a) != 254 {
			t.Fatalf("test address of %d bytes: %v", len(a), err)
		}
	}
	rcpts, data = send(strings.Join(addrs, ","))
	if len(rcpts) != 4 {
		t.Errorf("RCPT TO %q", rcpts)
	}
	for _, line := range strings.Split(data, "\r\n") {
		if len(line) > 998 {
			t.Errorf("line of %d bytes", len(line))
		}
	}
	if msg, err := mail.ReadMessage(strings.NewReader(data)); err != nil {
		t.Fatal(err)
	} else if to, err := msg.Header.AddressList("To"); err != nil || len(to) != 4 || to[3].Address != addrs[3] {
		t.Errorf("long To %q (%v)", msg.Header.Get("To"), err)
	}

	for _, bad := range []string{"a@example.com,", ",a@example.com", "a@example.com, b@example.org"} {
		if _, err := s.Send(context.Background(), Message{To: bad, Body: "x"}); !IsPermanent(err) {
			t.Errorf("To %q: want permanent error, got %v", bad, err)
		}
	}
}

func TestSMTPImplicitTLS(t *testing.T) {
	f := startFakeSMTP(t, &fakeSMTP{implicitTLS: true})
	s := f.provider(t)
	s.ImplicitTLS = true
	if _, err := s.Send(context.Background(), Message{To: "owner@example.com", Body: "x"}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.authTLS || !strings.Contains(f.data, "\r\n\r\nx") {
		t.Errorf("auth over TLS=%v, data %q", f.authTLS, f.data)
	}
}

func TestNewSMTPPort465IsImplicitTLS(t *testing.T) {
	for port, want := range map[string]bool{"465": true, "587": false, "25": false} {
		s, err := NewSMTP("smtp.example.com", port, "u", "p", "agents@example.com")
		if err != nil || s.ImplicitTLS != want {
			t.Errorf("port %s: ImplicitTLS=%v err=%v, want %v", port, s != nil && s.ImplicitTLS, err, want)
		}
	}
}

func TestSMTPRefusesPlaintext(t *testing.T) {
	f := startFakeSMTP(t, &fakeSMTP{noStartTLS: true})
	_, err := f.provider(t).Send(context.Background(), Message{To: "owner@example.com", Body: "x"})
	if err == nil || !IsPermanent(err) || !strings.Contains(err.Error(), "STARTTLS") {
		t.Fatalf("want a permanent STARTTLS error, got %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.auth != "" || f.data != "" {
		t.Fatalf("credentials or message sent without TLS: auth %q data %q", f.auth, f.data)
	}
}

func TestSMTPUntrustedCertificate(t *testing.T) {
	f := startFakeSMTP(t, &fakeSMTP{})
	s := f.provider(t)
	s.TLSConfig = nil // system roots do not know the fake's certificate
	_, err := s.Send(context.Background(), Message{To: "owner@example.com", Body: "x"})
	if err == nil {
		t.Fatal("sent to a server with an untrusted certificate")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.auth != "" || f.data != "" {
		t.Fatalf("credentials or message sent to an unverified server")
	}
}

func TestSMTPErrors(t *testing.T) {
	cases := []struct {
		name      string
		fake      *fakeSMTP
		permanent bool
		contains  string
	}{
		{"bad password", &fakeSMTP{authReply: "535 5.7.8 authentication failed"}, true, "AUTH: 535"},
		{"auth temporarily down", &fakeSMTP{authReply: "454 4.7.0 try later"}, false, "AUTH: 454"},
		{"no auth offered", &fakeSMTP{noAuth: true}, true, "does not offer AUTH"},
		{"unknown recipient", &fakeSMTP{rcptReply: "550 5.1.1 no such user"}, true, "RCPT TO: 550"},
		{"greylisted", &fakeSMTP{rcptReply: "451 4.7.1 greylisted"}, false, "RCPT TO: 451"},
		{"rejected content", &fakeSMTP{dataReply: "554 5.7.1 rejected"}, true, "DATA: 554"},
		{"queue full", &fakeSMTP{dataReply: "452 4.3.1 insufficient storage"}, false, "DATA: 452"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := startFakeSMTP(t, tc.fake)
			_, err := f.provider(t).Send(context.Background(), Message{To: "owner@example.com", Body: "x"})
			if err == nil {
				t.Fatal("want an error")
			}
			if IsPermanent(err) != tc.permanent {
				t.Errorf("permanent=%v, want %v: %v", IsPermanent(err), tc.permanent, err)
			}
			if !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("error %q does not contain %q", err, tc.contains)
			}
			if strings.Contains(err.Error(), "s3cret-pass") {
				t.Errorf("password in error: %v", err)
			}
		})
	}
}

func TestSMTPConnectFailureIsTransient(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	s, err := NewSMTP("127.0.0.1", port, "u", "p", "agents@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Send(context.Background(), Message{To: "owner@example.com", Body: "x"}); err == nil || IsPermanent(err) {
		t.Fatalf("want a transient error, got %v", err)
	}
}

func TestSMTPRejectsBadRecipient(t *testing.T) {
	s, err := NewSMTP("smtp.example.com", "587", "u", "p", "agents@example.com")
	if err != nil {
		t.Fatal(err)
	}
	// No server is contacted: the recipient is refused before dialing.
	if _, err := s.Send(context.Background(), Message{To: "a@example.com>\r\nRCPT TO:<b@example.com", Body: "x"}); !IsPermanent(err) {
		t.Fatalf("want a permanent error, got %v", err)
	}
}

func TestNewSMTPValidation(t *testing.T) {
	bad := []struct{ host, port, from string }{
		{"", "587", "a@example.com"},
		{"smtp://smtp.example.com", "587", "a@example.com"},
		{"smtp.example.com:587", "587", "a@example.com"},
		{"smtp.example.com", "", "a@example.com"},
		{"smtp.example.com", "smtp", "a@example.com"},
		{"smtp.example.com", "70000", "a@example.com"},
		{"smtp.example.com", "587", "not an address"},
	}
	for _, c := range bad {
		if _, err := NewSMTP(c.host, c.port, "u", "p", c.from); err == nil {
			t.Errorf("NewSMTP(%q, %q, from %q) accepted", c.host, c.port, c.from)
		}
	}
}
