package main

// Integration tests: real HTTP handlers, real BigQuery and (for the webhook) the real Google Routes API.
// They need COBALT_E2E=1, BQ_PROJECT and GOOGLE_MAPS_API_KEY, plus BigQuery credentials:
// GCP_SERVICE_ACCOUNT_JSON, or Application Default Credentials (gcloud auth application-default login).
//
// Rows go to a scratch dataset, website_conversions_test_<run id>, created from bigquery/tables.sql on first
// use and deleted with its contents when the test binary exits, so production tables are never written.
// Each run gets a new name because streaming inserts fail for minutes into a table that was deleted and
// recreated under the same name. Datasets left by crashed runs are swept at the start of the next run.
// SMTP and the PayPal invoice API are faked: the email is rendered by the real Gmail sender and captured
// instead of delivered, and the webhook is signed with the test certificate from paypal_webhook_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"mime/quotedprintable"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/smtp"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/google/uuid"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
)

const (
	integrationDatasetPrefix = "website_conversions_test_"
	staleIntegrationDataset  = time.Hour // older scratch datasets are leftovers from a crashed run
)

// integrationDataset is this run's scratch dataset: the prefix plus a random run ID.
var integrationDataset = integrationDatasetPrefix + strings.ReplaceAll(uuid.NewString()[:13], "-", "")

// TestMain runs the tests, then deletes the integration dataset if any test created it.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := dropIntegrationDataset(); err != nil {
		fmt.Fprintf(os.Stderr, "deleting %s: %v\n", integrationDataset, err)
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

var integration struct {
	once  sync.Once
	bq    *bigquery.Client
	store *Store
	err   error
}

// integrationStore returns a Store on the scratch dataset, creating the dataset and its tables on first use.
func integrationStore(t *testing.T) *Store {
	t.Helper()
	requireE2E(t)
	project := os.Getenv("BQ_PROJECT")
	if project == "" {
		t.Skip("BQ_PROJECT is required")
	}
	integration.once.Do(func() {
		integration.bq, integration.err = newBigQueryClient(context.Background(), project, os.Getenv("GCP_SERVICE_ACCOUNT_JSON"))
		if integration.err != nil {
			return
		}
		sweepStaleIntegrationDatasets(context.Background(), integration.bq)
		integration.err = createIntegrationDataset(context.Background(), integration.bq)
		integration.store = NewStore(integration.bq, integrationDataset)
	})
	if integration.err != nil {
		t.Fatalf("set up %s: %v", integrationDataset, integration.err)
	}
	return integration.store
}

// sweepStaleIntegrationDatasets deletes scratch datasets older than staleIntegrationDataset, left behind by runs that crashed before TestMain could clean up.
func sweepStaleIntegrationDatasets(ctx context.Context, bq *bigquery.Client) {
	it := bq.Datasets(ctx)
	for {
		ds, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "listing datasets for cleanup: %v\n", err)
			return
		}
		if !strings.HasPrefix(ds.DatasetID, integrationDatasetPrefix) {
			continue
		}
		md, err := ds.Metadata(ctx)
		if err != nil || time.Since(md.CreationTime) < staleIntegrationDataset {
			continue // unreadable, or possibly another run in progress
		}
		if err := ds.DeleteWithContents(ctx); err != nil && !isNotFound(err) {
			fmt.Fprintf(os.Stderr, "deleting stale dataset %s: %v\n", ds.DatasetID, err)
		}
	}
}

// createIntegrationDataset creates this run's scratch dataset holding the tables from bigquery/tables.sql.
func createIntegrationDataset(ctx context.Context, bq *bigquery.Client) error {
	ds := bq.Dataset(integrationDataset)
	md := &bigquery.DatasetMetadata{
		Description:            "Scratch dataset for cmd/web integration tests; deleted at the end of the run.",
		DefaultTableExpiration: 24 * time.Hour, // backstop if both the run and the next sweep fail to delete it
	}
	if prod := os.Getenv("BQ_DATASET"); prod != "" {
		if p, err := bq.Dataset(prod).Metadata(ctx); err == nil {
			md.Location = p.Location // keep queries in the same location as production
		}
	}
	if err := ds.Create(ctx, md); err != nil {
		return fmt.Errorf("create dataset: %w", err)
	}

	ddl, err := os.ReadFile("../../bigquery/tables.sql")
	if err != nil {
		return err
	}
	q := bq.Query(string(ddl))
	q.DefaultProjectID = bq.Project()
	q.DefaultDatasetID = integrationDataset
	if err := runQuery(ctx, q); err != nil {
		return fmt.Errorf("create tables: %w", err)
	}
	return nil
}

