package main

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/iterator"
)

const (
	submissionsTable = "submissions"
	conversionsTable = "conversions"
)

// mergeConversionSQL inserts a conversion only if no row with the same event_id exists; %s is the fully qualified table.
const mergeConversionSQL = `MERGE %s AS t
USING (SELECT @event_id AS event_id) AS s
ON t.event_id = s.event_id
WHEN NOT MATCHED THEN
  INSERT (event_id, submission_id, price, currency, phone, converted_at, miles, minutes)
  VALUES (@event_id, @submission_id, @price, @currency, @phone, @converted_at, @miles, @minutes)`

// routeForSQL reads one submission's pickup and drop-off; %s is the fully qualified table.
const routeForSQL = `SELECT pickup, dropoff FROM %s WHERE submission_id = @submission_id LIMIT 1`

type Store struct {
	bq      *bigquery.Client
	dataset string
}

// SubmissionRow is one row in the submissions table: the click IDs, route, pickup time and vehicle captured when the form is submitted.
type SubmissionRow struct {
	SubmissionID string                 `bigquery:"submission_id"`
	SubmittedAt  time.Time              `bigquery:"submitted_at"`
	Pickup       string                 `bigquery:"pickup"`
	Dropoff      string                 `bigquery:"dropoff"`
	PickupAt     time.Time              `bigquery:"pickup_at"` // requested pickup time from the form, UTC
	Vehicle      string                 `bigquery:"vehicle"`   // "suv", "sprinter", or "other" (customer asked us to recommend)
	GCLID        bigquery.NullString    `bigquery:"gclid"`
	GBRAID       bigquery.NullString    `bigquery:"gbraid"`
	WBRAID       bigquery.NullString    `bigquery:"wbraid"`
	FirstClick   bigquery.NullTimestamp `bigquery:"first_click"`
}

// ConversionRow is one row in the conversions table: a paid PayPal invoice and the driving distance and time for its trip. event_id is unique.
type ConversionRow struct {
	EventID      string               `bigquery:"event_id"`      // PayPal webhook event ID, the dedupe key
	SubmissionID bigquery.NullString  `bigquery:"submission_id"` // invoice detail.reference; null if the invoice has none
	Price        *big.Rat             `bigquery:"price"`         // NUMERIC
	Currency     string               `bigquery:"currency"`
	Phone        bigquery.NullString  `bigquery:"phone"` // E.164, from the invoice's billing info
	ConvertedAt  time.Time            `bigquery:"converted_at"`
	Miles        bigquery.NullFloat64 `bigquery:"miles"`   // null if the route was unknown or the maps call failed
	Minutes      bigquery.NullFloat64 `bigquery:"minutes"` // same as Miles
}

// Route is the pickup and drop-off saved for a submission.
type Route struct {
	Pickup  string
	Dropoff string
}

// NewStore returns a Store that writes to dataset through bq.
func NewStore(bq *bigquery.Client, dataset string) *Store {
	return &Store{bq: bq, dataset: dataset}
}

// table returns the backtick-quoted, fully qualified name of a table in the store's dataset.
func (s *Store) table(name string) string {
	return fmt.Sprintf("`%s.%s.%s`", s.bq.Project(), s.dataset, name)
}

// InsertSubmission streams row into the submissions table, using the submission ID as the insert ID.
func (s *Store) InsertSubmission(ctx context.Context, row SubmissionRow) error {
	ins := s.bq.Dataset(s.dataset).Table(submissionsTable).Inserter()
	return ins.Put(ctx, &bigquery.StructSaver{Struct: row, InsertID: row.SubmissionID})
}

// RouteFor returns the pickup and drop-off for submissionID, with ok=false if there is no such submission.
func (s *Store) RouteFor(ctx context.Context, submissionID string) (route Route, ok bool, err error) {
	q := s.bq.Query(fmt.Sprintf(routeForSQL, s.table(submissionsTable)))
	q.Parameters = []bigquery.QueryParameter{{Name: "submission_id", Value: submissionID}}

	it, err := q.Read(ctx)
	if err != nil {
		return Route{}, false, err
	}
	var r struct {
		Pickup  string `bigquery:"pickup"`
		Dropoff string `bigquery:"dropoff"`
	}
	switch err := it.Next(&r); {
	case errors.Is(err, iterator.Done):
		return Route{}, false, nil
	case err != nil:
		return Route{}, false, err
	}
	return Route{Pickup: r.Pickup, Dropoff: r.Dropoff}, true, nil
}

// MergeConversion inserts row with a DML MERGE on event_id, so a repeated PayPal delivery is a no-op; inserted reports whether a new row was written.
func (s *Store) MergeConversion(ctx context.Context, row ConversionRow) (inserted bool, err error) {
	q := s.bq.Query(fmt.Sprintf(mergeConversionSQL, s.table(conversionsTable)))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "event_id", Value: row.EventID},
		{Name: "submission_id", Value: row.SubmissionID},
		{Name: "price", Value: row.Price},
		{Name: "currency", Value: row.Currency},
		{Name: "phone", Value: row.Phone},
		{Name: "converted_at", Value: row.ConvertedAt},
		{Name: "miles", Value: row.Miles},
		{Name: "minutes", Value: row.Minutes},
	}

	job, err := q.Run(ctx)
	if err != nil {
		return false, err
	}
	status, err := job.Wait(ctx)
	if err != nil {
		return false, err
	}
	if err := status.Err(); err != nil {
		return false, err
	}
	stats, ok := status.Statistics.Details.(*bigquery.QueryStatistics)
	if !ok {
		return false, errors.New("merge job returned no query statistics")
	}
	return stats.NumDMLAffectedRows > 0, nil
}
