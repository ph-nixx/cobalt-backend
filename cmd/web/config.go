package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/option"
)

// Config holds every setting the server reads from environment variables of the same name.
type Config struct {
	PaypalWebhookID       string // PAYPAL_WEBHOOK_ID, required
	PaypalCreds           string // PAYPAL_CREDS, required (base64 "client_id:secret")
	PaypalOAuthURL        string // PAYPAL_OAUTH_URL, default "https://api-m.paypal.com/v1/oauth2/token"
	PaypalInvoiceDraftURL string // PAYPAL_INVOICE_DRAFT_URL, default "https://api-m.paypal.com/v2/invoicing/invoices"
	BQProject             string // BQ_PROJECT, required
	BQDataset             string // BQ_DATASET, required
	GCPCredentialsJSON    string // GCP_SERVICE_ACCOUNT_JSON, optional; falls back to Application Default Credentials
	GoogleMapsAPIKey      string // GOOGLE_MAPS_API_KEY, required (Routes API)
	SMTPUser              string // SMTP_USER, required
	SMTPPassword          string // SMTP_PASSWORD, required
	CobaltGmail           string // COBALT_GMAIL, required
	AuthToken             string // AUTH_TOKEN, required
}

const (
	defaultPaypalOAuthURL        = "https://api-m.paypal.com/v1/oauth2/token"
	defaultPaypalInvoiceDraftURL = "https://api-m.paypal.com/v2/invoicing/invoices"
	outboundHTTPTimeout          = 15 * time.Second
)

// mailer sends rendered emails; *Gmail implements it.
type mailer interface {
	Send(ctx context.Context, email Email) error
}

// warehouse stores raw facts; *Store implements it against BigQuery.
type warehouse interface {
	InsertSubmission(ctx context.Context, row SubmissionRow) error
	RouteFor(ctx context.Context, submissionID string) (Route, bool, error)
	MergeConversion(ctx context.Context, row ConversionRow) (bool, error)
}

// App holds the shared dependencies handed to every handler.
type App struct {
	cfg    Config
	store  warehouse
	maps   *MapsClient
	gmail  mailer
	http   *http.Client
	log    *slog.Logger
	paypal *paypalTokenCache
	certs  *paypalCertCache
	bg     sync.WaitGroup // background writes that must finish before shutdown
}

// loadConfig reads Config from the environment, applying defaults and returning an error naming every missing variable.
func loadConfig(getenv func(string) string) (Config, error) {
	var missing []string
	required := func(key string) string {
		v := getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	optional := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}

	cfg := Config{
		PaypalWebhookID:       required("PAYPAL_WEBHOOK_ID"),
		PaypalCreds:           required("PAYPAL_CREDS"),
		PaypalOAuthURL:        optional("PAYPAL_OAUTH_URL", defaultPaypalOAuthURL),
		PaypalInvoiceDraftURL: optional("PAYPAL_INVOICE_DRAFT_URL", defaultPaypalInvoiceDraftURL),
		BQProject:             required("BQ_PROJECT"),
		BQDataset:             required("BQ_DATASET"),
		GCPCredentialsJSON:    getenv("GCP_SERVICE_ACCOUNT_JSON"),
		GoogleMapsAPIKey:      required("GOOGLE_MAPS_API_KEY"),
		SMTPUser:              required("SMTP_USER"),
		SMTPPassword:          required("SMTP_PASSWORD"),
		CobaltGmail:           required("COBALT_GMAIL"),
		AuthToken:             required("AUTH_TOKEN"),
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

// newApp opens the BigQuery client, maps client, Gmail sender, and HTTP client around the given logger, returning the App and a cleanup func that closes them.
func newApp(ctx context.Context, cfg Config, log *slog.Logger) (*App, func(), error) {
	gmail, err := NewGmail(cfg.SMTPUser, cfg.SMTPPassword)
	if err != nil {
		return nil, nil, err
	}

	bq, err := newBigQueryClient(ctx, cfg.BQProject, cfg.GCPCredentialsJSON)
	if err != nil {
		return nil, nil, err
	}

	client := &http.Client{Timeout: outboundHTTPTimeout}
	app := &App{
		cfg:    cfg,
		store:  NewStore(bq, cfg.BQDataset),
		maps:   NewMapsClient(cfg.GoogleMapsAPIKey, client),
		gmail:  gmail,
		http:   client,
		log:    log,
		paypal: &paypalTokenCache{},
		certs:  newPaypalCertCache(),
	}
	cleanup := func() {
		if err := bq.Close(); err != nil {
			log.Error("closing bigquery client", "error", err)
		}
	}
	return app, cleanup, nil
}

// newBigQueryClient opens a BigQuery client for project with the given service-account JSON, or Application Default Credentials if it is empty.
func newBigQueryClient(ctx context.Context, project, credsJSON string) (*bigquery.Client, error) {
	var opts []option.ClientOption
	if credsJSON != "" {
		opts = append(opts, option.WithAuthCredentialsJSON(option.ServiceAccount, []byte(credsJSON)))
	}
	bq, err := bigquery.NewClient(ctx, project, opts...)
	if err != nil {
		return nil, fmt.Errorf("bigquery client: %w", err)
	}
	return bq, nil
}
