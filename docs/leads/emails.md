The owner's lead email arrives as a formatted card with the customer's name,
contact details, route, vehicle, and pickup time, and a button that opens the
invoice draft. The first version also sent the backend's error alerts this
way. The Go rewrite dropped those, and errors now go to the server's log.

Every email is a typed struct tied to one HTML template. Code that sends an
email fills in the fields its template needs and makes one call. Choosing the
template, rendering it, building the message headers, and sending all happen
behind that call.

The emails are built with Go's [html/template](https://pkg.go.dev/html/template)
for the HTML, and the standard library's `mime` and `mime/quotedprintable`
packages for the message that goes to Gmail. The first version used pydantic
models, Jinja2 and Python's `email.message`.

## Problems

The first version rendered a template and handed the raw HTML to `smtplib`.
That isn't a valid email, because it had no `From`, `To`, `Subject`, or
`Content-Type` headers.

Customer input goes into both the body and the headers. A name or a note can
contain HTML, and a value with a line break in it can add headers of its own
to the message.

In the first version, each email also crossed a thread boundary. The request
handler built it and the send thread rendered it later, so nothing could be
allowed to change it in between. And the template's data shouldn't include
everything on the email. In the first pass, the sender and recipient addresses
leaked into it.

## Decisions

Each kind of email is its own type, rather than one generic email that takes a
template name and a map of values. The generic version is what the first pass
did, and its weakness is timing. A missing or misspelled field only shows up
when the template renders, after the request has moved on. In Python, a typed
model failed when it was built, in the request handler. The Go version moves
part of that check to the compiler. A misspelled field in the handler doesn't
compile. A field the handler forgets is left empty instead of failing, because
Go structs have no required fields, so the type catches typos but not
omissions. The shared parts, sender, recipient and subject, live once in an
embedded `Envelope`, and every email implements one small `Email` interface.

The email is still where untrusted input meets the message, so it carries the
safety rules. `html/template` escapes every value for the place it appears in
the HTML, and header values have line breaks replaced, so a customer's name or
note can't add markup or extra headers. The subject is also encoded, so text
outside ASCII survives the trip. The first version froze each email, because
the send thread rendered it after the handler built it. The Go server renders
and sends the email in the request's own goroutine, so there's nothing left to
freeze. One rule got weaker in the rewrite. Python kept the sender, recipient
and subject out of the template's data. In Go the template receives the whole
struct, `Envelope` included, so keeping the addresses out of the body is a
convention the template follows, not a rule the code enforces.

Rendering and sending are still separate jobs. `renderMessage` turns an email
into the bytes of a message, and `Gmail.Send` is the only code that talks to
SMTP. Go's standard library has no high level builder for a MIME message, so
`renderMessage` writes the headers itself and encodes the body as quoted
printable. That keeps the whole message format in one short function.

`BookingLead` lists its rows through a `Fields` method that returns a label and
a value for each one, in display order. The template loops over them instead
of repeating the same markup for every field, so adding a field to the email
is one line in `Fields`.

Where the subject line lives is still undecided, and each option has a reason
behind it. A field on `Envelope`, which is what exists today, suits subjects
built from data. A fixed default for each email type keeps every lead email
consistent. A `{{define "subject"}}` block in the template keeps the wording
next to the rest of the email's text. None of them is chosen yet.

## Trade offs

Leaving the subject undecided has a visible cost. Lead emails currently go out
with an empty subject, because the booking handler never sets one. It's on
the list (see [Lessons and next steps](/docs/lessons.md)).

The body is HTML only, with no plain text version. A multipart message would
read better in plain text clients, but every template would need a second,
text only copy kept in sync. With the owner as the only recipient, that upkeep
isn't worth it yet.

The templates are parsed once when the server starts, so a template with a
syntax error stops the server from starting at all. The template's name is
only looked up when an email is sent, though. A typo in a new email type's
`templateName` fails at send time, comes back as `ErrEmailNotSent`, and the
customer sees an error. A startup check over every email type would catch it
earlier. It's cheap and simply not built yet.

