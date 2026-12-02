-- Raw tables written by cmd/web. No foreign keys: conversions.submission_id
-- joins to submissions.submission_id at read time (the invoice's reference).
-- Profit and fuel cost are computed by views, not stored here.

CREATE TABLE IF NOT EXISTS submissions (
  submission_id STRING    NOT NULL, -- UUID, also the PayPal invoice detail.reference
  submitted_at  TIMESTAMP NOT NULL,
  pickup        STRING    NOT NULL,
  dropoff       STRING    NOT NULL,
  pickup_at     TIMESTAMP NOT NULL, -- requested pickup time from the form
  vehicle       STRING    NOT NULL, -- 'suv', 'sprinter', or 'other' (customer asked us to recommend)
  gclid         STRING,
  gbraid        STRING,
  wbraid        STRING,
  first_click   TIMESTAMP
)
PARTITION BY DATE(submitted_at);

-- Written only by MERGE ON event_id, so PayPal retries never duplicate a row.
CREATE TABLE IF NOT EXISTS conversions (
  event_id      STRING    NOT NULL, -- PayPal webhook event ID
  submission_id STRING,             -- null for invoices without a reference
  price         NUMERIC   NOT NULL,
  currency      STRING    NOT NULL,
  phone         STRING,             -- E.164
  converted_at  TIMESTAMP NOT NULL, -- PayPal event create_time
  miles         FLOAT64,
  minutes       FLOAT64
)
PARTITION BY DATE(converted_at);