// dropIntegrationDataset deletes the scratch dataset and closes the client, if a test set them up.
func dropIntegrationDataset() error {
	if integration.bq == nil {
		return nil
	}
	defer integration.bq.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := integration.bq.Dataset(integrationDataset).DeleteWithContents(ctx); err != nil && !isNotFound(err) {
		return err
	}
	fmt.Fprintf(os.Stderr, "cleanup: deleted BigQuery scratch dataset %s\n", integrationDataset)
	return nil
}

// runQuery runs q to completion and returns the job's error, if any.
func runQuery(ctx context.Context, q *bigquery.Query) error {
	job, err := q.Run(ctx)
	if err != nil {
		return err
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return err
	}
	return status.Err()
}

// isNotFound reports whether err is a BigQuery 404.
func isNotFound(err error) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == http.StatusNotFound
}

// readRows returns every row of table whose idColumn equals id, loaded into T.
func readRows[T any](t *testing.T, s *Store, table, idColumn, id string) []T {
	t.Helper()
	q := s.bq.Query(fmt.Sprintf("SELECT * FROM %s WHERE %s = @id", s.table(table), idColumn))
	q.Parameters = []bigquery.QueryParameter{{Name: "id", Value: id}}
	it, err := q.Read(t.Context())
	if err != nil {
		t.Fatalf("query %s: %v", table, err)
	}
	var rows []T
	for {
		var row T
		err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			return rows
		}
		if err != nil {
			t.Fatalf("read %s: %v", table, err)
		}
		rows = append(rows, row)
	}
}

// testLogger sends the app's logs to t.Log, so a failed background write shows up in the test output.
func testLogger(t *testing.T) *slog.Logger {
	return slog.New(slog.NewTextHandler(testLogWriter{t}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

// capturedEmail is one SMTP delivery recorded instead of sent.
type capturedEmail struct {
	from string
	to   []string
	msg  []byte
}

// fakePaypalInvoicing serves the OAuth and create-draft endpoints, recording each draft request.
func fakePaypalInvoicing(t *testing.T, draftID string) (srv *httptest.Server, drafts *[]invoiceDraftRequest) {
	t.Helper()
	var mu sync.Mutex
	drafts = &[]invoiceDraftRequest{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, paypalTokenResponse{AccessToken: "integration-token", ExpiresIn: 3600})
	})
	mux.HandleFunc("POST /v2/invoicing/invoices", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer integration-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var d invoiceDraftRequest
		if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		*drafts = append(*drafts, d)
		mu.Unlock()
		writeJSON(w, http.StatusCreated, map[string]string{"id": draftID})
	})
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, drafts
}

