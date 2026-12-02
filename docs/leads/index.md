When a customer requests a booking on Cobalt Transportation's website, the
owner gets an email with the booking details and a button that opens a PayPal
invoice already addressed to that customer. The owner used to take about 2
days to respond to a new request. It now takes under an hour.

The backend now prepares the bill before the owner even opens the email. Each
booking is checked, turned into a PayPal invoice draft, and sent to the owner
as a formatted lead email. If PayPal is down, the lead still goes out, just
without the invoice button.

The backend is built with Go's standard library, using `net/http` for the
endpoint and `html/template` for the email, against PayPal's Invoicing REST
API. The booking endpoint validates the form, creates the invoice draft, and
sends the lead email before it responds. The first version was built with
Python, [Starlette](https://starlette.dev/), pydantic, Jinja2 and httpx, and
the decisions below carried over to the rewrite.

## Problems

A new booking reached the owner as a notification, and billing it meant
copying the customer's details into PayPal by hand. Speeding up the response
meant doing that preparation before the owner opened the email.

The form data comes from the public internet. Customers type phone numbers in
any format, the backend has to decide which services and vehicles are valid,
and pickup times may arrive with or without a timezone. Anything that passes
validation ends up in an email, an invoice, and a row in BigQuery.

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
[SMTP case study](/docs/smtp/index.md)). A PayPal outage should cost typing, not
leads.

Validation happens once, at the edge, because everything after it trusts the data, which goes into the email, the invoice, and the row in BigQuery. The backend decides which
vehicles exist, so the vehicle is a fixed choice rather than free text. Phone
numbers are normalized to E.164 instead of rejected when they're in another
format. Rejecting them would push a formatting rule onto customers that the
backend can apply itself. Pickup times are the opposite case. A time without a
timezone is rejected rather than guessed, because a guess can't be checked,
and a wrong one would put an evening trip on the next day.

Each booking's ID is assigned by the server, never by the client. The ID is
what ties a booking to its invoice and, later, to the ad click that brought
the customer in. An ID chosen by the client could repeat or be made up, and either
would attach a payment to the wrong booking. [PayPal invoice
drafts](/docs/leads/invoices.md) follows that ID through PayPal, and [Templated
emails](/docs/leads/emails.md) covers how the lead email is built.

## Trade offs

Every booking now waits on PayPal as well as Gmail. Each PayPal call can take
up to 5 seconds before it gives up, and a token refresh adds a second call.
That is a real cost for the customer. It's worth it because the prepared
invoice is what cut the owner's response from about two days to under an
hour, and normally both calls are a single quick round trip.

The draft is created before anything else can fail, so a failed email leaves
a draft behind, and a customer who resubmits creates another. This isn't a
deliberate trade off. It's a consequence of the order of operations, and
fixing it is on the list in [Lessons and next steps](/docs/lessons.md).

The draft holds a single $0.00 line item named "BOOKING DRAFT". The backend
prepares the invoice but doesn't quote it, because the price depends on
details the owner judges, and that call stays with the owner.

The endpoint checks a shared bearer token. That keeps out traffic that
doesn't come through the website, but anyone who obtains the token can submit
bookings. A public booking form has no user to log in, so real
authentication isn't available here. The token is a speed bump, and it's
treated as one.

## The booking endpoint

`POST /api/bookings` is handled by `handleBooking` in `cmd/web/bookings.go`.
The request needs the header `Authorization: Bearer <AUTH_TOKEN>` and a JSON
body of at most 64 KB.

| Field | Type | Required | Notes |
|---|---|---|---|
| `name` | String | Yes | Can't be blank |
| `datetime` | RFC 3339 datetime | Yes | The pickup time, with seconds and a UTC offset or `Z`, for example `2026-12-05T14:30:00-05:00` |
| `email` | Email address | Yes | A bare address, without a display name |
| `phone` | Phone number | Yes | Normalized to E.164, with US as the default region |
| `pickup` | String | Yes | The address as the customer saw it |
| `pickup_place_id` | String | No | The Google place ID of the address the customer picked |
| `dropoff` | String | Yes | The address as the customer saw it |
| `dropoff_place_id` | String | No | The Google place ID of the address the customer picked |
| `vehicle` | `suv`, `sprinter` or `other` | Yes | `other` means the customer asked the owner to recommend one |
| `notes` | String | No | |
| `first_click` | RFC 3339 datetime | No | The time of the first ad click, in the same format as `datetime`, stored in UTC |
| `gclid`, `gbraid`, `wbraid` | String | No | Ad click IDs |

An optional field that is missing, `null` or blank is stored as null. A field
that isn't a string is invalid. Fields the server doesn't use, such as
`pickup_lat` or the retired `service`, are ignored. The booking's ID is always
a new UUID from the server, and an `id` in the body is ignored.

| Status | Body | When |
|---|---|---|
| 401 | `{}` | The bearer token is missing or wrong |
| 400 | `{"invalid_fields": [...]}`, or `{}` when the body isn't JSON or is too large | The body fails validation |
| 500 | `{}` | The lead email couldn't be sent |
| 200 | Empty | The lead email was sent |

## Order of operations

1. The handler compares the bearer token with `AUTH_TOKEN` in constant time.
2. It decodes the body and checks every field, collecting all the invalid
   ones before it answers.
3. It calls `createInvoiceDraft`, which returns the draft's edit URL, or an
   empty string if PayPal failed.
4. It builds a `BookingLead` from the submission and the URL and calls
   `Gmail.Send`, which opens a new Gmail connection for the email.
5. It responds 200.
6. A background goroutine with a 30 second timeout streams the submission into
   the BigQuery `submissions` table, using the booking's ID as the insert ID.
   A failure there is logged at `ERROR`. On shutdown, the server waits for
   these writes before it exits.

## Tests

The tests are in
[`bookings_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/bookings_test.go)
and
[`app_integration_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/app_integration_test.go).
The `e2e` tests only run with `COBALT_E2E=1`.

| Test | Tier | What it checks |
|---|---|---|
| `TestSubmissionDraftIsCreatedThenEmailIsSent` | `e2e`, real PayPal sandbox with email and BigQuery faked | A form payload sent to the real handler returns 200, sends one lead email with an invoice link, and saves one submission. The invoice fetched from PayPal has the booking's ID as its reference. The draft is deleted afterward, whether or not the assertions passed. |
| `TestBookingSendsEmailAndWritesSubmission` | `e2e`, real BigQuery scratch dataset with PayPal and SMTP faked | A booking writes one row to `submissions` with the form's route, place IDs, pickup time, vehicle, contact details and click IDs. A blank place ID is stored as null. |
| `TestSubmissionValuesAreValidBigQueryTypes` | Unit | The submission row has the column names, types and required columns that the `submissions` table expects. |
| `TestDatetimesWithoutTimezoneAreInvalid` and `TestDatetimesWithTimezoneAreValid` | Unit | Times without a timezone or without seconds are rejected, and times with `Z` or an offset keep their exact moment. |
| `TestFormVehiclesAreValid` and `TestUnknownVehicleIsInvalid` | Unit | `suv`, `sprinter` and `other` are accepted, and any other vehicle is an invalid field. |
| `TestBlankOptionalFieldsAreNil` | Unit | Blank optional fields are stored as null, not as empty strings. |
| `TestPlaceIDsAreStored` and `TestSubmissionRowHasBookerContact` | Unit | The place IDs, email and E.164 phone reach the row, and unused fields such as `pickup_lat` are ignored. |

[PayPal invoice drafts](/docs/leads/invoices.md#tests) covers the token refresh test.
