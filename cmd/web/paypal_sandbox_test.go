package main

// End-to-end test of the paid-invoice webhook with real PayPal: the server runs in the test, PayPal's sandbox
// pushes a real, signed INVOICING.INVOICE.PAID event to it through a temporary Cloudflare tunnel, and the
// conversion row is checked in BigQuery.
//
// It needs COBALT_E2E=1 and COBALT_PAYPAL_E2E=1, PAYPAL_SANDBOX_CREDS (base64 "client_id:secret" of a sandbox
// REST app), BQ_PROJECT, GOOGLE_MAPS_API_KEY, BigQuery credentials, and cloudflared on PATH. It only ever talks
// to api-m.sandbox.paypal.com. Rows go to the integration scratch dataset, which is deleted after the run.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"github.com/google/uuid"
)

const (
	sandboxAPI          = "https://api-m.sandbox.paypal.com"
	sandboxOAuthURL     = sandboxAPI + "/v1/oauth2/token"
	sandboxInvoicesURL  = sandboxAPI + "/v2/invoicing/invoices"
	sandboxWebhooksURL  = sandboxAPI + "/v1/notifications/webhooks"
	sandboxInvoicePrice = "125.00"
	webhookWait         = 5 * time.Minute // sandbox deliveries are usually seconds, occasionally minutes
)

var tunnelURLPattern = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// sandboxClient calls the PayPal sandbox REST API with a cached OAuth token.
type sandboxClient struct {
	t      *testing.T
	http   *http.Client
	cfg    Config
	tokens *paypalTokenCache
	log    *stepLog // logs each call's method, path and status; nil for silent
}

// stepLog writes numbered, timestamped progress lines so a run's timeline is readable in the test output.
type stepLog struct {
	t     *testing.T
	start time.Time
	mu    sync.Mutex
	n     int
}

func newStepLog(t *testing.T) *stepLog { return &stepLog{t: t, start: time.Now()} }

// step logs the start of the next numbered step.
func (l *stepLog) step(format string, args ...any) {
	l.mu.Lock()
	l.n++
	n := l.n
	l.mu.Unlock()
	l.t.Logf("[%6.1fs] STEP %d: %s", time.Since(l.start).Seconds(), n, fmt.Sprintf(format, args...))
}

// info logs a detail within the current step.
func (l *stepLog) info(format string, args ...any) {
	l.t.Logf("[%6.1fs]   %s", time.Since(l.start).Seconds(), fmt.Sprintf(format, args...))
}

// do sends a JSON request to the sandbox and decodes a JSON response into out (if non-nil), failing the test on a non-2xx status.
func (c *sandboxClient) do(method, url string, body, out any) {
	c.t.Helper()
	if err := c.try(method, url, body, out); err != nil {
		c.t.Fatalf("%s %s: %v", method, url, err)
	}
}

