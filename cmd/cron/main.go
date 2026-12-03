// Command cron scrapes AAA's daily Georgia gas price averages once and stores them in BigQuery.
// It runs as a Cloud Run job triggered by Cloud Scheduler: one fetch, one write, then exit.
package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	sourceURL   = "https://gasprices.aaa.com/?state=GA"
	stateCode   = "GA"
	userAgent   = "cobalt-backend-gas-cron/1.0 (+daily Georgia gas price average; one request per day)"
	httpTimeout = 30 * time.Second
)

// Config holds every setting the job reads from environment variables of the same name.
type Config struct {
	ProjectID string // GCP_PROJECT_ID, required
	Dataset   string // BQ_DATASET, required
	Table     string // BQ_TABLE, required
}

// main sets a JSON slog logger as the default, calls run, and exits 1 if it returns an error.
func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		// Only warnings and errors are logged; a successful run is silent.
		Level: slog.LevelWarn,
		// Cloud Logging reads severity and message, not slog's level and msg, and expects WARNING, not WARN.
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.LevelKey:
				a.Key = "severity"
				if a.Value.Any().(slog.Level) == slog.LevelWarn {
					a.Value = slog.StringValue("WARNING")
				}
			case slog.MessageKey:
				a.Key = "message"
			}
			return a
		},
	}))
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, log, &http.Client{Timeout: httpTimeout}); err != nil {
		log.Error("gas price job failed", "error", err)
		stop()
		os.Exit(1)
	}
}

// run loads config, scrapes the AAA page once, validates it, and inserts the row unless one already exists for that price date and state.
func run(ctx context.Context, log *slog.Logger, client *http.Client) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}

	body, err := fetchPage(ctx, client, sourceURL)
	if err != nil {
		if len(body) > 0 {
			log.Error("unexpected AAA response", "url", sourceURL, "html_snippet", htmlSnippet(body, snippetBytes))
		}
		return err
	}

	prices, err := ParseGasPrices(bytes.NewReader(body))
	if err != nil {
		log.Error("could not parse AAA page", "url", sourceURL, "html_snippet", htmlSnippet(body, snippetBytes))
		return err
	}

	store, err := NewStore(ctx, cfg.ProjectID, cfg.Dataset, cfg.Table)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			log.Error("closing bigquery client", "error", err)
		}
	}()

	if err := store.EnsureTable(ctx); err != nil {
		return err
	}

	inserted, err := store.InsertIfAbsent(ctx, newPriceRow(prices, stateCode, time.Now()))
	if err != nil {
		return err
	}
	if !inserted {
		// Happens on retries and on days AAA hasn't updated its page yet; the run still succeeds.
		log.Warn("run did not insert because row already existed",
			"price_date", prices.PriceDate.String(), "state", stateCode,
			"table", fmt.Sprintf("%s.%s.%s", cfg.ProjectID, cfg.Dataset, cfg.Table))
	}
	return nil
}

// loadConfig reads Config from the environment, returning an error naming every missing variable.
func loadConfig(getenv func(string) string) (Config, error) {
	var missing []string
	required := func(key string) string {
		v := getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}

	cfg := Config{
		ProjectID: required("GCP_PROJECT_ID"),
		Dataset:   required("BQ_DATASET"),
		Table:     required("BQ_TABLE"),
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required environment variables: %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}
