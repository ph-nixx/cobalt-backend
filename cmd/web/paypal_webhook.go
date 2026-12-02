package main

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/google/uuid"
)

const (
	maxWebhookBytes = 1 << 20
	maxCertBytes    = 64 << 10
)

// validPaypalCertHosts lists the hosts allowed in the paypal-cert-url header.
var validPaypalCertHosts = map[string]bool{
	"api.paypal.com":           true,
	"api-m.paypal.com":         true,
	"api.sandbox.paypal.com":   true,
	"api-m.sandbox.paypal.com": true,
}

// paypalCertCache holds PayPal signing certificates by URL, so a rotated certificate is fetched rather than ignored.
type paypalCertCache struct {
	mu    sync.Mutex
	certs map[string]*x509.Certificate
}

// PaypalEvent is the webhook body; only INVOICING.INVOICE.PAID events for invoices are accepted.
// The shape matches what PayPal actually sends (captured from the sandbox): the invoice is wrapped in resource.invoice.
type PaypalEvent struct {
	ID           string        `json:"id"`
	CreateTime   time.Time     `json:"create_time"`
	ResourceType string        `json:"resource_type"` // must be "invoices"
	EventType    string        `json:"event_type"`    // must be "INVOICING.INVOICE.PAID"
	Resource     EventResource `json:"resource"`
}

// EventResource wraps the invoice in an invoicing webhook.
type EventResource struct {
	Invoice Invoice `json:"invoice"`
}

// paidStatuses are the invoice statuses that count as a conversion: paid through PayPal, or a payment recorded by hand (cash, check, bank transfer).
var paidStatuses = map[string]bool{"PAID": true, "MARKED_AS_PAID": true}

// Invoice is the invoice carried by a PaypalEvent.
type Invoice struct {
	ID                string             `json:"id"`
	Status            string             `json:"status"` // a paidStatuses value is recorded; others (e.g. PARTIALLY_PAID) are acknowledged and ignored
	Detail            Detail             `json:"detail"`
	Amount            Amount             `json:"amount"`
	PrimaryRecipients []PrimaryRecipient `json:"primary_recipients"`
}

// Detail holds the invoice number and the submission ID set as the draft's reference.
type Detail struct {
	InvoiceNumber string `json:"invoice_number"`
	Reference     string `json:"reference"` // a submission UUID on server-created drafts; anything (or nothing) on manual invoices
}

// Amount is the invoice total; Value is kept as PayPal's decimal string so it converts to NUMERIC exactly.
type Amount struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

// PrimaryRecipient is the invoice's billed party.
type PrimaryRecipient struct {
	BillingInfo BillingInfo `json:"billing_info"`
}

// BillingInfo holds the recipient's billing email and phones.
type BillingInfo struct {
	EmailAddress string         `json:"email_address"`
	Phones       []invoicePhone `json:"phones"`
}

// paypalAuthHeaders holds the transmission headers PayPal signs each webhook with.
type paypalAuthHeaders struct {
	TransmissionID   string
	TransmissionTime string
	CertURL          *url.URL // https and a host in validPaypalCertHosts
	Signature        []byte   // base64-decoded paypal-transmission-sig
}

