package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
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
// A submission with a first_click must map to a row whose inferred schema matches the submissions table in bigquery/tables.sql.
func TestSubmissionValuesAreValidBigQueryTypes(t *testing.T) {
	payload := userSubmission()
	payload["first_click"] = "2026-09-16T12:00:00-04:00"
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
		"submission_id":    {bigquery.StringFieldType, true},
		"submitted_at":     {bigquery.TimestampFieldType, true},
		"pickup":           {bigquery.StringFieldType, true},
		"dropoff":          {bigquery.StringFieldType, true},
		"pickup_at":        {bigquery.TimestampFieldType, true},
		"vehicle":          {bigquery.StringFieldType, true},
		"gclid":            {bigquery.StringFieldType, false},
		"gbraid":           {bigquery.StringFieldType, false},
		"wbraid":           {bigquery.StringFieldType, false},
		"first_click":      {bigquery.TimestampFieldType, false},
		"pickup_place_id":  {bigquery.StringFieldType, false},
		"dropoff_place_id": {bigquery.StringFieldType, false},
		"email":            {bigquery.StringFieldType, true},
		"phone":            {bigquery.StringFieldType, true},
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
	wantClick := time.Date(2026, 9, 16, 16, 0, 0, 0, time.UTC) // 12:00 at -04:00
	if !row.FirstClick.Valid || !row.FirstClick.Timestamp.Equal(wantClick) {
		t.Errorf("first_click = %+v, want %s", row.FirstClick, wantClick)
	}
}

// Datetimes that are not RFC 3339 are rejected, including any without a UTC offset; the server never assumes a timezone.
func TestDatetimesWithoutTimezoneAreInvalid(t *testing.T) {
	for _, field := range []string{"datetime", "first_click"} {
		for _, v := range []string{"2026-12-05T14:30", "2026-12-05T14:30:00", "2026-12-05T14:30:00.123", "2026-12-05T14:30-05:00"} {
			t.Run(field+"="+v, func(t *testing.T) {
				payload := userSubmission()
				payload[field] = v
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				_, invalid, err := decodeSubmission(body)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Contains(invalid, field) {
					t.Errorf("invalid = %v, want it to contain %q", invalid, field)
				}
			})
		}
	}
}

// RFC 3339 datetimes with Z or a numeric offset are accepted, with or without fractional seconds, and keep their instant.
func TestDatetimesWithTimezoneAreValid(t *testing.T) {
	want := time.Date(2026, 12, 5, 19, 30, 0, 0, time.UTC)
	for _, v := range []string{"2026-12-05T19:30:00Z", "2026-12-05T14:30:00-05:00", "2026-12-05T19:30:00.000Z"} {
		t.Run(v, func(t *testing.T) {
			payload := userSubmission()
			payload["datetime"] = v
			payload["first_click"] = v
			s := mustDecodeSubmission(t, payload)
			if !s.Datetime.Equal(want) {
				t.Errorf("datetime = %v, want %v", s.Datetime, want)
			}
			if s.FirstClick == nil || !s.FirstClick.Equal(want) {
				t.Errorf("first_click = %v, want %v", s.FirstClick, want)
			}
		})
	}
}

// The form's three vehicle choices are accepted as sent; "other" is the "Not sure, recommend one" option.
func TestFormVehiclesAreValid(t *testing.T) {
	for _, v := range []string{"suv", "sprinter", "other"} {
		t.Run(v, func(t *testing.T) {
			payload := userSubmission()
			payload["vehicle"] = v
			if s := mustDecodeSubmission(t, payload); s.Vehicle != v {
				t.Errorf("vehicle = %q, want %q", s.Vehicle, v)
			}
		})
	}
}

// A vehicle outside the form's choices is reported as an invalid field.
func TestUnknownVehicleIsInvalid(t *testing.T) {
	payload := userSubmission()
	payload["vehicle"] = "limo"
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	_, invalid, err := decodeSubmission(body)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(invalid, "vehicle") {
		t.Errorf("invalid = %v, want it to contain %q", invalid, "vehicle")
	}
}

// Blank optional fields are treated like missing ones: nil in the submission, null in BigQuery, never an invalid field.
func TestBlankOptionalFieldsAreNil(t *testing.T) {
	for _, blank := range []string{"", "   "} {
		t.Run(fmt.Sprintf("%q", blank), func(t *testing.T) {
			payload := userSubmission()
			for _, k := range []string{"notes", "first_click", "gclid", "gbraid", "wbraid", "pickup_place_id", "dropoff_place_id"} {
				payload[k] = blank
			}
			s := mustDecodeSubmission(t, payload)
			if s.Notes != nil || s.FirstClick != nil || s.GCLID != nil || s.GBRAID != nil || s.WBRAID != nil {
				t.Errorf("notes=%v first_click=%v gclid=%v gbraid=%v wbraid=%v, want all nil", s.Notes, s.FirstClick, s.GCLID, s.GBRAID, s.WBRAID)
			}
			row := s.submissionRow(time.Now().UTC())
			if row.GCLID.Valid || row.GBRAID.Valid || row.WBRAID.Valid || row.FirstClick.Valid {
				t.Errorf("row click fields = %v %v %v %v, want all null", row.GCLID, row.GBRAID, row.WBRAID, row.FirstClick)
			}
			if row.PickupPlaceID.Valid || row.DropoffPlaceID.Valid {
				t.Errorf("row place IDs = %v %v, want both null", row.PickupPlaceID, row.DropoffPlaceID)
			}
		})
	}
}

// Place IDs from the form's autocomplete are kept with the address text and written to the row; extra Places fields such as lat/lng are ignored.
func TestPlaceIDsAreStored(t *testing.T) {
	payload := userSubmission()
	payload["pickup_place_id"] = "ChIJAVkD4S_99IgRSLCSGO-jF0E"
	payload["dropoff_place_id"] = "ChIJX1kd_XDy9ogRNHyJ75mJmBM"
	payload["pickup_lat"] = 33.6324187
	payload["pickup_address"] = "6000 N Terminal Pkwy Ste 4000, Atlanta, GA 30320"

	row := mustDecodeSubmission(t, payload).submissionRow(time.Now().UTC())
	if row.PickupPlaceID != (bigquery.NullString{StringVal: "ChIJAVkD4S_99IgRSLCSGO-jF0E", Valid: true}) {
		t.Errorf("pickup_place_id = %v", row.PickupPlaceID)
	}
	if row.DropoffPlaceID != (bigquery.NullString{StringVal: "ChIJX1kd_XDy9ogRNHyJ75mJmBM", Valid: true}) {
		t.Errorf("dropoff_place_id = %v", row.DropoffPlaceID)
	}
	if row.Pickup != payload["pickup"] || row.Dropoff != payload["dropoff"] {
		t.Errorf("address text = %q -> %q, want it kept as the fallback", row.Pickup, row.Dropoff)
	}
}

// The booker's email and phone from the form are written to the submissions row, the phone normalized to E.164.
func TestSubmissionRowHasBookerContact(t *testing.T) {
	payload := userSubmission()
	payload["phone"] = "(706) 555-0142"
	row := mustDecodeSubmission(t, payload).submissionRow(time.Now().UTC())
	if row.Email != payload["email"] {
		t.Errorf("email = %q, want %q", row.Email, payload["email"])
	}
	if row.Phone != "+17065550142" {
		t.Errorf("phone = %q, want +17065550142", row.Phone)
	}
}
