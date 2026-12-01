package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/google/uuid"
	"github.com/nyaruka/phonenumbers"
)

const (
	tokenRefreshSkew   = 10 * time.Second
	draftTimeout       = 5 * time.Second
	persistTimeout     = 30 * time.Second
	maxBodyBytes       = 64 << 10
	maxResponseBytes   = 1 << 20
	defaultPhoneRegion = "US"
)

// validVehicles is the set of vehicle values the backend accepts.
var validVehicles = map[string]bool{"suv": true, "sprinter": true}

// validServices is the set of service values the backend accepts.
var validServices = map[string]bool{
	"athens-football": true,
	"airport":         true,
	"corporate":       true,
	"day-trip":        true,
	"masters":         true,
	"wedding":         true,
	"other":           true,
}

// clientTimeLayouts are the datetime formats the form may send: with an offset, or naive.
var clientTimeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04",
}

// Submission is the booking form body. ID is assigned by the server and never read from the client.
type Submission struct {
	ID         uuid.UUID  `json:"-"`
	Name       string     `json:"name"`
	Datetime   time.Time  `json:"datetime"`
	Email      string     `json:"email"`
	Phone      string     `json:"phone"`   // normalized to E.164, default region US
	Pickup     string     `json:"pickup"`  // free-text address, required
	Dropoff    string     `json:"dropoff"` // free-text address, required
	Vehicle    string     `json:"vehicle"`
	Service    string     `json:"service"`
	Notes      *string    `json:"notes"`
	FirstClick *time.Time `json:"first_click"` // stored as UTC
	GCLID      *string    `json:"gclid"`
	GBRAID     *string    `json:"gbraid"`
	WBRAID     *string    `json:"wbraid"`
}

// invalidFieldsResponse is the 400 body that lists which fields failed validation.
type invalidFieldsResponse struct {
	InvalidFields []string `json:"invalid_fields,omitempty"`
}

// paypalTokenResponse is the body of PayPal's OAuth client-credentials response.
type paypalTokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

// paypalTokenCache holds the current PayPal access token; mu serializes refreshes.
type paypalTokenCache struct {
	mu          sync.Mutex
	accessToken string
	expiresAt   time.Time
}

// invoiceDraftRequest is the JSON body sent to PayPal to create an invoice draft.
type invoiceDraftRequest struct {
	Detail            invoiceDetail      `json:"detail"`
	PrimaryRecipients []invoiceRecipient `json:"primary_recipients"`
	Items             []invoiceItem      `json:"items"`
}

type invoiceDetail struct {
	CurrencyCode string `json:"currency_code"`
	InvoiceDate  string `json:"invoice_date"`
	Reference    string `json:"reference"`
}

type invoiceRecipient struct {
	BillingInfo invoiceBillingInfo `json:"billing_info"`
}

type invoiceBillingInfo struct {
	EmailAddress string         `json:"email_address"`
	Phones       []invoicePhone `json:"phones"`
}

type invoicePhone struct {
	CountryCode    string `json:"country_code"`
	NationalNumber string `json:"national_number"`
	PhoneType      string `json:"phone_type"`
}

type invoiceItem struct {
	Name       string       `json:"name"`
	Quantity   string       `json:"quantity"`
	UnitAmount invoiceMoney `json:"unit_amount"`
}

type invoiceMoney struct {
	CurrencyCode string `json:"currency_code"`
	Value        string `json:"value"`
}

// invoiceDraftResponse holds the fields read from PayPal's create-draft response.
type invoiceDraftResponse struct {
	ID   string `json:"id"`
	Href string `json:"href"`
}

// fieldDecoder pulls typed fields out of a raw JSON object, recording the name of each invalid one.
type fieldDecoder struct {
	raw map[string]json.RawMessage
	bad []string
}

// handleBooking checks the bearer token, validates the submission, emails a BookingLead with a link to an invoice draft referencing the submission ID, replies 200, then writes the submission to BigQuery in the background.
func (a *App) handleBooking(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, struct{}{})
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, struct{}{})
		return
	}

	s, invalid, err := decodeSubmission(body)
	if err != nil || len(invalid) > 0 {
		writeJSON(w, http.StatusBadRequest, invalidFieldsResponse{InvalidFields: invalid})
		return
	}

	lead := BookingLead{
		Envelope:   Envelope{Sender: a.cfg.SMTPUser, Recipient: a.cfg.CobaltGmail},
		ID:         s.ID,
		Datetime:   s.Datetime,
		Name:       s.Name,
		Email:      s.Email,
		Phone:      s.Phone,
		Pickup:     s.Pickup,
		Dropoff:    s.Dropoff,
		Service:    s.Service,
		Vehicle:    s.Vehicle,
		InvoiceURL: a.createInvoiceDraft(r.Context(), s),
		Notes:      deref(s.Notes),
	}
	if err := a.gmail.Send(r.Context(), lead); err != nil {
		a.log.Error("failed to send booking lead", "submission_id", s.ID.String(), "error", err)
		writeJSON(w, http.StatusInternalServerError, struct{}{})
		return
	}

	w.WriteHeader(http.StatusOK)

	ctx := context.WithoutCancel(r.Context())
	a.bg.Go(func() {
		ctx, cancel := context.WithTimeout(ctx, persistTimeout)
		defer cancel()
		a.persistSubmission(ctx, s)
	})
}

