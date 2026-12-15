package provider

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// SMTP sends email through an SMTP submission server (Proton Mail, Fastmail,
// a self-hosted relay). Like Postmark it provides the "email" channel.
//
// The connection is always encrypted before the password or the message is
// sent: implicit TLS on port 465, STARTTLS on every other port. A server that
// does not offer STARTTLS is refused.
type SMTP struct {
	Host string
	Port string
	// ImplicitTLS starts TLS before the SMTP greeting. NewSMTP sets it for
	// port 465; every other port uses STARTTLS.
	ImplicitTLS bool
	Username    string // empty: no AUTH
	Password    string
	// From is the From header as configured ("Agents <agents@example.com>").
	From string
	// TLSConfig is for tests (a private CA). ServerName defaults to Host.
	TLSConfig *tls.Config
	// Timeout bounds one delivery when the context has no deadline.
	Timeout time.Duration

	header   string // From, formatted for the header
	envelope string // bare address for MAIL FROM
	domain   string // for Message-ID
}

// NewSMTP checks the settings and returns the provider. from may carry a
// display name. port is a decimal TCP port.
func NewSMTP(host, port, username, password, from string) (*SMTP, error) {
	if host == "" || strings.ContainsAny(host, " \t\r\n:/") {
		return nil, fmt.Errorf("SMTP host %q: want a host name without scheme or port", host)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("SMTP port %q: want a number from 1 to 65535", port)
	}
	addr, err := mail.ParseAddress(from)
	if err != nil {
		return nil, fmt.Errorf("sender %q: %w", from, err)
	}
	at := strings.LastIndexByte(addr.Address, '@')
	if at < 0 {
		return nil, fmt.Errorf("sender %q has no domain", from)
	}
	return &SMTP{
		Host: host, Port: port, Username: username, Password: password, From: from,
		ImplicitTLS: port == "465",
		Timeout:     30 * time.Second,
		header:      addr.String(),
		envelope:    addr.Address,
		domain:      addr.Address[at+1:],
	}, nil
}

func (s *SMTP) Channel() string { return "email" }

func (s *SMTP) NormalizeAddress(addr string) (string, error) {
	return NormalizeEmail(addr)
}

func (s *SMTP) Send(ctx context.Context, m Message) (string, error) {
	rcpts := strings.Split(m.To, ",")
	for _, r := range rcpts {
		if r == "" || strings.ContainsAny(r, "\r\n<> ") {
			return "", Permanentf("smtp: invalid recipient")
		}
	}
	id, msg, err := s.compose(m, rcpts)
	if err != nil {
		return "", Permanentf("smtp: %v", err)
	}

	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.Now().Add(timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if s.TLSConfig != nil {
		tlsCfg = s.TLSConfig.Clone()
	}
	if tlsCfg.ServerName == "" {
		tlsCfg.ServerName = s.Host
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(s.Host, s.Port))
	if err != nil {
		return "", s.fail("connect", err)
	}
	defer conn.Close()
	// One deadline for the whole exchange; net/smtp has no context support.
	_ = conn.SetDeadline(deadline)

	if s.ImplicitTLS {
		tc := tls.Client(conn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return "", s.fail("TLS handshake", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return "", s.fail("greeting", err)
	}
	defer c.Close()

	if !s.ImplicitTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return "", Permanentf("smtp: %s:%s does not offer STARTTLS; refusing to send unencrypted", s.Host, s.Port)
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return "", s.fail("STARTTLS", err)
		}
	}
	if s.Username != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return "", Permanentf("smtp: %s:%s does not offer AUTH", s.Host, s.Port)
		}
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return "", s.fail("AUTH", err)
		}
	}
	if err := c.Mail(s.envelope); err != nil {
		return "", s.fail("MAIL FROM", err)
	}
	for _, r := range rcpts {
		if err := c.Rcpt(r); err != nil {
			return "", s.fail("RCPT TO", err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return "", s.fail("DATA", err)
	}
	if _, err := w.Write(msg); err != nil {
		return "", s.fail("DATA", err)
	}
	// Close sends the final dot and reads the server's verdict: the message
	// is accepted only when this returns nil.
	if err := w.Close(); err != nil {
		return "", s.fail("DATA", err)
	}
	// The message is accepted. A failed QUIT must not turn that into a retry.
	_ = c.Quit()
	return id, nil
}

// compose returns the Message-ID (without angle brackets) and the message in
// wire format.
func (s *SMTP) compose(m Message, rcpts []string) (string, []byte, error) {
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", nil, err
	}
	id := hex.EncodeToString(rnd[:]) + "@" + s.domain

	body := m.Body
	if m.Link != "" {
		body += "\n\nThread: " + m.Link
	}
	// A CR or LF in a header value would start a new header.
	subject := strings.Join(strings.FieldsFunc(m.Subject, func(r rune) bool { return r == '\r' || r == '\n' }), " ")

	var b bytes.Buffer
	fmt.Fprintf(&b, "From: %s\r\n", s.header)
	// One recipient per line keeps the header under the 998-byte line limit.
	fmt.Fprintf(&b, "To: <%s>\r\n", strings.Join(rcpts, ">,\r\n <"))
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%s>\r\n", id)
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	if _, err := qp.Write([]byte(body)); err != nil {
		return "", nil, err
	}
	if err := qp.Close(); err != nil {
		return "", nil, err
	}
	b.WriteString("\r\n")
	return id, b.Bytes(), nil
}

// fail classifies an error from one step of the exchange. A 5xx reply is the
// server's final answer (bad password, rejected sender or recipient); a 4xx
// reply and every network or TLS error may succeed later.
func (s *SMTP) fail(step string, err error) error {
	text := redact(truncate(err.Error(), 300), s.Password)
	var te *textproto.Error
	if errors.As(err, &te) {
		msg := fmt.Sprintf("smtp: %s: %d %s", step, te.Code, redact(truncate(te.Msg, 300), s.Password))
		if te.Code >= 500 {
			return Permanentf("%s", msg)
		}
		return Transientf("%s", msg)
	}
	return Transientf("smtp: %s failed: %s", step, text)
}