// try is do without failing the test, for calls whose failure the caller handles.
func (c *sandboxClient) try(method, url string, body, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	token, err := c.tokens.token(ctx, c.http, c.cfg)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if c.log != nil {
		c.log.info("paypal %s %s -> %d", method, strings.TrimPrefix(url, sandboxAPI), resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, raw)
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// requirePaypalSandbox skips unless the sandbox test is opted into and every dependency is present, and returns the sandbox credentials.
func requirePaypalSandbox(t *testing.T) string {
	t.Helper()
	requireE2E(t)
	if os.Getenv("COBALT_PAYPAL_E2E") == "" {
		t.Skip("PayPal sandbox test: set COBALT_PAYPAL_E2E=1")
	}
	creds := os.Getenv("PAYPAL_SANDBOX_CREDS")
	if creds == "" {
		t.Skip("PAYPAL_SANDBOX_CREDS is required")
	}
	if os.Getenv("GOOGLE_MAPS_API_KEY") == "" {
		t.Skip("GOOGLE_MAPS_API_KEY is required")
	}
	if _, err := exec.LookPath("cloudflared"); err != nil {
		t.Skip("cloudflared is required on PATH")
	}
	return creds
}

// startTunnel runs a Cloudflare quick tunnel to localhost:port and returns its public https URL once it reaches the server.
func startTunnel(t *testing.T, port int, log *stepLog) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "cloudflared", "tunnel", "--no-autoupdate", "--url", fmt.Sprintf("http://127.0.0.1:%d", port))
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cloudflared: %v", err)
	}
	log.info("cloudflared started (pid %d) for http://127.0.0.1:%d", cmd.Process.Pid, port)
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		log.info("cleanup: cloudflared tunnel stopped")
	})

	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if u := tunnelURLPattern.FindString(sc.Text()); u != "" {
				select {
				case found <- u:
				default:
				}
			}
		}
	}()
	var url string
	select {
	case url = <-found:
		log.info("tunnel URL assigned: %s", url)
	case <-time.After(60 * time.Second):
		t.Fatal("cloudflared printed no tunnel URL within 60s")
	}

	// A quick tunnel takes a few seconds to resolve; GET on the webhook route answers 405 from our server once it does.
	deadline := time.Now().Add(90 * time.Second)
	for attempt := 1; ; attempt++ {
		resp, err := http.Get(url + "/api/hooks/paypal")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusMethodNotAllowed {
				log.info("tunnel reachable on probe %d (GET -> 405 from the server)", attempt)
				return url
			}
			log.info("tunnel probe %d: status %d, retrying", attempt, resp.StatusCode)
		} else {
			log.info("tunnel probe %d: %v, retrying", attempt, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel %s did not reach the server within 90s (last error %v)", url, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// registerSandboxWebhook subscribes url to INVOICING.INVOICE.PAID on the sandbox app, after removing webhooks left on old tunnel URLs, and returns the webhook ID.
func registerSandboxWebhook(t *testing.T, pp *sandboxClient, url string, log *stepLog) string {
	t.Helper()
	var list struct {
		Webhooks []struct {
			ID  string `json:"id"`
			URL string `json:"url"`
		} `json:"webhooks"`
	}
	pp.do(http.MethodGet, sandboxWebhooksURL, nil, &list)
	log.info("sandbox app has %d webhook(s) registered", len(list.Webhooks))
	for _, w := range list.Webhooks {
		if strings.Contains(w.URL, ".trycloudflare.com") {
			log.info("deleting leftover webhook %s for %s", w.ID, w.URL)
			_ = pp.try(http.MethodDelete, sandboxWebhooksURL+"/"+w.ID, nil, nil)
		}
	}

	var created struct {
		ID string `json:"id"`
	}
	pp.do(http.MethodPost, sandboxWebhooksURL, map[string]any{
		"url":         url,
		"event_types": []map[string]string{{"name": "INVOICING.INVOICE.PAID"}},
	}, &created)
	if created.ID == "" {
		t.Fatal("sandbox webhook registration returned no id")
	}
	log.info("registered webhook %s -> %s (INVOICING.INVOICE.PAID)", created.ID, url)
	t.Cleanup(func() {
		if err := pp.try(http.MethodDelete, sandboxWebhooksURL+"/"+created.ID, nil, nil); err != nil {
			log.info("cleanup: deleting webhook %s failed: %v", created.ID, err)
			return
		}
		log.info("cleanup: deleted webhook %s", created.ID)
	})
	return created.ID
}

// webhookRecorder wraps the app's handler, logging each request, each PayPal webhook body, and the status the server answered with.
type webhookRecorder struct {
	log  *stepLog
	next http.Handler
	mu   sync.Mutex
	hits int
}

// statusWriter remembers the status code a handler wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (h *webhookRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	isWebhook := r.Method == http.MethodPost && r.URL.Path == "/api/hooks/paypal"
	if isWebhook {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		h.mu.Lock()
		h.hits++
		n := h.hits
		h.mu.Unlock()
		h.log.info("webhook delivery %d arrived: transmission %s, %d bytes", n, r.Header.Get("paypal-transmission-id"), len(body))
		h.log.info("webhook delivery %d body: %s", n, body)
	} else {
		h.log.info("server: %s %s", r.Method, r.URL.Path)
	}
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	h.next.ServeHTTP(sw, r)
	h.log.info("server: answered %s %s with %d", r.Method, r.URL.Path, sw.status)
}

// payInvoice gives the server-created $0 draft a real line item, then records a cash payment so PayPal marks it PAID.
// If PayPal refuses a payment on a draft, it sends the invoice (without emailing anyone) and records the payment again.
func payInvoice(t *testing.T, pp *sandboxClient, invoiceID string, log *stepLog) {
	t.Helper()
	url := sandboxInvoicesURL + "/" + invoiceID

	var invoice map[string]any
	pp.do(http.MethodGet, url, nil, &invoice)
	detail, _ := invoice["detail"].(map[string]any)
	log.info("fetched draft %s: status %v, reference %v", invoiceID, invoice["status"], detail["reference"])
	items, _ := invoice["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("draft %s has no items: %v", invoiceID, invoice)
	}
	items[0].(map[string]any)["unit_amount"] = map[string]string{"currency_code": "USD", "value": sandboxInvoicePrice}
	for _, computed := range []string{"amount", "due_amount", "links"} { // totals PayPal recalculates from the items
		delete(invoice, computed)
	}
	pp.do(http.MethodPut, url+"?send_to_recipient=false&send_to_invoicer=false", invoice, nil)
	log.info("set the line item to %s USD (no email sent)", sandboxInvoicePrice)

	payment := map[string]any{
		"method":       "CASH",
		"payment_date": time.Now().UTC().Format(time.DateOnly),
		"amount":       map[string]string{"currency_code": "USD", "value": sandboxInvoicePrice},
	}
	err := pp.try(http.MethodPost, url+"/payments", payment, nil)
	if err == nil {
		log.info("recorded a %s USD cash payment directly on the draft", sandboxInvoicePrice)
		return
	}
	log.info("payment on draft refused (%v); sending the invoice without email, then paying", err)
	pp.do(http.MethodPost, url+"/send", map[string]bool{"send_to_recipient": false, "send_to_invoicer": false}, nil)
	pp.do(http.MethodPost, url+"/payments", payment, nil)
	log.info("recorded a %s USD cash payment after sending", sandboxInvoicePrice)
}

// A booking creates a real sandbox draft carrying the submission ID; paying it makes PayPal push a signed PAID
// webhook, which must write one conversion row with the invoice's price and billing contact and the trip's route.
func TestPaypalSandboxPaidInvoiceWritesConversion(t *testing.T) {
	log := newStepLog(t)

	log.step("check prerequisites")
	creds := requirePaypalSandbox(t)
	log.info("COBALT_PAYPAL_E2E set, PAYPAL_SANDBOX_CREDS present, GOOGLE_MAPS_API_KEY present, cloudflared on PATH")
	log.info("all PayPal calls go to %s", sandboxAPI)

	log.step("create the BigQuery scratch dataset")
	store := integrationStore(t)
	log.info("dataset %s.%s ready (tables from bigquery/tables.sql, deleted after the run)", store.bq.Project(), store.dataset)

	cfg := Config{
		PaypalCreds:           creds,
		PaypalOAuthURL:        sandboxOAuthURL,
		PaypalInvoiceDraftURL: sandboxInvoicesURL,
		SMTPUser:              "sender@example.com",
		CobaltGmail:           "leads@example.com",
		AuthToken:             uuid.NewString(),
	}
	client := &http.Client{Timeout: outboundHTTPTimeout}
	pp := &sandboxClient{t: t, http: client, cfg: cfg, tokens: &paypalTokenCache{}, log: log}

	log.step("start the server on localhost")
	// Listen first so the tunnel has a port; the webhook ID must be in the config before the server handles anything.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	app := newTestApp(cfg, client)
	app.log = testLogger(t)
	app.store = store
	app.maps = NewMapsClient(os.Getenv("GOOGLE_MAPS_API_KEY"), client)
	mail := &fakeMailer{}
	app.gmail = mail
	rec := &webhookRecorder{log: log, next: app.routes()}

	tunnelReady := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Until the webhook is registered only the tunnel probe arrives; answer it like the real route would.
		select {
		case <-tunnelReady:
			rec.ServeHTTP(w, r)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})}
	go srv.Serve(ln)
	t.Cleanup(func() {
		srv.Close()
		log.info("cleanup: server stopped")
	})
	log.info("listening on 127.0.0.1:%d (real handlers, real BigQuery and Routes API, email captured instead of sent)", port)

	log.step("open a Cloudflare quick tunnel")
	tunnel := startTunnel(t, port, log)

	log.step("register a sandbox webhook for the tunnel")
	app.cfg.PaypalWebhookID = registerSandboxWebhook(t, pp, tunnel+"/api/hooks/paypal", log)
	log.info("server will verify signatures against webhook ID %s", app.cfg.PaypalWebhookID)
	close(tunnelReady) // from here on requests reach the app, which now has the webhook ID

	log.step("submit a booking through the tunnel")
	payload := userSubmission()
	payload["pickup"] = "Hartsfield-Jackson Atlanta International Airport (ATL), North Terminal Parkway, Atlanta, GA"
	payload["pickup_place_id"] = "ChIJAVkD4S_99IgRSLCSGO-jF0E"
	payload["dropoff"] = "The Ritz-Carlton Reynolds, Lake Oconee, Lake Oconee Trail, Greensboro, GA"
	payload["dropoff_place_id"] = "ChIJX1kd_XDy9ogRNHyJ75mJmBM"
	payload["email"] = "sandbox-booker@example.com"
	payload["phone"] = "(706) 555-0142"
	body, _ := json.Marshal(payload)
	log.info("POST %s/api/bookings: ATL (place ID) -> Reynolds Lake Oconee (place ID), %s, %s", tunnel, payload["email"], payload["phone"])
	req, _ := http.NewRequest(http.MethodPost, tunnel+"/api/bookings", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("booking: %v", err)
	}
	resp.Body.Close()
	log.info("booking answered %d", resp.StatusCode)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("booking status = %d", resp.StatusCode)
	}
	mail.mu.Lock()
	sent := append([]Email(nil), mail.sent...)
	mail.mu.Unlock()
	if len(sent) != 1 {
		t.Fatalf("emails = %d, want 1", len(sent))
	}
	lead := sent[0].(BookingLead)
	submissionID := lead.ID.String()
	invoiceID := strings.TrimSuffix(strings.TrimPrefix(lead.InvoiceURL, "https://www.paypal.com/invoice/s/"), "/edit")
	if lead.InvoiceURL == "" || invoiceID == lead.InvoiceURL {
		t.Fatalf("no sandbox draft was created (invoice URL %q)", lead.InvoiceURL)
	}
	log.info("lead email captured: to %s, invoice link %s", lead.Recipient, lead.InvoiceURL)
	log.info("submission %s, sandbox draft %s", submissionID, invoiceID)

	log.step("wait for the submission row in BigQuery")
	// The submission row is written in the background after the response; the webhook needs it for the route.
	for attempt, deadline := 1, time.Now().Add(time.Minute); ; attempt++ {
		subs := readRows[SubmissionRow](t, store, submissionsTable, "submission_id", submissionID)
		if len(subs) == 1 {
			s := subs[0]
			log.info("found on check %d: place IDs %v / %v, vehicle %s, pickup_at %s",
				attempt, s.PickupPlaceID.StringVal, s.DropoffPlaceID.StringVal, s.Vehicle, s.PickupAt.Format(time.RFC3339))
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("submission row %s was not written within a minute", submissionID)
		}
		log.info("not there yet (check %d)", attempt)
		time.Sleep(2 * time.Second)
	}

	log.step("pay the sandbox invoice")
	paidAt := time.Now().UTC()
	payInvoice(t, pp, invoiceID, log)

	log.step("wait for PayPal's webhook and the conversion row (up to %s)", webhookWait)
	var rows []ConversionRow
	deadline := time.Now().Add(webhookWait)
	for attempt := 1; ; attempt++ {
		rows = readRows[ConversionRow](t, store, conversionsTable, "submission_id", submissionID)
		rec.mu.Lock()
		hits := rec.hits
		rec.mu.Unlock()
		if len(rows) > 0 {
			log.info("conversion row found on check %d (%s after payment, %d webhook deliveries)", attempt, time.Since(paidAt).Round(time.Second), hits)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("conversions rows for %s = 0 after %s (webhooks received: %d), want 1", submissionID, webhookWait, hits)
		}
		log.info("no conversion yet (check %d, %d webhook deliveries so far)", attempt, hits)
		time.Sleep(5 * time.Second)
	}
	if len(rows) != 1 {
		t.Fatalf("conversions rows for %s = %d, want 1", submissionID, len(rows))
	}

	log.step("check the conversion row")
	got := rows[0]
	log.info("event_id      %s", got.EventID)
	log.info("submission_id %s", got.SubmissionID.StringVal)
	log.info("price         %s %s", got.Price.FloatString(2), got.Currency)
	log.info("email         %v", got.Email.StringVal)
	log.info("phone         %v", got.Phone.StringVal)
	log.info("converted_at  %s", got.ConvertedAt.Format(time.RFC3339Nano))
	log.info("miles         %.1f", got.Miles.Float64)
	log.info("minutes       %.0f", got.Minutes.Float64)

	if !strings.HasPrefix(got.EventID, "WH-") {
		t.Errorf("event_id = %q, want a PayPal webhook event ID", got.EventID)
	}
	if got.Price == nil || got.Price.Cmp(big.NewRat(12500, 100)) != 0 || got.Currency != "USD" {
		t.Errorf("price = %v %s, want 125.00 USD", got.Price, got.Currency)
	}
	if got.Email != (bigquery.NullString{StringVal: "sandbox-booker@example.com", Valid: true}) {
		t.Errorf("email = %v, want the invoice's billing email", got.Email)
	}
	if got.Phone != (bigquery.NullString{StringVal: "+17065550142", Valid: true}) {
		t.Errorf("phone = %v, want the invoice's billing phone +17065550142", got.Phone)
	}
	if got.ConvertedAt.Before(paidAt.Add(-time.Minute)) || got.ConvertedAt.After(time.Now().UTC().Add(time.Minute)) {
		t.Errorf("converted_at = %v, want around the payment at %v", got.ConvertedAt, paidAt)
	}
	// ATL -> Reynolds Lake Oconee by place ID is about 88 miles and 87 minutes.
	if !got.Miles.Valid || got.Miles.Float64 < 70 || got.Miles.Float64 > 110 {
		t.Errorf("miles = %v, want 70-110", got.Miles)
	}
	if !got.Minutes.Valid || got.Minutes.Float64 < 60 || got.Minutes.Float64 > 240 {
		t.Errorf("minutes = %v, want 60-240", got.Minutes)
	}
	if !t.Failed() {
		log.info("all checks passed")
	}
	log.step("clean up (runs in reverse order of setup)")
}
