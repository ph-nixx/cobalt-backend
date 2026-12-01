package main

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"mime"
	"mime/quotedprintable"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ph-nixx/cobalt-backend/views"
)

// templateFS is where parseTemplates reads templates from; tests may replace it.
var templateFS fs.FS = views.FS

// Email is anything Gmail can render and send.
type Email interface {
	// envelope returns the sender, recipient, and subject headers.
	envelope() Envelope
	// templateName names the template that renders the body.
	templateName() string
}

// Envelope holds the header fields shared by every email; the templates don't use them.
type Envelope struct {
	Sender    string
	Recipient string
	Subject   string
}

// BookingLead is the email sent to Cobalt for each new booking submission.
type BookingLead struct {
	Envelope
	ID         uuid.UUID
	Datetime   time.Time
	Name       string
	Email      string
	Phone      string // E.164
	Pickup     string
	Dropoff    string
	Service    string
	Vehicle    string
	InvoiceURL string // empty when the PayPal draft could not be created
	Notes      string
}

// field is one label/value row in a template.
type field struct {
	Label string
	Value string
}

// envelope returns the BookingLead's headers.
func (b BookingLead) envelope() Envelope { return b.Envelope }

// templateName returns "booking_lead.html".
func (b BookingLead) templateName() string { return "booking_lead.html" }

// Fields returns the label/value rows the template shows, in display order.
func (b BookingLead) Fields() []field {
	return []field{
		{"Name", b.Name},
		{"Email", b.Email},
		{"Phone", b.Phone},
		{"Pickup", b.Pickup},
		{"Drop-off", b.Dropoff},
		{"Service", b.Service},
		{"Vehicle", b.Vehicle},
		{"Pickup time", englishDate(b.Datetime)},
	}
}

// parseTemplates loads every *.html email template from templateFS.
func parseTemplates() (*template.Template, error) {
	t, err := template.ParseFS(templateFS, "*.html")
	if err != nil {
		return nil, fmt.Errorf("parse email templates: %w", err)
	}
	return t, nil
}

// renderMessage executes email's template and wraps the HTML in a MIME message with sanitized From/To/Subject headers.
func renderMessage(t *template.Template, email Email) ([]byte, error) {
	var html bytes.Buffer
	if err := t.ExecuteTemplate(&html, email.templateName(), email); err != nil {
		return nil, err
	}

	env := email.envelope()
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\n", sanitizeHeader(env.Sender))
	fmt.Fprintf(&msg, "To: %s\r\n", sanitizeHeader(env.Recipient))
	fmt.Fprintf(&msg, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", sanitizeHeader(env.Subject)))
	fmt.Fprintf(&msg, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	msg.WriteString("MIME-Version: 1.0\r\n")
	msg.WriteString("Content-Type: text/html; charset=\"utf-8\"\r\n")
	msg.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	msg.WriteString("\r\n")

	qp := quotedprintable.NewWriter(&msg)
	if _, err := qp.Write(html.Bytes()); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return msg.Bytes(), nil
}

// sanitizeHeader replaces CR and LF characters with spaces to prevent header injection.
func sanitizeHeader(value string) string {
	return strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(value)
}

// englishDate formats t like "March 4, 2026 at 3:05 PM".
func englishDate(t time.Time) string {
	return t.Format("January 2, 2006 at 3:04 PM")
}
