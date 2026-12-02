Each booking request creates a draft invoice in the owner's PayPal account,
already addressed to the customer's email and phone. The lead email links
straight to the draft's edit page, so billing a new customer starts with
setting a price instead of entering data.

Every draft also carries the booking's ID. When the customer pays, PayPal
sends that ID back, and the backend records the payment in BigQuery next to
the original form submission and the ad click that brought the customer in.

The drafts are built with Go's `net/http` against PayPal's Invoicing REST API,
using one OAuth client credentials token shared by all requests, and
[phonenumbers](https://github.com/nyaruka/phonenumbers) to put phone numbers in
the format PayPal expects. The first version used httpx and Python's
`phonenumbers`.

## Problems

PayPal's API needs a bearer token that expires. Fetching one costs a round
trip, and if several bookings arrive while the token is expired, each could
fetch its own.

Creating a draft is a side effect in the middle of a request, and it can't be
undone in bulk, because the Invoicing API has no bulk delete. A draft that outlives
its booking stays in the owner's account until someone deletes it.

The draft has to carry something that ties it back to the booking. When the
invoice is paid, PayPal's webhook reports only what's on the invoice, which is its amount, its recipient, and its fields. The ad click IDs that make the payment
worth recording are in BigQuery, in the row saved for the original form
submission. Unless the invoice names that row, a paid invoice can't be matched
to the click that brought the customer in.

"Paid" isn't one thing either. PayPal sends the same event when a customer pays
through PayPal, when the owner records a cash or check payment by hand, and
when only part of the invoice has been paid.

## Decisions

All requests share one PayPal token, and only one request at a time may
refresh it. The token is valid for many requests, so fetching one per booking
would double every booking's round trips to PayPal for nothing. Sharing it
creates the opposite risk. When it expires, every booking in flight notices
at once and each fetches its own. A mutex around the check and refresh makes
the first one through refresh it, and the rest find a fresh token when they get
the lock. The token is treated as expired 10 seconds early, so it can't run out
between the check and the call that uses it.

The draft carries the booking's ID in the invoice's `detail.reference` field.
When a form arrives, the server gives the submission a UUID that the client
can't set. That UUID is the `submission_id` of the submission's row in the
BigQuery `submissions` table, next to the ad click IDs and the route, and it's
written into the draft as its reference. When the invoice is paid, the webhook
brings the reference back, and the backend writes a row to `conversions` with
the same `submission_id`. The two tables have no foreign key. They're joined on
`submission_id` when they're read, so the server only stores what happened, and
the views that read the tables decide what it means.

Matching a payment to its booking by the customer's email would avoid
putting anything on the invoice, but a customer can pay from a PayPal account
under a different address, and one customer can make several bookings. A
UUID the backend assigns names exactly one submission. The first version had to
read the reference as a `UUID` rather than a string, because Python never
considers a string equal to a `UUID`, and the mismatch didn't fail loudly. The
lookup just found nothing. The Go server parses the reference with `uuid.Parse`
and stores it in its standard form, so a reference that isn't a UUID counts as
no reference at all.

The webhook records every paid invoice, whether or not it can be linked to a
booking or a click. The first version dropped a payment with no reference, no
matching booking, or no click ID. The Go server records it anyway, with a null
`submission_id` when there's no reference, and leaves the question of what
counts as an ad conversion to the views. A dropped payment can't be counted
later, but a recorded one can always be filtered out. For the same reason the
server stores the billing email and phone as they are, and any hashing that
Google Ads needs happens in a view.

For each payment, the webhook looks up the booking's pickup and drop off and
asks the Google Routes API for the driving miles and minutes. It routes by the
Google place ID when the form sent one, because that pins the exact arrival
point, and falls back to the address text when there's no place ID or Routes
rejects it. A failed lookup leaves miles and minutes empty rather than failing
the payment.

PayPal can deliver the same event more than once, so the row is written with a
`MERGE` on the event's ID, which inserts it only when no row has that ID yet. A
repeated delivery answers 200 and changes nothing. `PAID` and `MARKED_AS_PAID`
both count as paid, because a cash payment the owner records is as real as one
made through PayPal. Any other status, such as a partial payment, is answered
with 200 and not recorded, so PayPal stops retrying it, and the event for the
final payment records the conversion.

When the webhook can't fetch PayPal's signing certificate, it answers 500 so
PayPal tries again later. The first version answered 200 and lost the event.
Certificates are cached by URL until they expire, so a rotated certificate is
fetched when PayPal starts using it.

PayPal failures while creating a draft are logged and swallowed, never returned
to the booking handler, because the draft is a convenience and the lead email
isn't (see [Lead automation](/docs/leads/index.md)). For the same reason the
details are best effort. A phone number PayPal can't accept is left off the
draft rather than failing it, and a slow PayPal is cut off after 5 seconds
rather than holding up the lead.

## Trade offs

Drafts can be orphaned. The draft is created before the lead email is sent, so
a failed send leaves the draft behind. A customer who resubmits creates
another. This one isn't a deliberate trade off, and cleaning up currently
takes deleting drafts one at a time (see
[Lessons and next steps](/docs/lessons.md)).

The reference can point at a row that doesn't exist. The submission's row is
saved after the form responds, so that a slow BigQuery can't hold up a lead.
The cost is that if the write fails, the draft has already gone out with the
submission's ID on it. When that invoice is paid, the conversion is still
recorded, but it joins to nothing and has no miles or minutes. The only trace
is the error logged when the write failed. Losing ad tracking data is the
cheaper failure, which is why the write, unlike the email, happens after the
response.

The lock is held during the refresh call itself, so when the token expires,
every booking in flight waits on that one call for up to 5 seconds. That
happens about once per token lifetime, and it's the price of exactly one
refresh. The token lives on the app rather than in package globals, so each
test builds its own and nothing has to be reset between them.

Storing the billing email and phone unhashed means contact details sit in the
dataset, so who can read it matters. The server stores raw facts only, and a
hash is a derived value like profit, so it belongs in the views with the other
derived values.

The edit link is built from PayPal's web address for the invoice editor,
`https://www.paypal.com/invoice/s/{id}/edit`. The API's own links point at
API resources, not at the page the owner works in, so there's no documented
alternative. If PayPal changes that address, the button breaks, but the draft
itself is unaffected.

## Token handling

The token is cached in a `paypalTokenCache` on the app, in
`cmd/web/bookings.go`.

| Name | Value | Purpose |
|---|---|---|
| `paypalTokenCache.mu` | `sync.Mutex` | Held across the expiry check and the refresh |
| `paypalTokenCache.accessToken` | `string` | The shared token |
| `paypalTokenCache.expiresAt` | `time.Time` | When the token is treated as expired |
| `tokenRefreshSkew` | 10 seconds | Subtracted from the token's lifetime when `expiresAt` is set |
| `draftTimeout` | 5 seconds | The timeout on both the token call and the draft call |

A refresh is a `POST` to `PAYPAL_OAUTH_URL` with the header
`Authorization: Basic <PAYPAL_CREDS>` and the form body
`grant_type=client_credentials`.

## The draft request

`createInvoiceDraft` sends a `POST` to `PAYPAL_INVOICE_DRAFT_URL` with the
shared bearer token. The default URL is
`https://api-m.paypal.com/v2/invoicing/invoices`. The body sets these fields.

- `detail.currency_code` is `USD`.
- `detail.invoice_date` is today's date.
- `detail.reference` is the booking's ID.
- `primary_recipients[0].billing_info.email_address` is the submission's email.
- `primary_recipients[0].billing_info.phones` holds one entry with
  `country_code`, `national_number`, and `phone_type` set to `MOBILE`, or is
  empty when the number can't be parsed.
- `items[0]` has the `name` `BOOKING DRAFT`, a `quantity` of `1`, and a
  `unit_amount` of `0.00` USD.

## The edit link

The draft's ID comes from `id` in the response body. Without one, it comes
from the last path segment of `href` in the body or of the `Location`
header. The link is `https://www.paypal.com/invoice/s/{id}/edit`.

`createInvoiceDraft` returns an empty string when it finds no ID or when either
call fails. Each failure is logged at `ERROR`, and draft failures also carry
`submission_id`.

## The payment webhook

`POST /api/hooks/paypal` is handled by `handlePaypalWebhook` in
`cmd/web/paypal_webhook.go`. The body can be up to 1 MB.

The request must carry the headers `paypal-transmission-id`,
`paypal-transmission-time`, `paypal-cert-url` and `paypal-transmission-sig`.
The certificate URL must use `https` and one of the hosts `api.paypal.com`,
`api-m.paypal.com`, `api.sandbox.paypal.com` or `api-m.sandbox.paypal.com`. The
signature is RSA with SHA256 over
`<transmission id>|<transmission time>|<PAYPAL_WEBHOOK_ID>|<CRC32 of the body>`.

The event must have the `event_type` `INVOICING.INVOICE.PAID` and the
`resource_type` `invoices`, and the invoice is wrapped in `resource.invoice`.
It needs an ID, a status, an invoice number, a currency, and an amount that
parses as a decimal.

| Condition | Status | Result |
|---|---|---|
| A header is missing or the certificate URL isn't trusted | 400 | Nothing recorded |
| The certificate can't be fetched | 500 | Nothing recorded, and PayPal retries |
| The signature doesn't verify | 400 | Nothing recorded |
| The body isn't a valid paid invoice event | 400 | Nothing recorded |
| The invoice status isn't `PAID` or `MARKED_AS_PAID` | 200 | Nothing recorded |
| Writing the row fails | 500 | PayPal retries |
| Otherwise | 200 | One row merged into `conversions` per event ID |

## Tables

The tables are defined in `bigquery/tables.sql`. These columns link them.

| Table | Column | Holds |
|---|---|---|
| `submissions` | `submission_id` | The booking's UUID, which is also the invoice's reference |
| `conversions` | `submission_id` | The same UUID, or null when the invoice has no reference |
| `conversions` | `event_id` | The PayPal event's ID, unique in the table |

The webhook fills the other `conversions` columns from the event and the route.

| Column | Type | Holds |
|---|---|---|
| `price` | `NUMERIC` | The invoice's total amount |
| `currency` | `STRING` | The invoice's currency code |
| `phone` | `STRING` | The first valid billing phone, in E.164, or null |
| `email` | `STRING` | The first billing email, or null |
| `converted_at` | `TIMESTAMP` | The event's `create_time` |
| `miles` | `FLOAT64` | The driving distance of the booking's route, or null |
| `minutes` | `FLOAT64` | The driving time of the booking's route, or null |

## Tests

The tests are in
[`bookings_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/bookings_test.go),
[`paypal_webhook_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/paypal_webhook_test.go),
[`maps_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/maps_test.go),
[`app_integration_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/app_integration_test.go)
and
[`paypal_sandbox_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/paypal_sandbox_test.go).

The sandbox test found a bug that every other test missed. The webhook's test
payloads were carried over from the first version, and they were wrong in three
places. PayPal sends `resource_type` as `invoices`, wraps the invoice in
`resource.invoice`, and marks a recorded payment `MARKED_AS_PAID`. The server
was written against the payloads, so it passed its own tests and rejected every
real webhook. The event the sandbox sent is now a test fixture of its own.

| Test | Tier | What it checks |
|---|---|---|
| `TestPaypalTokenIsOnlyRefreshedOnce` | Unit | An expired token and three draft requests at once. The fake token endpoint is slow, so the other requests reach the lock during the refresh. The token endpoint is called once and all three drafts succeed. |
| `TestValidPayloadIsAccepted` | Unit | A payload signed with a test certificate verifies, and the certificate is fetched once. |
| `TestMissingHeadersReturn4xx` and `TestMalformedJSONSchemaReturns4xx` | Unit | A missing header and an amount that isn't a number are both rejected with 400. |
| `TestRealSandboxEventBuildsConversion` | Unit | The event PayPal's sandbox really sent validates and maps to the right event ID, submission ID, price, billing contact and time. |
| `TestPartiallyPaidInvoiceIsAcknowledgedNotRecorded` | Unit | A partial payment is answered with 200 and nothing is recorded. |
| `TestConversionRoutesByPlaceID` and `TestConversionFallsBackToAddressWhenPlaceIDFails` | Unit | The route is requested by place ID, and when Routes rejects a place ID, it's requested again by address and still gets miles and minutes. |
| `TestDriveSendsPlaceIDOrAddress` | Unit | Each end of the route is sent to Routes as its place ID when it has one, and as its address text otherwise, never both. The response's distance and duration come back as miles and minutes. |
| `TestConversionWithoutPlaceIDsDoesNotRetry` | Unit | When a booking has no place IDs and the one Routes call by address fails, the call isn't retried, and the conversion's miles and minutes are null. |
| `TestConversionHasBillingContact` | Unit | The conversion takes the first billing email and phone from the invoice, and stores null when the invoice has none. |
| `TestPaidInvoiceWebhookWritesConversion` | `e2e`, real BigQuery and Routes API | A signed webhook writes one `conversions` row with the right values, falls back to the address when the place ID is invalid, and a second delivery of the same event adds no row. |
| `TestPaypalSandboxPaidInvoiceWritesConversion` | `e2e`, real PayPal sandbox, BigQuery and Routes API | A booking creates a real sandbox draft, the test pays it, and PayPal pushes a signed webhook through a temporary Cloudflare tunnel. The `conversions` row has the price, billing contact, payment time, and the route's miles and minutes. It runs only with `COBALT_PAYPAL_E2E=1`. |
