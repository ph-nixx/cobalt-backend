package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testCertURL    = "https://api.sandbox.paypal.com/fake-cert.pem"
	testWebhookID  = "DEFAULT"
	testTransmitID = "11111111-2222-3333-4444-555555555555"
	testTransmitAt = "2026-08-24T12:00:00Z"
)

const validEventPayload = `{
  "id": "WH-2WR32451HC0233532-1TR54305UM875670F",
  "create_time": "2026-08-24T22:12:06Z",
  "resource_type": "invoices",
  "event_type": "INVOICING.INVOICE.PAID",
  "summary": "An invoice was paid",
  "resource_version": "2.0",
  "resource": {"invoice": {
    "id": "INV2-XXXX-XXXX-XXXX-XXXX",
    "status": "MARKED_AS_PAID",
    "detail": {"invoice_number": "0001", "invoice_date": "2026-08-24"},
    "amount": {"currency_code": "USD", "value": "250.00"},
    "due_amount": {"currency_code": "USD", "value": "0.00"},
    "payments": {
      "paid_amount": {"currency_code": "USD", "value": "250.00"},
      "transactions": [
        {"type": "PAYPAL", "payment_id": "TXNID12345", "payment_date": "2026-08-24", "method": "PAYPAL",
         "amount": {"currency_code": "USD", "value": "250.00"}}
      ]
    }
  }},
  "links": [
    {"href": "https://api-m.paypal.com/v2/invoicing/invoices/INV2-XXXX-XXXX-XXXX-XXXX", "rel": "self", "method": "GET"}
  ]
}`

const malformedEventPayload = `{
  "id": "WH-2WR32451HC0233532-1TR54305UM875670F",
  "create_time": "2026-08-24T22:12:06Z",
  "resource_type": "invoices",
  "event_type": "INVOICING.INVOICE.PAID",
  "summary": "An invoice was paid",
  "resource_version": "2.0",
  "resource": {"invoice": {
    "id": "INV2-XXXX-XXXX-XXXX-XXXX",
    "status": "PAID",
    "detail": {"invoice_number": "0001", "invoice_date": "2026-08-24"},
    "amount": {"currency_code": "USD", "value": "not-a-number"},
    "due_amount": {"currency_code": "USD", "value": "0.00"},
    "payments": {
      "paid_amount": {"currency_code": "USD", "value": "250.00"},
      "transactions": [
        {"type": "PAYPAL", "payment_id": "TXNID12345", "payment_date": "2026-08-24", "method": "PAYPAL",
         "amount": {"currency_code": "USD", "value": "250.00"}}
      ]
    }
  }},
  "links": [
    {"href": "https://api-m.paypal.com/v2/invoicing/invoices/INV2-XXXX-XXXX-XXXX-XXXX", "rel": "self", "method": "GET"}
  ]
}`

var (
	testKeyOnce sync.Once
	testKey     *rsa.PrivateKey
	testCertPEM []byte
)

// testSigningCert returns a module-wide RSA key and a self-signed PEM certificate for it, valid for a day either side of now.
func testSigningCert(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	testKeyOnce.Do(func() {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		name := pkix.Name{CommonName: "paypal-test"}
		now := time.Now()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(now.UnixNano()),
			Subject:      name,
			Issuer:       name,
			NotBefore:    now.Add(-24 * time.Hour),
			NotAfter:     now.Add(24 * time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			panic(err)
		}
		testKey = key
		testCertPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	})
	return testKey, testCertPEM
}

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// certClient serves certPEM at testCertURL and 404 everywhere else, counting certificate fetches in hits.
func certClient(certPEM []byte, hits *atomic.Int32) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != testCertURL {
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
		}
		hits.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(certPEM)), Request: r}, nil
	})}
}

