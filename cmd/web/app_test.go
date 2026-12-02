package main

import (
	"bufio"
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
)

// testConfig is the unit-test Config, mirroring the legacy `cfg` fixture.
func testConfig() Config {
	return Config{
		PaypalWebhookID:       "DEFAULT",
		PaypalCreds:           "test-creds",
		PaypalOAuthURL:        defaultPaypalOAuthURL,
		PaypalInvoiceDraftURL: defaultPaypalInvoiceDraftURL,
		AuthToken:             "test-token",
	}
}

// newTestApp builds an App with a silent logger, fresh PayPal caches, and the given HTTP client.
func newTestApp(cfg Config, client *http.Client) *App {
	return &App{
		cfg:    cfg,
		http:   client,
		log:    slog.New(slog.DiscardHandler),
		paypal: &paypalTokenCache{},
		certs:  newPaypalCertCache(),
	}
}

// fakeMailer captures emails instead of sending them over SMTP.
type fakeMailer struct {
	mu   sync.Mutex
	sent []Email
}

func (m *fakeMailer) Send(_ context.Context, email Email) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sent = append(m.sent, email)
	return nil
}

// fakeWarehouse captures submission rows instead of writing to BigQuery.
type fakeWarehouse struct {
	mu          sync.Mutex
	submissions []SubmissionRow
	route       *Route // returned by RouteFor for any submission; nil means not found
	conversions []ConversionRow
}

func (w *fakeWarehouse) InsertSubmission(_ context.Context, row SubmissionRow) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.submissions = append(w.submissions, row)
	return nil
}

func (w *fakeWarehouse) RouteFor(context.Context, string) (Route, bool, error) {
	if w.route == nil {
		return Route{}, false, nil
	}
	return *w.route, true, nil
}

func (w *fakeWarehouse) MergeConversion(_ context.Context, row ConversionRow) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.conversions = append(w.conversions, row)
	return true, nil
}

// requireE2E skips the test unless COBALT_E2E is set, then loads ../../.env.local (if present) into the environment.
func requireE2E(t *testing.T) {
	t.Helper()
	if os.Getenv("COBALT_E2E") == "" {
		t.Skip("e2e test: set COBALT_E2E=1 (reads PayPal sandbox and SMTP settings from .env.local or the environment)")
	}
	loadEnvFile(t, "../../.env.local")
}

// loadEnvFile sets KEY=VALUE lines from path as environment variables for the test, without overriding ones already set.
func loadEnvFile(t *testing.T, path string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"'`)
		if _, set := os.LookupEnv(key); !set {
			t.Setenv(key, val)
		}
	}
}

// envOr returns the environment variable key, or def if it is unset.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
