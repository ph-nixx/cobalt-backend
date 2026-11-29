Each booking request creates a draft invoice in the owner's PayPal account,
already addressed to the customer's email and phone. The lead email links
straight to the draft's edit page, so billing a new customer starts with
setting a price instead of entering data.

Every draft also carries the booking's ID. When the customer pays, PayPal
sends that ID back, and the backend uses it to trace the payment to the
original form submission and the ad click that brought the customer in.

The drafts are built with httpx against PayPal's Invoicing REST API, using one OAuth
client credentials token shared by all requests, and `phonenumbers` to put
phone numbers in the format PayPal expects.

## Problems

PayPal's API needs a bearer token that expires. Fetching one costs a round
trip, and if several bookings arrive while the token is expired, each could
fetch its own.

Creating a draft is a side effect in the middle of a request, and it can't be
undone in bulk, because the Invoicing API has no bulk delete. A draft that outlives
its booking stays in the owner's account until someone deletes it.

The draft has to carry something that ties it back to the booking. When the
invoice is paid, PayPal's webhook reports only what's on the invoice, which is its amount, its recipient, and its fields. The ad click IDs that make the payment
worth recording are in the backend's database, in the row saved for the
original form submission. Unless the invoice names that row, a paid invoice
can't be matched to the click that brought the customer in.

## Decisions

All requests share one PayPal token, and only one request at a time may
refresh it. The token is valid for many requests, so fetching one per booking
would double every booking's round trips to PayPal for nothing. Sharing it
creates the opposite risk. When it expires, every booking in flight notices
at once and each fetches its own. An `asyncio.Lock` around the check and refresh makes the first one through refresh it, and the rest find a fresh
token when they get the lock. The token is treated as expired 10 seconds
early, so it can't run out between the check and the call that uses it.

The draft carries the booking's ID in the invoice's `detail.reference` field.
A booking, its invoice, and its eventual payment interact as follows. When a
form arrives, the server gives the submission a UUID that the client can't
set. That UUID becomes the primary key of the submission's row in
`quote_requests`, next to the ad click IDs (`gclid`, `gbraid`, `wbraid`) and
the time of the first click, and it's written into the draft as its
reference. When the invoice is paid, the webhook brings the reference back,
the backend looks up `quote_requests` by that ID, and it writes a row to
`conversions` whose `quote_id` is the same UUID. The paid invoice, the
conversion row, and the original form submission all share one key.

Matching a payment to its booking by the customer's email would avoid
putting anything on the invoice, but a customer can pay from a PayPal account
under a different address, and one customer can make several bookings. A
UUID the backend assigns names exactly one submission. The webhook reads the
reference as a `UUID`, not a string, because Python never considers a string
equal to a `UUID`, and a mismatch there doesn't fail loudly. The lookup just
finds nothing.

PayPal failures are logged and swallowed, never raised to the booking
handler, because the draft is a convenience and the lead email isn't (see
[Lead automation](/docs/leads/index.md)). For the same reason the details are
best effort. A phone number PayPal can't accept is left off the draft rather
than failing it, and a slow PayPal is cut off after 5 seconds rather than
holding up the lead.

## Trade offs

Drafts can be orphaned. The draft is created while the lead email is still
being put together, before the email model is validated and before the email
is sent, so a failure at either step leaves the draft behind. A customer who
resubmits creates another. This one isn't a deliberate trade off, and cleaning
up currently takes a script that deletes drafts one at a time (see
[Lessons and next steps](/docs/lessons.md)).

The reference can point at a row that doesn't exist. The submission's row is
saved after the form responds, so that a slow database can't hold up a lead.
The cost is that if the write fails, the draft has already gone out with the
submission's ID on it. When that invoice is paid, the lookup finds nothing and
no conversion is recorded. The only trace is the alert sent when the write
failed. Losing ad tracking data is the cheaper failure, which is why the
database write, unlike the email, happens after the response.

The lock is held during the refresh call itself, so when the token expires,
every booking in flight waits on that one call for up to 5 seconds. That
happens about once per token lifetime, and it's the price of exactly one
refresh. The token and lock are module level globals, which keeps the code
small but means tests must reset both before each run.

