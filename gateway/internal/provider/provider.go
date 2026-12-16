// Package provider defines outbound channel providers. Handlers depend only
// on the Provider interface, so new channels (Slack) or email backends can be
// added without touching them.
package provider

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Message is one outbound message, already addressed for the provider.
type Message struct {
	// To is the provider-native address: a Telegram chat id, an email
	// address, a Slack channel id. Email providers also accept several
	// addresses separated by commas, without spaces.
	To string
	// Subject is optional; providers without subjects may fold it into the
	// text or ignore it.
	Subject string
	// Body is the text to deliver.
	Body string
	// Link is an optional deep link (the T3 thread). Providers must deliver
	// it even when they shorten Body.
	Link string
	// Buttons are optional actions shown under the message, in rows.
	// Providers without buttons drop them, so Body must make sense alone.
	Buttons [][]Button
}

// Button opens URL, or else sends Data back to the gateway when pressed
// (Telegram: an inline keyboard button with callback_data, at most 64
// bytes).
type Button struct {
	Text string
	URL  string
	Data string
}

// Provider sends messages on one channel.
type Provider interface {
	// Channel is the name callers use, e.g. "telegram".
	Channel() string
	// NormalizeAddress checks a provider-native address and returns its
	// canonical form, which is what grants store and compare. Addresses end
	// up in owner_command, so accepted characters must be shell-safe.
	NormalizeAddress(addr string) (string, error)
	// Send delivers m and returns the provider's message id, if any. Errors
	// should be *Error so the caller knows whether to retry.
	Send(ctx context.Context, m Message) (string, error)
}

// Error is a delivery failure. Permanent errors are not retried.
type Error struct {
	Permanent  bool
	RetryAfter time.Duration // hint from the provider, 0 if none
	Msg        string
}

func (e *Error) Error() string { return e.Msg }

func Permanentf(format string, a ...any) error {
	return &Error{Permanent: true, Msg: fmt.Sprintf(format, a...)}
}

func Transientf(format string, a ...any) error {
	return &Error{Msg: fmt.Sprintf(format, a...)}
}

// IsPermanent reports whether err should not be retried. Errors that are not
// *Error (network failures, timeouts) are transient.
func IsPermanent(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Permanent
}

// RetryAfter returns the provider's retry hint for err, or 0.
func RetryAfter(err error) time.Duration {
	var e *Error
	if errors.As(err, &e) {
		return e.RetryAfter
	}
	return 0
}

// Registry maps channel names to providers.
type Registry map[string]Provider

func (r Registry) Add(p Provider) { r[p.Channel()] = p }