// A valid booking must email the lead and write a submissions row with the form's values.
func TestBookingSendsEmailAndWritesSubmission(t *testing.T) {
	store := integrationStore(t)

	const draftID = "INV2-INTEGRATION-TEST"
	paypal, drafts := fakePaypalInvoicing(t, draftID)

	var emails []capturedEmail
	templates, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	gmail := &Gmail{
		addr:      "smtp.invalid:587",
		templates: templates,
		sendMail: func(_ context.Context, _ string, _ smtp.Auth, from string, to []string, msg []byte) error {
			emails = append(emails, capturedEmail{from: from, to: to, msg: msg})
			return nil
		},
	}

	cfg := testConfig()
	cfg.SMTPUser = "sender@example.com"
	cfg.CobaltGmail = "leads@example.com"
	cfg.PaypalOAuthURL = paypal.URL + "/v1/oauth2/token"
	cfg.PaypalInvoiceDraftURL = paypal.URL + "/v2/invoicing/invoices"
	app := newTestApp(cfg, paypal.Client())
	app.log = testLogger(t)
	app.gmail = gmail
	app.store = store

	gclid := "integration-gclid-" + uuid.NewString()
	payload := userSubmission()
	payload["datetime"] = "2026-12-05T14:30:00-05:00"
	payload["first_click"] = "2026-11-30T09:15:00-05:00"
	payload["gclid"] = gclid
	payload["vehicle"] = "sprinter"
	payload["pickup_place_id"] = "ChIJAVkD4S_99IgRSLCSGO-jF0E" // ATL
	payload["dropoff_place_id"] = ""                           // typed address: stored as null
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	before := time.Now().UTC()
	req := httptest.NewRequest(http.MethodPost, "/api/bookings", strings.NewReader(string(body)))
	req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	app.bg.Wait() // the BigQuery write runs after the response
	after := time.Now().UTC()

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body)
	}

	// The invoice draft carries the submission ID, which links the email, the invoice and the row.
	if len(*drafts) != 1 {
		t.Fatalf("invoice drafts = %d, want 1", len(*drafts))
	}
	id := (*drafts)[0].Detail.Reference
	if _, err := uuid.Parse(id); err != nil {
		t.Fatalf("draft reference %q is not a submission UUID", id)
	}

	// Exactly one email, from the sender to the leads inbox, linking the draft. The template shows the
	// submission ID only when there is no draft link; with one, the ID travels as the draft's reference.
	if len(emails) != 1 {
		t.Fatalf("emails sent = %d, want 1", len(emails))
	}
	e := emails[0]
	if e.from != cfg.SMTPUser || len(e.to) != 1 || e.to[0] != cfg.CobaltGmail {
		t.Errorf("email envelope from %q to %v, want %q to [%q]", e.from, e.to, cfg.SMTPUser, cfg.CobaltGmail)
	}
	msg, err := mail.ReadMessage(strings.NewReader(string(e.msg)))
	if err != nil {
		t.Fatalf("parse email: %v", err)
	}
	html, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatalf("decode email body: %v", err)
	}
	for _, want := range []string{draftURL(draftID), payload["pickup"].(string), payload["dropoff"].(string)} {
		if !strings.Contains(string(html), want) {
			t.Errorf("email body is missing %q", want)
		}
	}

	// Exactly one submissions row with the form's values.
	rows := readRows[SubmissionRow](t, store, submissionsTable, "submission_id", id)
	if len(rows) != 1 {
		t.Fatalf("submissions rows for %s = %d, want 1", id, len(rows))
	}
	got := rows[0]
	wantPickupAt := time.Date(2026, 12, 5, 19, 30, 0, 0, time.UTC)
	wantFirstClick := time.Date(2026, 11, 30, 14, 15, 0, 0, time.UTC)
	if got.Pickup != payload["pickup"] || got.Dropoff != payload["dropoff"] {
		t.Errorf("route = %q -> %q, want %q -> %q", got.Pickup, got.Dropoff, payload["pickup"], payload["dropoff"])
	}
	if !got.PickupAt.Equal(wantPickupAt) {
		t.Errorf("pickup_at = %v, want %v", got.PickupAt, wantPickupAt)
	}
	if got.PickupPlaceID != (bigquery.NullString{StringVal: "ChIJAVkD4S_99IgRSLCSGO-jF0E", Valid: true}) {
		t.Errorf("pickup_place_id = %v, want the ATL place ID", got.PickupPlaceID)
	}
	if got.DropoffPlaceID.Valid {
		t.Errorf("dropoff_place_id = %v, want null for a blank place ID", got.DropoffPlaceID)
	}
	if got.Email != payload["email"] || got.Phone != "+14155552671" {
		t.Errorf("contact = %q / %q, want %q / +14155552671", got.Email, got.Phone, payload["email"])
	}
	if got.Vehicle != "sprinter" {
		t.Errorf("vehicle = %q, want sprinter", got.Vehicle)
	}
	if !got.GCLID.Valid || got.GCLID.StringVal != gclid {
		t.Errorf("gclid = %v, want %q", got.GCLID, gclid)
	}
	if got.GBRAID.Valid || got.WBRAID.Valid {
		t.Errorf("gbraid = %v, wbraid = %v, want both null", got.GBRAID, got.WBRAID)
	}
	if !got.FirstClick.Valid || !got.FirstClick.Timestamp.Equal(wantFirstClick) {
		t.Errorf("first_click = %v, want %v", got.FirstClick, wantFirstClick)
	}
	if got.SubmittedAt.Before(before.Truncate(time.Microsecond)) || got.SubmittedAt.After(after) {
		t.Errorf("submitted_at = %v, want between %v and %v", got.SubmittedAt, before, after)
	}
}

// paidInvoiceEvent is an INVOICING.INVOICE.PAID webhook body for an invoice referencing submissionID.
func paidInvoiceEvent(eventID, submissionID, value string, createTime time.Time) []byte {
	return fmt.Appendf(nil, `{
  "id": %q,
  "create_time": %q,
  "resource_type": "invoices",
  "event_type": "INVOICING.INVOICE.PAID",
  "summary": "An invoice was paid",
  "resource_version": "2.0",
  "resource": {"invoice": {
    "id": "INV2-INTEGRATION-TEST",
    "status": "PAID",
    "detail": {"invoice_number": "0042", "invoice_date": "2026-12-01", "reference": %q},
    "amount": {"currency_code": "USD", "value": %q},
    "primary_recipients": [
      {"billing_info": {"email_address": "rider@example.com",
        "phones": [{"country_code": "1", "national_number": "4155552671", "phone_type": "MOBILE"}]}}
    ]
  }}
}`, eventID, createTime.Format(time.RFC3339), submissionID, value)
}

