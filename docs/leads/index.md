When a customer requests a booking on Cobalt Transportation's website, the
owner gets an email with the booking details and a button that opens a PayPal
invoice already addressed to that customer. The owner used to take about 2
days to respond to a new request. It now takes under an hour.

The backend now prepares the bill before the owner even opens the email. Each
booking is checked, turned into a PayPal invoice draft, and sent to the owner
as a formatted lead email. If PayPal is down, the lead still goes out, just
without the invoice button.

Built with Python, [Starlette](https://starlette.dev/), pydantic, Jinja2, and
httpx against PayPal's Invoicing REST API. The booking endpoint validates the
form, creates the invoice draft, and sends the lead email before it responds.

## Problems

A new booking reached the owner as a notification, and billing it meant
copying the customer's details into PayPal by hand. Speeding up the response
meant doing that preparation before the owner opened the email.

The form data comes from the public internet. Customers type phone numbers in
any format, the backend has to decide which services and vehicles are valid,
and pickup times may arrive with or without a timezone. Anything that passes
validation ends up in an email, an invoice, and a database row.

Creating the invoice puts a second outside service in the booking request.
PayPal adds latency and a new way to fail, and its API needs an OAuth token
that expires, which several bookings arriving together could all try to
refresh. The invoice also has to be traceable later. When it's paid, the
backend has to find the booking, and the ad click, that it came from.

## Decisions

The draft is created during the request, before the email goes out, so the
email can link straight to it. An earlier design linked instead to a backend
URL, `/api/bookings/{id}/invoice`, which would create the draft when the
owner clicked. That would keep PayPal out of the booking request, but it adds
a second endpoint that has to be protected, and it moves the wait to the
moment the owner is ready to bill. Creating the draft up front means the
owner's click lands directly in PayPal.

The invoice draft is optional and the email isn't, because they fail
differently. If the draft fails, the owner retypes a few fields, so the
backend logs the error and sends the email with the booking's reference ID in
place of the invoice button. If the email fails, the owner never hears about
the customer at all, so the customer gets an error instead (see the
[SMTP case study](../smtp/index.md)). A PayPal outage should cost typing, not
leads.

Validation happens once, at the edge, because everything after it trusts the
data: the email, the invoice, and the database row. The backend decides which
services and vehicles exist, so those are fixed choices rather than free
text. Phone numbers are normalized to E.164 instead of rejected when they're
in another format. Rejecting them would push a formatting rule onto customers
that the backend can apply itself.

Each booking's ID is assigned by the server, never by the client. The ID is
what ties a booking to its invoice and, later, to the ad click that brought
the customer in. A client-chosen ID could repeat or be made up, and either
would attach a payment to the wrong booking. [PayPal invoice
drafts](invoices.md) follows that ID through PayPal, and [Templated
emails](emails.md) covers how the lead email is built.

## Trade offs

Every booking now waits on PayPal as well as Gmail. Each PayPal call can take
up to 5 seconds before it gives up, and a token refresh adds a second call.
That is a real cost for the customer. It's worth it because the prepared
invoice is what cut the owner's response from about two days to under an
hour, and normally both calls are a single quick round trip.

The draft is created before anything else can fail, so a failed email leaves
a draft behind, and a customer who resubmits creates another. This isn't a
deliberate trade-off. It's a consequence of the order of operations, and
fixing it is on the list in [Lessons and next steps](../lessons.md).

The draft holds a single $0.00 line item named "BOOKING DRAFT". The backend
prepares the invoice but doesn't quote it, because the price depends on
details the owner judges, and that call stays with the owner.

The endpoint checks a shared bearer token. That keeps out traffic that
doesn't come through the website, but anyone who obtains the token can submit
bookings. A public booking form has no user to log in, so real
authentication isn't available here. The token is a speed bump, and it's
treated as one.

The design is backed by the tests in
[`submission_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/bookings/submission_test.py).
Unit tests fake PayPal entirely with `pytest-httpx`. An opt-in end-to-end tier,
run with `pytest -m e2e`, calls the real PayPal sandbox and fakes only the
database and Gmail.

- **Bookings that arrive together share one token refresh.**
  `test_paypal_token_is_only_refreshed_once` starts three draft requests at
  once against an expired token and asserts PayPal's token endpoint was called
  exactly once.
- **A real form submission produces a real draft tied to the booking.**
  `test_submission_draft_is_created_then_email_is_sent` posts a raw form
  payload to the real handler. It checks for a 200, a lead email with an
  invoice link, and one database write, then fetches the invoice from PayPal
  and asserts its reference matches the booking's ID. The draft is deleted
  afterward, whether or not the assertions passed.
- **The saved booking matches the production schema.**
  `test_submission_values_are_valid_pg_types` inserts a booking, including a
  first-click timestamp, into a production-shaped table on a throwaway local
  Postgres, through the same asyncpg encoding production uses.