The pickup time is shown in the timezone the form sent it in. If the form
sends UTC, the owner reads UTC. The server doesn't convert it, because it
doesn't assume a timezone anywhere (see [Lead automation](/docs/leads/index.md)).

## Email types

The types are in `cmd/web/emails.go`. Every email embeds `Envelope` for its
headers and implements `Email`, which has two methods, `envelope` and
`templateName`.

| Field on `Envelope` | Type | Header |
|---|---|---|
| `Sender` | `string` | `From` |
| `Recipient` | `string` | `To` |
| `Subject` | `string` | `Subject` |

| Field on `BookingLead` | Type | Notes |
|---|---|---|
| `ID` | `uuid.UUID` | Shown in place of the button when there is no invoice link |
| `Datetime` | `time.Time` | Shown by `englishDate`, for example `December 5, 2026 at 2:30 PM` |
| `Name` | `string` | |
| `Email` | `string` | |
| `Phone` | `string` | E.164 |
| `Pickup` | `string` | |
| `Dropoff` | `string` | |
| `Vehicle` | `string` | |
| `InvoiceURL` | `string` | Empty when the draft couldn't be created |
| `Notes` | `string` | Empty when the form had none |

`Fields` returns the rows `Name`, `Email`, `Phone`, `Pickup`, `Drop-off`,
`Vehicle` and `Pickup time`, in that order.

## Templates

The templates are in `views/`, and `views/views.go` embeds every `.html` file
into the binary with `//go:embed *.html`. `parseTemplates` parses them all
when the server starts.

| Template | Type | Contents, top to bottom |
|---|---|---|
| `booking_lead.html` | `BookingLead` | A button linking to `InvoiceURL`, or a Reference row with the booking's `ID` when there is none. Then one row for each entry from `Fields`, then `Notes` when set. |

## The rendered message

`renderMessage(t, email)` returns the raw message as bytes. It sets these
headers, in this order.

- `From` set to `Sender`
- `To` set to `Recipient`
- `Subject` set to `Subject`, encoded as UTF-8 with Q encoding
- `Date` set to the time of rendering
- `MIME-Version: 1.0`
- `Content-Type: text/html; charset="utf-8"`
- `Content-Transfer-Encoding: quoted-printable`

The body is the template's output, encoded as quoted printable.
`sanitizeHeader` replaces `\r\n`, `\r`, and `\n` with a space in `From`, `To`
and `Subject`.

## Who sends each email

`BookingLead` is the only email. `handleBooking` in `cmd/web/bookings.go`
builds it with `SMTP_USER` as the sender, `COBALT_GMAIL` as the recipient and
an empty subject. The first version's `LogAlert` email is gone. Errors are now
written as JSON lines to the server's standard output, which `fly logs` shows.

## Tests

Because rendering is a function from an email and a parsed template to bytes,
it's tested with an in memory template and no network.

| Test | File | What it checks |
|---|---|---|
| `TestMockEmailRenderProducesExpectedMessage` | [`emails_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/emails_test.go) | The message has the expected `From`, `To`, and `Subject` headers and a `text/html` content type. The decoded body is exactly `<p>Hello, World!</p>`, and the sender's address appears nowhere in it. |
| `TestBadRequestDoesNotEffectPreceding` and `TestNonlistedExceptionDoesNotPanic` | [`gmail_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/gmail_test.go) | Send a stub email with an empty template through a fake SMTP transport, so a template change can't break them. A failed send comes back as `ErrEmailNotSent` and doesn't affect the next one. |
| `TestHTMLRendersProperlyInGmail` | [`gmail_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/gmail_test.go) | Runs only with `COBALT_E2E=1`. Sends a real email through Gmail to `SMTP_USER` with a UUID as its subject and body, so the rendering can be checked by eye. |
| `TestBookingSendsEmailAndWritesSubmission` | [`app_integration_test.go`](https://github.com/ph-nixx/cobalt-backend/blob/main/cmd/web/app_integration_test.go) | Runs only with `COBALT_E2E=1`. The real `booking_lead.html` is rendered for a real booking and captured instead of sent. The email goes to the leads address, and its body has the draft link, the pickup and the drop off. |
