package main

import (
	"bytes"
	"html/template"
	"io"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"testing"
)

// mockEmail is an Email with one content field, for verifying renderMessage builds correct headers and renders fields into the template.
type mockEmail struct {
	Envelope
	Greeting string
}

func (m mockEmail) envelope() Envelope   { return m.Envelope }
func (m mockEmail) templateName() string { return "mock.html" }

// Ported from emails/email_models_test.py::test_mock_email_render_produces_expected_message.
// Verifies renderMessage builds correct From/To/Subject headers, renders the field into the HTML body, and keeps envelope fields out of it.
func TestMockEmailRenderProducesExpectedMessage(t *testing.T) {
	tmpl := template.Must(template.New("mock.html").Parse("<p>{{ .Greeting }}</p>"))
	email := mockEmail{
		Envelope: Envelope{
			Sender:    "sender@example.com",
			Recipient: "recipient@example.com",
			Subject:   "Test Subject",
		},
		Greeting: "Hello, World!",
	}

	raw, err := renderMessage(tmpl, email)
	if err != nil {
		t.Fatalf("renderMessage: %v", err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("parse rendered message: %v", err)
	}

	if got := msg.Header.Get("From"); got != "sender@example.com" {
		t.Errorf("From = %q", got)
	}
	if got := msg.Header.Get("To"); got != "recipient@example.com" {
		t.Errorf("To = %q", got)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(msg.Header.Get("Subject"))
	if err != nil || subject != "Test Subject" {
		t.Errorf("Subject = %q (err %v)", subject, err)
	}
	mediaType, _, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/html" {
		t.Errorf("Content-Type = %q (err %v)", mediaType, err)
	}

	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if string(body) != "<p>Hello, World!</p>" {
		t.Errorf("body = %q", body)
	}
	if strings.Contains(string(body), "sender@example.com") {
		t.Error("envelope sender leaked into the body")
	}
}