The edit link is built from PayPal's web address for the invoice editor,
`https://www.paypal.com/invoice/s/{id}/edit`. The API's own links point at
API resources, not at the page the owner works in, so there's no documented
alternative. If PayPal changes that address, the button breaks, but the draft
itself is unaffected.

## Token handling

The token state is kept in module globals in `src/bookings/submission.py`.

| Name | Value | Purpose |
|---|---|---|
| `PAYPAL_TOKEN` | `PaypalToken` | The shared token, with `access_token`, `expires_in`, and `expires_at` |
| `TOKEN_LOCK` | `asyncio.Lock` | Held across the expiry check and the refresh |
| `TOKEN_REFRESH_SKEW` | 10 seconds | Subtracted from the token's lifetime when `expires_at` is set |
| `DRAFT_TIMEOUT` | 5.0 seconds | The timeout on both the token call and the draft call |

A refresh is a `POST` to `PAYPAL_OAUTH_URL` with the header
`Authorization: Basic <PAYPAL_CREDS>` and the form body
`grant_type=client_credentials`.

## The draft request

`create_invoice_draft` sends a `POST` to `PAYPAL_INVOICE_DRAFT_URL` with the
shared bearer token. The default URL is
`https://api-m.paypal.com/v2/invoicing/invoices`.

| Field | Value |
|---|---|
| `detail.currency_code` | `USD` |
| `detail.invoice_date` | Today's date in ISO format |
| `detail.reference` | `str(submission.id)` |
| `primary_recipients[0].billing_info.email_address` | The submission's email |
| `primary_recipients[0].billing_info.phones` | One entry with `country_code`, `national_number`, and `phone_type` set to `MOBILE`, or an empty list when `phonenumbers` can't parse the number |
| `items[0]` | `name` of `BOOKING DRAFT`, `quantity` of `1`, and `unit_amount` of `0.00` USD |

## The edit link

The draft's ID comes from `id` in the response body. Without one, it comes
from the last path segment of `href` in the body or of the `Location`
header. The link is `https://www.paypal.com/invoice/s/{id}/edit`.

`create_invoice_draft` returns `None` when it finds no ID or when either call
fails. Each failure is logged at `ERROR` with `error_type`, and draft
failures also carry `submission_id`.

## The payment webhook

`POST /api/hooks/paypal` is handled by `record_payed_invoice` in
`src/webhooks/paypal.py`. It accepts only `INVOICING.INVOICE.PAID` events
whose signature verifies against PayPal's certificate.

| Step | Result |
|---|---|
| Headers, signature or event body are invalid | 400 |
| The certificate can't be fetched | 200 and an `ERROR` log |
| `detail.reference` is missing | 200 |
| No `quote_requests` row has that ID | 200 |
| The row has no `gclid`, `gbraid`, or `wbraid` | 200 |
| Otherwise | A row is inserted into `conversions`, then 200 |

The insert uses `ON CONFLICT (txn) DO NOTHING`, so a repeated event records
one conversion.

## Shared keys

| Table | Column | Holds |
|---|---|---|
| `quote_requests` | `id` | The submission's UUID, as the primary key |
| `conversions` | `quote_id` | The same UUID |
| `conversions` | `txn` | The PayPal event's ID |

The other `conversions` columns are `gclid`, `gbraid`, `wbraid`,
`email_sha256`, `phone_sha256`, `conversion_value`, `currency`, and
`conversion_time`. `email_sha256` hashes the invoice recipient's email when
the event includes one, and the submission's email otherwise.

## Tests

The tests are in
[`submission_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/bookings/submission_test.py).
The unit test fakes PayPal with `pytest-httpx`. The end to end test creates
a real draft in the PayPal sandbox and reads it back.

| Test | What it checks |
|---|---|
| `test_paypal_token_is_only_refreshed_once` | An expired token is set and three draft requests start at once. The fake token endpoint yields to the event loop before replying, so the other requests reach the lock mid refresh. The token endpoint is called once and all three drafts succeed. |
| `test_submission_draft_is_created_then_email_is_sent` | The created invoice is fetched from PayPal and its `detail.reference` equals the booking's ID. This check found a real bug. The reference was typed as `str`, and in Python a string never equals a `UUID`, even when the value is the same. The draft is deleted in a `finally` block, so a failed assertion doesn't leave one behind. |
