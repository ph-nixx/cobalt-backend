Each booking request creates a draft invoice in the owner's PayPal account,
already addressed to the customer's email and phone. The lead email links
straight to the draft's edit page, so billing a new customer starts with
setting a price instead of entering data.

Every draft also carries the booking's ID. When the customer pays, PayPal
sends that ID back, and the backend uses it to trace the payment to the
original form submission and the ad click that brought the customer in.

Built with httpx against PayPal's Invoicing REST API, using one OAuth
client-credentials token shared by all requests, and `phonenumbers` to put
phone numbers in the format PayPal expects.

## Problems

PayPal's API needs a bearer token that expires. Fetching one costs a round
trip, and if several bookings arrive while the token is expired, each could
fetch its own.

Creating a draft is a side effect in the middle of a request, and it can't be
undone in bulk: the Invoicing API has no bulk delete. A draft that outlives
its booking stays in the owner's account until someone deletes it.

The draft has to carry something that ties it back to the booking. When the
invoice is paid, PayPal's webhook reports only what's on the invoice: its
amount, its recipient, and its fields. The ad click IDs that make the payment
worth recording are in the backend's database, in the row saved for the
original form submission. Unless the invoice names that row, a paid invoice
can't be matched to the click that brought the customer in.

## Decisions

All requests share one PayPal token, and only one request at a time may
refresh it. The token is valid for many requests, so fetching one per booking
would double every booking's round trips to PayPal for nothing. Sharing it
creates the opposite risk: when it expires, every booking in flight notices
at once and each fetches its own. An `asyncio.Lock` around the check-and-
refresh makes the first one through refresh it, and the rest find a fresh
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
[Lead automation](index.md)). For the same reason the details are
best-effort. A phone number PayPal can't accept is left off the draft rather
than failing it, and a slow PayPal is cut off after 5 seconds rather than
holding up the lead.

## Trade offs

Drafts can be orphaned. The draft is created while the lead email is still
being put together, before the email model is validated and before the email
is sent, so a failure at either step leaves the draft behind. A customer who
resubmits creates another. This one isn't a deliberate trade-off, and cleaning
up currently takes a script that deletes drafts one at a time (see
[Lessons and next steps](../lessons.md)).

The reference can point at a row that doesn't exist. The submission's row is
saved after the form responds, so that a slow database can't hold up a lead.
The cost is that if the write fails, the draft has already gone out with the
submission's ID on it. When that invoice is paid, the lookup finds nothing and
no conversion is recorded. The only trace is the alert sent when the write
failed. Losing ad-tracking data is the cheaper failure, which is why the
database write, unlike the email, happens after the response.

The lock is held during the refresh call itself, so when the token expires,
every booking in flight waits on that one call for up to 5 seconds. That
happens about once per token lifetime, and it's the price of exactly one
refresh. The token and lock are module-level globals, which keeps the code
small but means tests must reset both before each run.

The edit link is built from PayPal's web address for the invoice editor,
`https://www.paypal.com/invoice/s/{id}/edit`. The API's own links point at
API resources, not at the page the owner works in, so there's no documented
alternative. If PayPal changes that address, the button breaks, but the draft
itself is unaffected.

The design is backed by the tests in
[`submission_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/bookings/submission_test.py).
The unit test fakes PayPal with `pytest-httpx`. The end-to-end test creates a
real draft in the PayPal sandbox and reads it back.

- **Only one token refresh happens at a time.**
  `test_paypal_token_is_only_refreshed_once` sets an expired token and starts
  three draft requests at once. The fake token endpoint yields to the event
  loop before replying, so the other requests reach the lock mid-refresh. The
  test asserts the token endpoint was called once and all three drafts
  succeeded.
- **The draft carries the submission's ID.**
  `test_submission_draft_is_created_then_email_is_sent` fetches the created
  invoice from PayPal and asserts its `detail.reference` equals the booking's
  ID. That check found a real bug: the reference was typed as `str`, and in
  Python a string never equals a `UUID`, even when the value is the same.
- **The paid invoice, the conversion row, and the submission share one key.**
  `create_invoice_draft` writes `str(submission.id)` into `detail.reference`.
  The webhook reads it back, looks up `quote_requests` with
  `WHERE id = $1`, and inserts the same value as the conversion's `quote_id`.
- **Test drafts don't pile up.** The end-to-end test deletes its draft in a
  `finally` block, so a failed assertion doesn't leave one behind.
