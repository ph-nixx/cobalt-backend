package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
)

// userSubmission is a raw payload shaped like what a client actually submits (no server-assigned id).
func userSubmission() map[string]any {
	return map[string]any{
		"name":     "Test Rider",
		"datetime": time.Now().UTC().Format(time.RFC3339Nano),
		"email":    "rider@example.com",
		"phone":    "+14155552671",
		"pickup":   "100 College Station Rd, Athens, GA",
		"dropoff":  "Hartsfield-Jackson Atlanta International Airport",
		"vehicle":  "suv",
		"service":  "airport",
	}
}

// mustDecodeSubmission validates payload like the handler does, failing the test on any invalid field.
func mustDecodeSubmission(t *testing.T, payload map[string]any) Submission {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	s, invalid, err := decodeSubmission(body)
	if err != nil || len(invalid) > 0 {
		t.Fatalf("decodeSubmission: err=%v invalid=%v", err, invalid)
	}
	return s
}

// Ported from bookings/submission_test.py::test_paypal_token_is_only_refreshed_once.
// When the PayPal token is expired, only one concurrent caller refreshes it; we are mainly testing for a race.
func TestPaypalTokenIsOnlyRefreshedOnce(t *testing.T) {
	const newToken = "fresh"
	var oauthHits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth", func(w http.ResponseWriter, r *http.Request) {
		oauthHits.Add(1)
		time.Sleep(20 * time.Millisecond) // widen the race window
		writeJSON(w, http.StatusOK, map[string]any{"access_token": newToken, "expires_in": 3600})
	})
	mux.HandleFunc("POST /invoices", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"id": "INV-1"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := testConfig()
	cfg.PaypalOAuthURL = srv.URL + "/oauth"
	cfg.PaypalInvoiceDraftURL = srv.URL + "/invoices"
	app := newTestApp(cfg, srv.Client())
	sub := mustDecodeSubmission(t, userSubmission())

	results := make([]string, 3)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = app.createInvoiceDraft(t.Context(), sub) })
	}
	wg.Wait()

	if n := oauthHits.Load(); n != 1 {
		t.Errorf("oauth requests = %d, want 1", n)
	}
	for i, r := range results {
		if r == "" {
			t.Errorf("result %d is empty", i)
		}
	}
	if app.paypal.accessToken != newToken {
		t.Errorf("cached token = %q, want %q", app.paypal.accessToken, newToken)
	}
}

// Ported from bookings/submission_test.py::test_submission_draft_is_created_then_email_is_sent (e2e, PayPal sandbox).
// The handler creates a real sandbox draft carrying the submission ID as its reference, emails the lead, and persists the submission.
func TestSubmissionDraftIsCreatedThenEmailIsSent(t *testing.T) {
	requireE2E(t)
	cfg := Config{
		PaypalCreds:           os.Getenv("PAYPAL_CREDS"),
		PaypalOAuthURL:        envOr("PAYPAL_OAUTH_URL", defaultPaypalOAuthURL),
		PaypalInvoiceDraftURL: envOr("PAYPAL_INVOICE_DRAFT_URL", defaultPaypalInvoiceDraftURL),
		SMTPUser:              os.Getenv("SMTP_USER"),
		CobaltGmail:           os.Getenv("COBALT_GMAIL"),
		AuthToken:             os.Getenv("AUTH_TOKEN"),
	}
	if cfg.PaypalCreds == "" || cfg.AuthToken == "" {
		t.Skip("PAYPAL_CREDS and AUTH_TOKEN are required")
	}

	client := &http.Client{Timeout: 30 * time.Second}
	app := newTestApp(cfg, client)
	mail := &fakeMailer{}
	store := &fakeWarehouse{}
	app.gmail, app.store = mail, store

	body, _ := json.Marshal(userSubmission())
	req := httptest.NewRequest(http.MethodPost, "/api/bookings", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	rec := httptest.NewRecorder()

	app.handleBooking(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}
	app.bg.Wait()

	if len(mail.sent) != 1 {
		t.Fatalf("emails sent = %d, want 1", len(mail.sent))
	}
	lead := mail.sent[0].(BookingLead)
	if lead.InvoiceURL == "" {
		t.Fatal("lead has no invoice URL")
	}
	if len(store.submissions) != 1 {
		t.Errorf("submissions persisted = %d, want 1", len(store.submissions))
	}

	parts := strings.Split(lead.InvoiceURL, "/")
	invoiceID := parts[len(parts)-2]
	invoiceURL := cfg.PaypalInvoiceDraftURL + "/" + invoiceID
	token := app.paypal.accessToken

	t.Cleanup(func() {
		req, _ := http.NewRequest(http.MethodDelete, invoiceURL, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("delete draft: %v", err)
			return
		}
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Errorf("delete draft: status %d", resp.StatusCode)
		}
	})

	getReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, invoiceURL, nil)
	getReq.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(getReq)
	if err != nil {
		t.Fatalf("fetch draft: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("couldn't fetch the invoice linked in the email: status %d", resp.StatusCode)
	}
	var invoice struct {
		Detail Detail `json:"detail"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&invoice); err != nil {
		t.Fatalf("decode draft: %v", err)
	}
	if invoice.Detail.Reference != lead.ID.String() {
		t.Errorf("draft reference = %q, want submission ID %s", invoice.Detail.Reference, lead.ID)
	}
}

// Ported from bookings/submission_test.py::test_submission_values_are_valid_pg_types.
// A submission with a naive first_click must map to a row whose inferred schema matches the submissions table in bigquery/tables.sql.
func TestSubmissionValuesAreValidBigQueryTypes(t *testing.T) {
	payload := userSubmission()
	payload["first_click"] = "2026-09-16T12:00:00"
	s := mustDecodeSubmission(t, payload)
	row := s.submissionRow(time.Now().UTC())

	schema, err := bigquery.InferSchema(row)
	if err != nil {
		t.Fatalf("InferSchema: %v", err)
	}

	want := map[string]struct {
		typ      bigquery.FieldType
		required bool
	}{
		"submission_id": {bigquery.StringFieldType, true},
		"submitted_at":  {bigquery.TimestampFieldType, true},
		"pickup":        {bigquery.StringFieldType, true},
		"dropoff":       {bigquery.StringFieldType, true},
		"gclid":         {bigquery.StringFieldType, false},
		"gbraid":        {bigquery.StringFieldType, false},
		"wbraid":        {bigquery.StringFieldType, false},
		"first_click":   {bigquery.TimestampFieldType, false},
	}
	if len(schema) != len(want) {
		t.Errorf("schema has %d fields, want %d", len(schema), len(want))
	}
	for _, f := range schema {
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("unexpected column %q", f.Name)
			continue
		}
		if f.Type != w.typ || f.Required != w.required {
			t.Errorf("%s: type %s required %v, want %s required %v", f.Name, f.Type, f.Required, w.typ, w.required)
		}
	}

	if _, _, err := (&bigquery.StructSaver{Struct: row, InsertID: row.SubmissionID}).Save(); err != nil {
		t.Fatalf("StructSaver.Save: %v", err)
	}
	wantClick := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	if !row.FirstClick.Valid || !row.FirstClick.Timestamp.Equal(wantClick) {
		t.Errorf("first_click = %+v, want %s", row.FirstClick, wantClick)
	}
}
