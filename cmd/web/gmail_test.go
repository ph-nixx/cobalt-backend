package main

import (
	"context"
	"errors"
	"html/template"
	"net/smtp"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// stubEmail is an Email with no content fields, for exercising Gmail independent of any real template.
type stubEmail struct{ Envelope }

func (s stubEmail) envelope() Envelope   { return s.Envelope }
func (s stubEmail) templateName() string { return "stub.html" }

// renderCheckEmail renders a unique marker, so a live Gmail delivery can be checked for it.
type renderCheckEmail struct {
	Envelope
	Marker string
}

func (r renderCheckEmail) envelope() Envelope   { return r.Envelope }
func (r renderCheckEmail) templateName() string { return "render_check.html" }

// fakeSMTP is a deterministic stand-in for the SMTP transport: it records each delivery and can be scripted to fail once per recipient.
type fakeSMTP struct {
	mu       sync.Mutex
	sends    []string
	failOnce map[string]error
}

func (f *fakeSMTP) send(_ context.Context, _ string, _ smtp.Auth, _ string, to []string, _ []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, to[0])
	if err, ok := f.failOnce[to[0]]; ok {
		delete(f.failOnce, to[0])
		return err
	}
	return nil
}

func (f *fakeSMTP) sendCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sends)
}

// newFakeGmail returns a Gmail that renders an empty stub template and delivers through f.
func newFakeGmail(f *fakeSMTP) *Gmail {
	return &Gmail{
		addr:      "smtp.test:587",
		templates: template.Must(template.New("stub.html").Parse("")),
		sendMail:  f.send,
	}
}

func stubTo(recipient string) stubEmail {
	return stubEmail{Envelope{Sender: "sender@example.com", Recipient: recipient}}
}

// Ported from emails/gmail_test.py::test_bad_request_does_not_effect_preceding.
// A failed send is isolated and does not affect a concurrent send.
func TestBadRequestDoesNotEffectPreceding(t *testing.T) {
	errBoom := errors.New("boom")
	f := &fakeSMTP{failOnce: map[string]error{"bad@example.com": errBoom}}
	gmail := newFakeGmail(f)

	results := make([]error, 2)
	var wg sync.WaitGroup
	for i, rcpt := range []string{"bad@example.com", "good@example.com"} {
		wg.Go(func() { results[i] = gmail.Send(t.Context(), stubTo(rcpt)) })
	}
	wg.Wait()

	if !errors.Is(results[0], ErrEmailNotSent) {
		t.Errorf("bad send: got %v, want ErrEmailNotSent", results[0])
	}
	if !errors.Is(results[0], errBoom) {
		t.Errorf("bad send: cause %v, want boom", results[0])
	}
	if results[1] != nil {
		t.Errorf("good send: got %v, want nil", results[1])
	}
	if n := f.sendCount(); n != 2 {
		t.Errorf("deliveries = %d, want 2", n)
	}
}

// Ported from emails/gmail_test.py::test_nonlisted_exception_does_not_panic.
// An unexpected transport error is returned as ErrEmailNotSent and later sends still work.
// (The legacy test also asserted the worker thread stayed alive; there is no worker any more.)
func TestNonlistedExceptionDoesNotPanic(t *testing.T) {
	f := &fakeSMTP{failOnce: map[string]error{"bad@example.com": errors.New("weird failure")}}
	gmail := newFakeGmail(f)

	if err := gmail.Send(t.Context(), stubTo("bad@example.com")); !errors.Is(err, ErrEmailNotSent) {
		t.Fatalf("bad send: got %v, want ErrEmailNotSent", err)
	}
	if err := gmail.Send(t.Context(), stubTo("good@example.com")); err != nil {
		t.Fatalf("good send after failure: %v", err)
	}
	if n := f.sendCount(); n != 2 {
		t.Errorf("deliveries = %d, want 2", n)
	}
}

// Ported from emails/gmail_test.py::_test_html_renders_properly_in_gmail (disabled there; e2e here).
// Sends a real email from SMTP_USER to itself with a unique marker as subject and body, to check rendering by eye.
func TestHTMLRendersProperlyInGmail(t *testing.T) {
	requireE2E(t)
	user, password := os.Getenv("SMTP_USER"), os.Getenv("SMTP_PASSWORD")
	if user == "" || password == "" {
		t.Skip("SMTP_USER and SMTP_PASSWORD are required")
	}

	gmail, err := NewGmail(user, password)
	if err != nil {
		t.Fatal(err)
	}
	gmail.templates = template.Must(template.New("render_check.html").Parse("<p>{{ .Marker }}</p>"))

	marker := uuid.NewString()
	email := renderCheckEmail{
		Envelope: Envelope{Sender: user, Recipient: user, Subject: marker},
		Marker:   marker,
	}
	if err := gmail.Send(t.Context(), email); err != nil {
		t.Fatalf("send: %v", err)
	}
	t.Logf("sent render check %s to %s", marker, user)
}