// authorized reports whether r has an "Authorization: Bearer <token>" header matching the AUTH_TOKEN setting, compared in constant time.
func (a *App) authorized(r *http.Request) bool {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	return strings.EqualFold(scheme, "bearer") &&
		subtle.ConstantTimeCompare([]byte(token), []byte(a.cfg.AuthToken)) == 1
}

// decodeSubmission parses and validates body into a Submission with a new ID, returning the names of any invalid fields.
func decodeSubmission(body []byte) (Submission, []string, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return Submission{}, nil, err
	}
	d := &fieldDecoder{raw: raw}
	s := Submission{ID: uuid.New()}

	s.Name, _ = d.text("name", true)
	if v, ok := d.text("datetime", true); ok {
		if t, err := parseClientTime(v); err != nil {
			d.invalid("datetime")
		} else {
			s.Datetime = t
		}
	}
	if v, ok := d.text("email", true); ok {
		if addr, err := mail.ParseAddress(v); err != nil || addr.Address != v {
			d.invalid("email")
		} else {
			s.Email = v
		}
	}
	if v, ok := d.text("phone", true); ok {
		if e164, err := normalizePhone(v); err != nil {
			d.invalid("phone")
		} else {
			s.Phone = e164
		}
	}
	s.Pickup, _ = d.text("pickup", true)
	s.Dropoff, _ = d.text("dropoff", true)
	if v, ok := d.text("vehicle", true); ok {
		if !validVehicles[v] {
			d.invalid("vehicle")
		} else {
			s.Vehicle = v
		}
	}
	if v, ok := d.text("service", true); ok {
		if !validServices[v] {
			d.invalid("service")
		} else {
			s.Service = v
		}
	}
	s.Notes = d.optional("notes")
	if v := d.optional("first_click"); v != nil {
		if t, err := parseClientTime(*v); err != nil {
			d.invalid("first_click")
		} else {
			t = toNaiveUTC(t)
			s.FirstClick = &t
		}
	}
	s.GCLID = d.optional("gclid")
	s.GBRAID = d.optional("gbraid")
	s.WBRAID = d.optional("wbraid")

	return s, d.bad, nil
}

// invalid records key as an invalid field.
func (d *fieldDecoder) invalid(key string) {
	d.bad = append(d.bad, key)
}

// text returns the string at key, marking key invalid if it is not a JSON string, or if it is required and missing, null, or blank.
func (d *fieldDecoder) text(key string, required bool) (string, bool) {
	msg, present := d.raw[key]
	if !present || bytes.Equal(bytes.TrimSpace(msg), []byte("null")) {
		if required {
			d.invalid(key)
		}
		return "", false
	}
	var v string
	if err := json.Unmarshal(msg, &v); err != nil {
		d.invalid(key)
		return "", false
	}
	if required && strings.TrimSpace(v) == "" {
		d.invalid(key)
		return "", false
	}
	return v, true
}

// optional returns the string at key, or nil if it is missing, null, or not a string (the last also marks it invalid).
func (d *fieldDecoder) optional(key string) *string {
	v, ok := d.text(key, false)
	if !ok {
		return nil
	}
	return &v
}

// parseClientTime parses an ISO-8601 datetime with or without a UTC offset; naive values are read as UTC.
func parseClientTime(v string) (time.Time, error) {
	for _, layout := range clientTimeLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized datetime %q", v)
}

// normalizePhone parses raw with default region US and returns it in E.164 format.
func normalizePhone(raw string) (string, error) {
	num, err := phonenumbers.Parse(raw, defaultPhoneRegion)
	if err != nil {
		return "", err
	}
	if !phonenumbers.IsValidNumber(num) {
		return "", errors.New("invalid phone number")
	}
	return phonenumbers.Format(num, phonenumbers.E164), nil
}

// toNaiveUTC converts t to UTC, matching how first_click is stored.
func toNaiveUTC(t time.Time) time.Time {
	return t.UTC()
}

// persistSubmission writes s to the BigQuery submissions table and logs any failure at ERROR instead of returning it.
func (a *App) persistSubmission(ctx context.Context, s Submission) {
	if err := a.store.InsertSubmission(ctx, s.submissionRow(time.Now().UTC())); err != nil {
		a.log.Error("failed to persist submission", "submission_id", s.ID.String(), "error", err)
	}
}