// handlePaypalWebhook verifies a PayPal webhook, adds miles and minutes for the submission's route, and merges a conversion row; it replies 500 on a write failure so PayPal retries.
func (a *App) handlePaypalWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	event, status, err := a.authenticateWebhook(r, body)
	if err != nil {
		level := slog.LevelWarn
		if status >= 500 {
			level = slog.LevelError
		}
		a.log.Log(r.Context(), level, "rejected paypal webhook", "status", status, "error", err)
		w.WriteHeader(status)
		return
	}

	// The PAID event also fires for partial and pending payments; acknowledge those so PayPal stops retrying, and wait for the event that completes the payment.
	if !paidStatuses[event.Resource.Invoice.Status] {
		a.log.Info("ignored paypal webhook for an invoice that is not fully paid", "event_id", event.ID, "invoice_id", event.Resource.Invoice.ID, "status", event.Resource.Invoice.Status)
		w.WriteHeader(http.StatusOK)
		return
	}

	row := a.buildConversion(r.Context(), event)
	inserted, err := a.store.MergeConversion(r.Context(), row)
	if err != nil {
		a.log.Error("failed to record conversion", "event_id", event.ID, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if inserted {
		a.log.Info("recorded conversion", "event_id", event.ID, "submission_id", row.SubmissionID.StringVal)
	} else {
		a.log.Info("ignored duplicate paypal webhook", "event_id", event.ID)
	}
	w.WriteHeader(http.StatusOK)
}

// authenticateWebhook validates the headers, verifies the RSA-SHA256 signature over "id|time|webhookID|crc32(body)", and decodes the event; it returns the HTTP status to send if any step fails.
func (a *App) authenticateWebhook(r *http.Request, body []byte) (PaypalEvent, int, error) {
	h, err := parsePaypalAuthHeaders(r.Header)
	if err != nil {
		return PaypalEvent{}, http.StatusBadRequest, fmt.Errorf("invalid headers: %w", err)
	}

	cert, err := a.certs.get(r.Context(), a.http, h.CertURL)
	if err != nil {
		// 5xx so PayPal retries once the certificate can be fetched.
		return PaypalEvent{}, http.StatusInternalServerError, fmt.Errorf("fetch cert %s: %w", h.CertURL, err)
	}

	if err := verifyPaypalSignature(cert, h, a.cfg.PaypalWebhookID, body); err != nil {
		return PaypalEvent{}, http.StatusBadRequest, fmt.Errorf("txn %s: signature verification failed: %w", h.TransmissionID, err)
	}

	var event PaypalEvent
	if err := json.Unmarshal(body, &event); err != nil {
		return PaypalEvent{}, http.StatusBadRequest, fmt.Errorf("txn %s: invalid event JSON: %w", h.TransmissionID, err)
	}
	if err := event.validate(); err != nil {
		return PaypalEvent{}, http.StatusBadRequest, fmt.Errorf("txn %s: invalid event: %w", h.TransmissionID, err)
	}
	return event, http.StatusOK, nil
}

// parsePaypalAuthHeaders reads and validates the four paypal-* headers, rejecting a cert URL that is not https or not on an allowed host.
func parsePaypalAuthHeaders(h http.Header) (paypalAuthHeaders, error) {
	names := []string{"Paypal-Transmission-Id", "Paypal-Transmission-Time", "Paypal-Cert-Url", "Paypal-Transmission-Sig"}
	vals := make(map[string]string, len(names))
	var missing []string
	for _, name := range names {
		v := h.Get(name)
		if v == "" {
			missing = append(missing, strings.ToLower(name))
		}
		vals[name] = v
	}
	if len(missing) > 0 {
		return paypalAuthHeaders{}, fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}

	u, err := url.Parse(vals["Paypal-Cert-Url"])
	if err != nil || u.Scheme != "https" || !validPaypalCertHosts[strings.ToLower(u.Hostname())] {
		return paypalAuthHeaders{}, errors.New("untrusted paypal-cert-url")
	}

	sig, err := base64.StdEncoding.DecodeString(vals["Paypal-Transmission-Sig"])
	if err != nil {
		return paypalAuthHeaders{}, fmt.Errorf("paypal-transmission-sig: %w", err)
	}

	return paypalAuthHeaders{
		TransmissionID:   vals["Paypal-Transmission-Id"],
		TransmissionTime: vals["Paypal-Transmission-Time"],
		CertURL:          u,
		Signature:        sig,
	}, nil
}

// verifyPaypalSignature checks the PKCS#1 v1.5 SHA-256 signature PayPal made over "id|time|webhookID|crc32(body)".
func verifyPaypalSignature(cert *x509.Certificate, h paypalAuthHeaders, webhookID string, body []byte) error {
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return errors.New("certificate key is not RSA")
	}
	msg := fmt.Sprintf("%s|%s|%s|%d", h.TransmissionID, h.TransmissionTime, webhookID, crc32.ChecksumIEEE(body))
	sum := sha256.Sum256([]byte(msg))
	return rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], h.Signature)
}

// newPaypalCertCache returns an empty certificate cache.
func newPaypalCertCache() *paypalCertCache {
	return &paypalCertCache{certs: map[string]*x509.Certificate{}}
}

// get returns the cached certificate for certURL, fetching and parsing the PEM on first use or after it expires.
func (c *paypalCertCache) get(ctx context.Context, client *http.Client, certURL *url.URL) (*x509.Certificate, error) {
	key := certURL.String()

	c.mu.Lock()
	defer c.mu.Unlock()

	if cert, ok := c.certs[key]; ok && time.Now().Before(cert.NotAfter) {
		return cert, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxCertBytes))
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("no PEM block in certificate response")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}

	c.certs[key] = cert
	return cert, nil
}

