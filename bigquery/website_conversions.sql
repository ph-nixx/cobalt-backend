-- Raw tables written by cmd/web and cmd/cron. No foreign keys: conversions.submission_id
-- joins to submissions.submission_id at read time (the invoice's reference).
-- Profit and fuel cost are computed by views, not stored here.
CREATE TABLE IF NOT EXISTS submissions (
    submission_id STRING NOT NULL, -- UUID, also the PayPal invoice detail.reference
    submitted_at timestamp NOT NULL,
    pickup STRING NOT NULL,
    dropoff STRING NOT NULL,
    pickup_at timestamp NOT NULL, -- requested pickup time from the form
    vehicle STRING NOT NULL, -- 'suv', 'sprinter', or 'other' (customer asked us to recommend)
    gclid STRING,
    gbraid STRING,
    wbraid STRING,
    first_click timestamp,
    -- Google place IDs from the form's autocomplete; null when the address was typed.
    -- The webhook routes by place ID and falls back to pickup/dropoff text.
    pickup_place_id STRING,
    dropoff_place_id STRING,
    -- The booker's contact details from the form, for Google Ads matching and follow-up.
    -- Always set by the server; nullable only because they were added to the live table after rows existed.
    email STRING,
    phone STRING -- E.164
)
PARTITION BY DATE (submitted_at);

-- Written only by MERGE ON event_id, so PayPal retries never duplicate a row.
CREATE TABLE IF NOT EXISTS conversions (
    event_id STRING NOT NULL, -- PayPal webhook event ID
    submission_id STRING, -- null for invoices without a reference
    price numeric NOT NULL,
    currency STRING NOT NULL,
    phone STRING, -- billing phone from the invoice, E.164; may be a company's, not the booker's
    converted_at timestamp NOT NULL, -- PayPal event create_time
    miles FLOAT64,
    minutes FLOAT64,
    email STRING -- billing email from the invoice; may differ from submissions.email
)
PARTITION BY DATE (converted_at);

