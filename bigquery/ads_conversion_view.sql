CREATE OR REPLACE VIEW `website_conversions.ads_conversion_view` AS
WITH params AS (
  SELECT 18.0 AS suv_mpg,       -- placeholder, set real MPG
         14.0 AS sprinter_mpg   -- placeholder, set real MPG
),
priced AS (
  SELECT c.*, s.gclid, s.gbraid, s.wbraid, s.email AS s_email, s.phone AS s_phone,
         s.vehicle, s.first_click, s.submitted_at,
         g.regular, g.diesel
  FROM `website_conversions.conversions` c
  JOIN `website_conversions.submissions` s USING (submission_id)
  LEFT JOIN `external.gas_prices` g
    ON g.state = 'GA' AND g.price_date <= DATE(s.pickup_at)
  QUALIFY ROW_NUMBER() OVER (PARTITION BY c.event_id ORDER BY g.price_date DESC) = 1
)
SELECT
  event_id,
  gclid, gbraid, wbraid,
  TO_HEX(SHA256(LOWER(TRIM(s_email)))) AS hashed_email,
  TO_HEX(SHA256(s_phone)) AS hashed_phone,
  'Drive Profit' AS conversion_name,
  FORMAT_TIMESTAMP('%Y-%m-%d %H:%M:%S%Ez', converted_at) AS conversion_time,
  ROUND(price - IFNULL(miles, 0) *
    CASE vehicle
      WHEN 'sprinter' THEN diesel / p.sprinter_mpg
      ELSE regular / p.suv_mpg          -- suv and 'other'
    END, 2) AS conversion_value,
  currency
FROM priced CROSS JOIN params p
WHERE converted_at >= COALESCE(first_click, submitted_at)
  AND converted_at < TIMESTAMP_ADD(COALESCE(first_click, submitted_at), INTERVAL 90 DAY)
  AND converted_at >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL 90 DAY);