// submissionRow maps s to its BigQuery row, stamping submittedAt.
func (s Submission) submissionRow(submittedAt time.Time) SubmissionRow {
	row := SubmissionRow{
		SubmissionID: s.ID.String(),
		SubmittedAt:  submittedAt,
		Pickup:       s.Pickup,
		Dropoff:      s.Dropoff,
		GCLID:        nullString(s.GCLID),
		GBRAID:       nullString(s.GBRAID),
		WBRAID:       nullString(s.WBRAID),
	}
	if s.FirstClick != nil {
		row.FirstClick = bigquery.NullTimestamp{Timestamp: *s.FirstClick, Valid: true}
	}
	return row
}

// createInvoiceDraft creates a PayPal invoice draft for s with the submission ID as detail.reference, and returns its edit URL, or "" after logging any failure.
func (a *App) createInvoiceDraft(ctx context.Context, s Submission) string {
	token, err := a.paypal.token(ctx, a.http, a.cfg)
	if err != nil {
		a.log.Error("paypal token refresh failed", "error", err)
		return ""
	}
	id, err := a.postInvoiceDraft(ctx, token, s)
	if err != nil {
		a.log.Error("paypal create invoice draft failed", "submission_id", s.ID.String(), "error", err)
		return ""
	}
	return draftURL(id)
}

// postInvoiceDraft sends the create-draft request and returns the new draft's ID.
func (a *App) postInvoiceDraft(ctx context.Context, token string, s Submission) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, draftTimeout)
	defer cancel()

	payload, err := json.Marshal(newInvoiceDraftRequest(s, time.Now()))
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.PaypalInvoiceDraftURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := a.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, raw)
	}

	var body invoiceDraftResponse
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			return "", fmt.Errorf("decode response: %w", err)
		}
	}
	id, ok := draftIDFromResponse(body, resp.Header.Get("Location"))
	if !ok {
		return "", errors.New("response has no draft id")
	}
	return id, nil
}

// newInvoiceDraftRequest builds a $0 USD draft for s dated now, carrying the submission ID as detail.reference.
func newInvoiceDraftRequest(s Submission, now time.Time) invoiceDraftRequest {
	return invoiceDraftRequest{
		Detail: invoiceDetail{
			CurrencyCode: "USD",
			InvoiceDate:  now.Format(time.DateOnly),
			Reference:    s.ID.String(),
		},
		PrimaryRecipients: []invoiceRecipient{{
			BillingInfo: invoiceBillingInfo{
				EmailAddress: s.Email,
				Phones:       invoicePhones(s.Phone),
			},
		}},
		Items: []invoiceItem{{
			Name:       "BOOKING DRAFT",
			Quantity:   "1",
			UnitAmount: invoiceMoney{CurrencyCode: "USD", Value: "0.00"},
		}},
	}
}

// token returns a cached PayPal access token, refreshing it under the lock when it is missing or expired.
func (c *paypalTokenCache) token(ctx context.Context, client *http.Client, cfg Config) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.accessToken != "" && time.Now().Before(c.expiresAt) {
		return c.accessToken, nil
	}

	ctx, cancel := context.WithTimeout(ctx, draftTimeout)
	defer cancel()

	form := url.Values{"grant_type": {"client_credentials"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.PaypalOAuthURL, strings.NewReader(form))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Basic "+cfg.PaypalCreds)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return "", err
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, raw)
	}

	var body paypalTokenResponse
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", fmt.Errorf("decode token: %w", err)
	}
	if body.AccessToken == "" {
		return "", errors.New("token response has no access_token")
	}

	c.accessToken = body.AccessToken
	c.expiresAt = time.Now().Add(time.Duration(body.ExpiresIn)*time.Second - tokenRefreshSkew)
	return c.accessToken, nil
}

// invoicePhones splits an E.164 number into PayPal's phone format, or returns an empty slice if it does not parse.
func invoicePhones(e164 string) []invoicePhone {
	num, err := phonenumbers.Parse(e164, "")
	if err != nil {
		return []invoicePhone{}
	}
	return []invoicePhone{{
		CountryCode:    strconv.Itoa(int(num.GetCountryCode())),
		NationalNumber: strconv.FormatUint(num.GetNationalNumber(), 10),
		PhoneType:      "MOBILE",
	}}
}

// draftIDFromResponse returns the draft ID from the response body's id, otherwise from the last path segment of href or the Location header.
func draftIDFromResponse(body invoiceDraftResponse, location string) (string, bool) {
	if body.ID != "" {
		return body.ID, true
	}
	href := body.Href
	if href == "" {
		href = location
	}
	i := strings.LastIndex(href, "/")
	if i < 0 || i == len(href)-1 {
		return "", false
	}
	return href[i+1:], true
}

// draftURL returns the PayPal web URL for editing the draft with the given ID.
func draftURL(draftID string) string {
	return "https://www.paypal.com/invoice/s/" + draftID + "/edit"
}

// writeJSON writes v as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// nullString converts an optional string to a BigQuery nullable value.
func nullString(p *string) bigquery.NullString {
	if p == nil {
		return bigquery.NullString{}
	}
	return bigquery.NullString{StringVal: *p, Valid: true}
}

// deref returns *p, or "" if p is nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