// validate checks that the event is a paid invoicing event with an ID, invoice number, currency, and a decimal amount.
func (e PaypalEvent) validate() error {
	switch {
	case e.ID == "":
		return errors.New("missing id")
	case e.CreateTime.IsZero():
		return errors.New("missing create_time")
	case e.ResourceType != "invoices":
		return fmt.Errorf("unexpected resource_type %q", e.ResourceType)
	case e.EventType != "INVOICING.INVOICE.PAID":
		return fmt.Errorf("unexpected event_type %q", e.EventType)
	case e.Resource.Invoice.ID == "":
		return errors.New("missing resource.invoice.id")
	case e.Resource.Invoice.Status == "":
		return errors.New("missing resource.invoice.status")
	case e.Resource.Invoice.Detail.InvoiceNumber == "":
		return errors.New("missing resource.invoice.detail.invoice_number")
	case e.Resource.Invoice.Amount.CurrencyCode == "":
		return errors.New("missing resource.invoice.amount.currency_code")
	}
	if _, err := e.price(); err != nil {
		return err
	}
	return nil
}

// price parses the invoice amount as an exact decimal.
func (e PaypalEvent) price() (*big.Rat, error) {
	v := e.Resource.Invoice.Amount.Value
	if strings.ContainsAny(v, "/eE") {
		return nil, fmt.Errorf("invalid resource.invoice.amount.value %q", v)
	}
	r, ok := new(big.Rat).SetString(v)
	if !ok {
		return nil, fmt.Errorf("invalid resource.invoice.amount.value %q", v)
	}
	return r, nil
}

// submissionID returns the invoice reference if it is a UUID, i.e. the invoice came from a form submission.
func (e PaypalEvent) submissionID() (string, bool) {
	id, err := uuid.Parse(e.Resource.Invoice.Detail.Reference)
	if err != nil {
		return "", false
	}
	return id.String(), true
}

// buildConversion turns a validated paid event into a ConversionRow, looking up the submission's route and filling miles and minutes when they can be found, and leaving them null otherwise.
func (a *App) buildConversion(ctx context.Context, e PaypalEvent) ConversionRow {
	price, _ := e.price() // validated by authenticateWebhook
	row := ConversionRow{
		EventID:     e.ID,
		Price:       price,
		Currency:    e.Resource.Invoice.Amount.CurrencyCode,
		ConvertedAt: e.CreateTime.UTC(),
	}
	if phone, ok := billingPhone(e.Resource.Invoice.PrimaryRecipients); ok {
		row.Phone = bigquery.NullString{StringVal: phone, Valid: true}
	}
	if email, ok := billingEmail(e.Resource.Invoice.PrimaryRecipients); ok {
		row.Email = bigquery.NullString{StringVal: email, Valid: true}
	}

	id, ok := e.submissionID()
	if !ok {
		a.log.Info("paid invoice has no submission reference", "event_id", e.ID, "invoice_id", e.Resource.Invoice.ID)
		return row
	}
	row.SubmissionID = bigquery.NullString{StringVal: id, Valid: true}

	route, found, err := a.store.RouteFor(ctx, id)
	switch {
	case err != nil:
		a.log.Error("route lookup failed", "event_id", e.ID, "submission_id", id, "error", err)
		return row
	case !found:
		a.log.Warn("no submission for invoice reference", "event_id", e.ID, "submission_id", id)
		return row
	}

	miles, minutes, err := a.maps.Drive(ctx, route.origin(), route.destination())
	if err != nil && route.hasPlaceID() {
		// A place ID can be retired or unknown to Routes; the address text still routes.
		a.log.Warn("maps route by place id failed, retrying by address", "event_id", e.ID, "submission_id", id, "error", err)
		miles, minutes, err = a.maps.Drive(ctx, Place{Address: route.Pickup}, Place{Address: route.Dropoff})
	}
	if err != nil {
		a.log.Error("maps route failed", "event_id", e.ID, "submission_id", id, "error", err)
		return row
	}
	row.Miles = bigquery.NullFloat64{Float64: miles, Valid: true}
	row.Minutes = bigquery.NullFloat64{Float64: minutes, Valid: true}
	return row
}

// billingPhone returns the first valid billing phone on the invoice as E.164, or ok=false if there is none.
func billingPhone(recipients []PrimaryRecipient) (e164 string, ok bool) {
	for _, r := range recipients {
		for _, p := range r.BillingInfo.Phones {
			if p.CountryCode == "" || p.NationalNumber == "" {
				continue
			}
			if n, err := normalizePhone("+" + p.CountryCode + p.NationalNumber); err == nil {
				return n, true
			}
		}
	}
	return "", false
}

// billingEmail returns the first non-blank billing email on the invoice, trimmed but otherwise as PayPal sent it.
func billingEmail(recipients []PrimaryRecipient) (email string, ok bool) {
	for _, r := range recipients {
		if e := strings.TrimSpace(r.BillingInfo.EmailAddress); e != "" {
			return e, true
		}
	}
	return "", false
}
