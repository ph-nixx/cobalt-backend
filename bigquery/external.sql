-- Daily state gas price averages scraped from AAA by cmd/cron (BQ_TABLE).
-- Written only by MERGE ON (price_date, state), so retries and re-runs never duplicate a day.
-- cmd/cron also creates this table if it is missing; keep the two schemas in sync.
CREATE TABLE IF NOT EXISTS gas_prices (
    price_date date NOT NULL, -- AAA's "Price as of" date, not the run date
    state STRING NOT NULL, -- 'GA'
    regular FLOAT64 NOT NULL,
    midgrade FLOAT64 NOT NULL,
    premium FLOAT64 NOT NULL,
    diesel FLOAT64 NOT NULL,
    source STRING NOT NULL, -- 'aaa'
    scraped_at timestamp NOT NULL
)
PARTITION BY price_date;
