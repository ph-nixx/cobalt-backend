package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"net"
	"net/smtp"
	"time"
)

const (
	gmailHost    = "smtp.gmail.com"
	gmailAddr    = gmailHost + ":587"
	gmailTimeout = 10 * time.Second
)

// ErrEmailNotSent wraps every failure from Gmail.Send: template render, dial, STARTTLS, auth, or SMTP rejection.
var ErrEmailNotSent = errors.New("email not sent")

// sendMailFunc delivers msg in one SMTP session; tests swap in a fake transport.
type sendMailFunc func(ctx context.Context, addr string, a smtp.Auth, from string, to []string, msg []byte) error

// Gmail sends rendered emails over smtp.gmail.com. Each Send opens its own connection, so there is no keep-alive poller, worker queue, or reconnect logic.
type Gmail struct {
	addr      string
	auth      smtp.Auth
	templates *template.Template
	sendMail  sendMailFunc
}

// NewGmail parses the embedded email templates and returns a Gmail that authenticates as user with PLAIN auth.
func NewGmail(user, password string) (*Gmail, error) {
	t, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	return &Gmail{
		addr:      gmailAddr,
		auth:      smtp.PlainAuth("", user, password, gmailHost),
		templates: t,
		sendMail:  smtpSend,
	}, nil
}

// Send renders email to a MIME message and delivers it in one SMTP session, wrapping any failure in ErrEmailNotSent.
func (g *Gmail) Send(ctx context.Context, email Email) error {
	msg, err := renderMessage(g.templates, email)
	if err != nil {
		return fmt.Errorf("%w: render: %w", ErrEmailNotSent, err)
	}

	ctx, cancel := context.WithTimeout(ctx, gmailTimeout)
	defer cancel()

	env := email.envelope()
	if err := g.sendMail(ctx, g.addr, g.auth, env.Sender, []string{env.Recipient}, msg); err != nil {
		return fmt.Errorf("%w: %w", ErrEmailNotSent, err)
	}
	return nil
}

// smtpSend dials addr, upgrades with STARTTLS, authenticates, and delivers msg, abandoning the session when ctx expires.
func smtpSend(ctx context.Context, addr string, a smtp.Auth, from string, to []string, msg []byte) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return err
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(deadline); err != nil {
			return err
		}
	}

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer c.Close()

	if err := c.StartTLS(&tls.Config{ServerName: host}); err != nil {
		return err
	}
	if err := c.Auth(a); err != nil {
		return err
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