// A signed PAID webhook must write one conversions row with the invoice's values and the route's miles and minutes; a redelivery must not add a second.
func TestPaidInvoiceWebhookWritesConversion(t *testing.T) {
	store := integrationStore(t)
	mapsKey := os.Getenv("GOOGLE_MAPS_API_KEY")
	if mapsKey == "" {
		t.Skip("GOOGLE_MAPS_API_KEY is required")
	}

	// The submission the invoice references; its route gives the conversion's miles and minutes.
	// The pickup place ID is invalid on purpose: Routes rejects it, so the miles prove the address fallback works.
	submissionID := uuid.NewString()
	err := store.InsertSubmission(t.Context(), SubmissionRow{
		SubmissionID:  submissionID,
		SubmittedAt:   time.Now().UTC(),
		Pickup:        "100 College Station Rd, Athens, GA 30602",
		PickupPlaceID: bigquery.NullString{StringVal: "ChIJ-not-a-real-place-id", Valid: true},
		Dropoff:       "6000 N Terminal Pkwy, Atlanta, GA 30320",
		PickupAt:      time.Now().UTC().Add(72 * time.Hour),
		Vehicle:       "suv",
		Email:         "booker@example.com",
		Phone:         "+17065550142",
	})
	if err != nil {
		t.Fatalf("insert submission: %v", err)
	}

	key, certPEM := testSigningCert(t)
	var certFetches atomic.Int32
	app := newTestApp(testConfig(), certClient(certPEM, &certFetches))
	app.log = testLogger(t)
	app.store = store
	app.maps = NewMapsClient(mapsKey, &http.Client{Timeout: outboundHTTPTimeout})

	eventID := "WH-INTEGRATION-" + uuid.NewString()
	createTime := time.Now().UTC().Truncate(time.Second)
	body := paidInvoiceEvent(eventID, submissionID, "312.50", createTime)

	post := func() int {
		rec := httptest.NewRecorder()
		app.routes().ServeHTTP(rec, buildPaypalRequest(t, body, key, nil))
		return rec.Code
	}
	if code := post(); code != http.StatusOK {
		t.Fatalf("first delivery: status %d, want 200", code)
	}

	rows := readRows[ConversionRow](t, store, conversionsTable, "event_id", eventID)
	if len(rows) != 1 {
		t.Fatalf("conversions rows for %s = %d, want 1", eventID, len(rows))
	}
	got := rows[0]
	if !got.SubmissionID.Valid || got.SubmissionID.StringVal != submissionID {
		t.Errorf("submission_id = %v, want %s", got.SubmissionID, submissionID)
	}
	if got.Price == nil || got.Price.Cmp(big.NewRat(31250, 100)) != 0 {
		t.Errorf("price = %v, want 312.50", got.Price)
	}
	if got.Currency != "USD" {
		t.Errorf("currency = %q, want USD", got.Currency)
	}
	if !got.Email.Valid || got.Email.StringVal != "rider@example.com" {
		t.Errorf("email = %v, want the invoice's billing email rider@example.com", got.Email)
	}
	if !got.Phone.Valid || got.Phone.StringVal != "+14155552671" {
		t.Errorf("phone = %v, want +14155552671", got.Phone)
	}
	if !got.ConvertedAt.Equal(createTime) {
		t.Errorf("converted_at = %v, want the event's create_time %v", got.ConvertedAt, createTime)
	}
	// Athens -> ATL is about 80 miles and 90 minutes; the ranges allow for traffic and route changes.
	if !got.Miles.Valid || got.Miles.Float64 < 50 || got.Miles.Float64 > 120 {
		t.Errorf("miles = %v, want 50-120", got.Miles)
	}
	if !got.Minutes.Valid || got.Minutes.Float64 < 45 || got.Minutes.Float64 > 240 {
		t.Errorf("minutes = %v, want 45-240", got.Minutes)
	}

	// PayPal redelivers on timeouts; the MERGE on event_id must keep it to one row.
	if code := post(); code != http.StatusOK {
		t.Fatalf("redelivery: status %d, want 200", code)
	}
	if n := len(readRows[ConversionRow](t, store, conversionsTable, "event_id", eventID)); n != 1 {
		t.Errorf("conversions rows after redelivery = %d, want 1", n)
	}
}
