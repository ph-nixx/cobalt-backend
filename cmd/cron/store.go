package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"google.golang.org/api/googleapi"
)

const (
	sourceName      = "aaa"
	datasetLocation = "US" // where EnsureTable creates the dataset if it is missing
)

// insertIfAbsentSQL inserts one row unless a row with the same price_date and state exists; %s is the fully qualified table.
const insertIfAbsentSQL = `MERGE %s AS t
USING (SELECT @price_date AS price_date, @state AS state) AS s
ON t.price_date = s.price_date AND t.state = s.state
WHEN NOT MATCHED THEN
  INSERT (price_date, state, regular, midgrade, premium, diesel, source, scraped_at)
  VALUES (@price_date, @state, @regular, @midgrade, @premium, @diesel, @source, @scraped_at)`

// PriceRow is one row in the gas prices table: a state's daily averages and when they were scraped.
type PriceRow struct {
	PriceDate civil.Date `bigquery:"price_date"`
	State     string     `bigquery:"state"`
	Regular   float64    `bigquery:"regular"`
	MidGrade  float64    `bigquery:"midgrade"`
	Premium   float64    `bigquery:"premium"`
	Diesel    float64    `bigquery:"diesel"`
	Source    string     `bigquery:"source"`
	ScrapedAt time.Time  `bigquery:"scraped_at"`
}

// priceSchema is the table's schema; the table is day-partitioned on price_date.
var priceSchema = bigquery.Schema{
	{Name: "price_date", Type: bigquery.DateFieldType, Required: true},
	{Name: "state", Type: bigquery.StringFieldType, Required: true},
	{Name: "regular", Type: bigquery.FloatFieldType, Required: true},
	{Name: "midgrade", Type: bigquery.FloatFieldType, Required: true},
	{Name: "premium", Type: bigquery.FloatFieldType, Required: true},
	{Name: "diesel", Type: bigquery.FloatFieldType, Required: true},
	{Name: "source", Type: bigquery.StringFieldType, Required: true},
	{Name: "scraped_at", Type: bigquery.TimestampFieldType, Required: true},
}

// Store writes gas price rows to one BigQuery table.
type Store struct {
	bq      *bigquery.Client
	dataset string
	table   string
}

// NewStore opens a BigQuery client for project using Application Default Credentials.
func NewStore(ctx context.Context, project, dataset, table string) (*Store, error) {
	bq, err := bigquery.NewClient(ctx, project)
	if err != nil {
		return nil, fmt.Errorf("bigquery client: %w", err)
	}
	return &Store{bq: bq, dataset: dataset, table: table}, nil
}

// EnsureDataset creates the dataset in datasetLocation if it does not exist, reporting whether it created it.
func (s *Store) EnsureDataset(ctx context.Context) (bool, error) {
	ds := s.bq.Dataset(s.dataset)
	_, err := ds.Metadata(ctx)
	if err == nil {
		return false, nil
	}
	if !hasStatus(err, http.StatusNotFound) {
		return false, fmt.Errorf("bigquery: read dataset %s.%s: %w", s.bq.Project(), s.dataset, err)
	}

	err = ds.Create(ctx, &bigquery.DatasetMetadata{Location: datasetLocation})
	if hasStatus(err, http.StatusConflict) { // 409: another run created it first
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("bigquery: create dataset %s.%s: %w", s.bq.Project(), s.dataset, err)
	}
	return true, nil
}

// EnsureTable creates the dataset if it is missing, then the table with priceSchema, partitioned by price_date, if it does not exist.
func (s *Store) EnsureTable(ctx context.Context) error {
	if _, err := s.EnsureDataset(ctx); err != nil {
		return err
	}

	t := s.bq.Dataset(s.dataset).Table(s.table)
	_, err := t.Metadata(ctx)
	if err == nil {
		return nil
	}
	if !hasStatus(err, http.StatusNotFound) {
		return fmt.Errorf("bigquery: read table %s: %w", s.qualified(), err)
	}

	err = t.Create(ctx, &bigquery.TableMetadata{
		Schema: priceSchema,
		TimePartitioning: &bigquery.TimePartitioning{
			Type:  bigquery.DayPartitioningType,
			Field: "price_date",
		},
	})
	if err != nil && !hasStatus(err, http.StatusConflict) { // 409: another run created it first
		return fmt.Errorf("bigquery: create table %s: %w", s.qualified(), err)
	}
	return nil
}

// InsertIfAbsent atomically inserts row unless one with the same price_date and state exists, reporting whether it inserted.
func (s *Store) InsertIfAbsent(ctx context.Context, row PriceRow) (bool, error) {
	q := s.bq.Query(fmt.Sprintf(insertIfAbsentSQL, s.qualified()))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "price_date", Value: row.PriceDate},
		{Name: "state", Value: row.State},
		{Name: "regular", Value: row.Regular},
		{Name: "midgrade", Value: row.MidGrade},
		{Name: "premium", Value: row.Premium},
		{Name: "diesel", Value: row.Diesel},
		{Name: "source", Value: row.Source},
		{Name: "scraped_at", Value: row.ScrapedAt},
	}

	job, err := q.Run(ctx)
	if err != nil {
		return false, fmt.Errorf("bigquery: merge into %s: %w", s.qualified(), err)
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return false, fmt.Errorf("bigquery: merge into %s: %w", s.qualified(), err)
	}
	if err := status.Err(); err != nil {
		return false, fmt.Errorf("bigquery: merge into %s: %w", s.qualified(), err)
	}

	stats, ok := status.Statistics.Details.(*bigquery.QueryStatistics)
	if !ok {
		return false, fmt.Errorf("bigquery: merge into %s: no query statistics", s.qualified())
	}
	return stats.NumDMLAffectedRows > 0, nil
}

// Close releases the BigQuery client.
func (s *Store) Close() error {
	return s.bq.Close()
}

// qualified returns the table as `project.dataset.table` for use in SQL.
func (s *Store) qualified() string {
	return fmt.Sprintf("`%s.%s.%s`", s.bq.Project(), s.dataset, s.table)
}

// hasStatus reports whether err is a Google API error with the given HTTP status.
func hasStatus(err error, code int) bool {
	var apiErr *googleapi.Error
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// newPriceRow builds the row for prices scraped at scrapedAt for state.
func newPriceRow(p GasPrices, state string, scrapedAt time.Time) PriceRow {
	return PriceRow{
		PriceDate: p.PriceDate,
		State:     state,
		Regular:   p.Regular,
		MidGrade:  p.MidGrade,
		Premium:   p.Premium,
		Diesel:    p.Diesel,
		Source:    sourceName,
		ScrapedAt: scrapedAt.UTC(),
	}
}