// buildPaypalRequest builds a webhook POST; with nil headers it signs body with key the way PayPal does.
func buildPaypalRequest(t *testing.T, body []byte, key *rsa.PrivateKey, headers map[string]string) *http.Request {
	t.Helper()
	if headers == nil {
		msg := fmt.Sprintf("%s|%s|%s|%d", testTransmitID, testTransmitAt, testWebhookID, crc32.ChecksumIEEE(body))
		sum := sha256.Sum256([]byte(msg))
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		headers = map[string]string{
			"paypal-transmission-id":   testTransmitID,
			"paypal-transmission-time": testTransmitAt,
			"paypal-cert-url":          testCertURL,
			"paypal-transmission-sig":  base64.StdEncoding.EncodeToString(sig),
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/hooks/paypal", bytes.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

// Ported from webhooks/paypal_test.py::test_valid_payload_is_accepted.
func TestValidPayloadIsAccepted(t *testing.T) {
	key, certPEM := testSigningCert(t)
	var certFetches atomic.Int32
	app := newTestApp(testConfig(), certClient(certPEM, &certFetches))

	body := []byte(validEventPayload)
	event, status, err := app.authenticateWebhook(buildPaypalRequest(t, body, key, nil), body)
	if err != nil {
		t.Fatalf("valid HTTP request failed: status %d: %v", status, err)
	}
	if event.ID != "WH-2WR32451HC0233532-1TR54305UM875670F" {
		t.Errorf("event id = %q", event.ID)
	}
	if n := certFetches.Load(); n != 1 {
		t.Errorf("certificate fetches = %d, want 1", n)
	}
}

// Ported from webhooks/paypal_test.py::test_missing_headers_return_4xx.
func TestMissingHeadersReturn4xx(t *testing.T) {
	key, certPEM := testSigningCert(t)
	var certFetches atomic.Int32
	app := newTestApp(testConfig(), certClient(certPEM, &certFetches))

	body := []byte(validEventPayload)
	req := buildPaypalRequest(t, body, key, map[string]string{
		"paypal-transmission-id":  testTransmitID,
		"paypal-cert-url":         testCertURL,
		"paypal-transmission-sig": "unused",
	})
	_, status, err := app.authenticateWebhook(req, body)
	if err == nil || status != http.StatusBadRequest {
		t.Errorf("missing headers: status %d err %v, want 400", status, err)
	}
}

// Ported from webhooks/paypal_test.py::test_malformed_json_schema_returns_4xx.
func TestMalformedJSONSchemaReturns4xx(t *testing.T) {
	key, certPEM := testSigningCert(t)
	block, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	app := newTestApp(testConfig(), nil) // no HTTP client: the cert must come from the cache
	app.certs.certs[testCertURL] = cert

	body := []byte(malformedEventPayload)
	_, status, err := app.authenticateWebhook(buildPaypalRequest(t, body, key, nil), body)
	if err == nil || status != http.StatusBadRequest {
		t.Errorf("bad JSON schema: status %d err %v, want 400", status, err)
	}
}

// sandboxPaidEventPayload is a real INVOICING.INVOICE.PAID event delivered by the PayPal sandbox on 2026-12-02 after
// recording a cash payment on a server-created draft (links and metadata trimmed). It pins the shape PayPal really sends:
// resource_type "invoices", the invoice wrapped in resource.invoice, and status MARKED_AS_PAID for a recorded payment.
const sandboxPaidEventPayload = `{"id":"WH-7UL87773BE0820438-87559992UA7332912","event_version":"1.0","create_time":"2026-12-02T22:25:56.375Z","resource_type":"invoices","event_type":"INVOICING.INVOICE.PAID","summary":"An invoice is paid, partially paid, or payment is made and is pending.","resource":{"invoice":{"id":"INV2-JM6J-EDH8-3MDM-2P4J","status":"MARKED_AS_PAID","detail":{"reference":"9c796326-4831-4074-add1-aee6549f1b89","currency_code":"USD","category_code":"SHIPPABLE","invoice_number":"0007","invoice_date":"2026-12-02","payment_term":{"term_type":"NO_DUE_DATE"},"viewed_by_recipient":false,"group_draft":false,"archived":false},"invoicer":{},"primary_recipients":[{"billing_info":{"email_address":"sandbox-booker@example.com","phones":[{"country_code":"1","national_number":"7065550142","phone_type":"MOBILE"}]}}],"items":[{"id":"ITEM-2TR34797TG943663X","name":"BOOKING DRAFT","quantity":"1","unit_amount":{"currency_code":"USD","value":"125.00"}}],"amount":{"breakdown":{"item_total":{"currency_code":"USD","value":"125.00"},"tax_total":{"currency_code":"USD","value":"0.00"}},"currency_code":"USD","value":"125.00"},"due_amount":{"currency_code":"USD","value":"0.00"},"payments":{"paid_amount":{"currency_code":"USD","value":"125.00"},"transactions":[{"type":"EXTERNAL","payment_id":"EXTR-7DG68587661310431","payment_date":"2026-12-02","method":"CASH","amount":{"currency_code":"USD","value":"125.00"}}]}}}}`

// The event PayPal really sends must validate and map to the right conversion values.
func TestRealSandboxEventBuildsConversion(t *testing.T) {
	var e PaypalEvent
	if err := json.Unmarshal([]byte(sandboxPaidEventPayload), &e); err != nil {
		t.Fatal(err)
	}
	if err := e.validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !paidStatuses[e.Resource.Invoice.Status] {
		t.Fatalf("status %q is not treated as paid", e.Resource.Invoice.Status)
	}

	app := newTestApp(testConfig(), nil)
	app.store = &fakeWarehouse{} // no route: miles and minutes stay null
	row := app.buildConversion(t.Context(), e)

	if row.EventID != "WH-7UL87773BE0820438-87559992UA7332912" {
		t.Errorf("event_id = %q", row.EventID)
	}
	if row.SubmissionID.StringVal != "9c796326-4831-4074-add1-aee6549f1b89" {
		t.Errorf("submission_id = %v", row.SubmissionID)
	}
	if row.Price.Cmp(big.NewRat(125, 1)) != 0 || row.Currency != "USD" {
		t.Errorf("price = %v %s, want 125 USD", row.Price, row.Currency)
	}
	if row.Email.StringVal != "sandbox-booker@example.com" || row.Phone.StringVal != "+17065550142" {
		t.Errorf("billing contact = %v / %v", row.Email, row.Phone)
	}
	if want := time.Date(2026, 12, 2, 22, 25, 56, 375_000_000, time.UTC); !row.ConvertedAt.Equal(want) {
		t.Errorf("converted_at = %v, want %v", row.ConvertedAt, want)
	}
}

// PAID also fires for partial and pending payments: those are acknowledged with 200 so PayPal stops retrying, and nothing is recorded.
func TestPartiallyPaidInvoiceIsAcknowledgedNotRecorded(t *testing.T) {
	key, certPEM := testSigningCert(t)
	var certFetches atomic.Int32
	app := newTestApp(testConfig(), certClient(certPEM, &certFetches))
	store := &fakeWarehouse{}
	app.store = store

	body := bytes.Replace([]byte(sandboxPaidEventPayload), []byte(`"status":"MARKED_AS_PAID"`), []byte(`"status":"PARTIALLY_PAID"`), 1)
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, buildPaypalRequest(t, body, key, nil))

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if len(store.conversions) != 0 {
		t.Errorf("conversions recorded = %d, want 0", len(store.conversions))
	}
}
