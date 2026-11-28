The owner's lead email arrives as a formatted card with the customer's name,
contact details, service, vehicle, and pickup time, and a button that opens
the invoice draft. The backend's own error alerts are built the same way.

Every email is a typed model tied to one HTML template. Code that sends an
email fills in the fields its template needs and makes one call. Choosing the
template, rendering it, building the message headers, and sending all happen
behind that call.

Built with pydantic for the email models, [Jinja2](https://jinja.palletsprojects.com/)
for the HTML templates, and the standard library's `email.message` for the
MIME message that goes to Gmail.

## Problems

The first version rendered a template and handed the raw HTML to `smtplib`.
That isn't a valid email: it had no `From`, `To`, `Subject`, or
`Content-Type` headers.

Customer input goes into both the body and the headers. A name or a note can
contain HTML, and a value with a line break in it can add headers of its own
to the message.

Each email crosses a thread boundary. The request handler builds it and the
send thread renders it later, so nothing may change it in between. And the
template context shouldn't include everything on the model: in the first
pass, the sender and recipient addresses leaked into it.

## Decisions

Each kind of email is its own typed model, rather than one generic email that
takes a template name and a dictionary. The generic version is what the
first pass did, and its weakness is timing: a missing or misspelled field
only shows up when the template renders, on the send thread, after the
request has moved on. A typed `BookingLead` or `LogAlert` fails when it's
built, in the request handler, where the error can still be handled. The
shared parts, sender, recipient, subject, and rendering, live once in the
base class `_Email`.

The model is also where untrusted input meets the message, so it carries the
safety rules. It's frozen because it's shared between threads: the handler
builds it and the send thread renders it later, and nothing should be able to
change it in between. The sender, recipient, and subject are kept out of the
template's data, because the template should only see what it displays.
Jinja2 escapes HTML, and header values have line breaks replaced, because a
customer's name or note shouldn't be able to add markup or extra headers.

Rendering and sending are separate jobs. `_render` turns a model into a
standard-library `EmailMessage`, and `Gmail.send` is the only code that talks
to SMTP. Splitting them didn't make either one easier to test, since the
earlier fused version could be tested with a fake connection too. But it
gives each half one job, and it puts building the message where it belongs:
Jinja2 only produces strings, and MIME is the standard library's business.

Where the subject line lives is still undecided, and each option has a
reason behind it. A field on the model, which is what exists today, suits
subjects built from data, like `LogAlert`'s. A fixed default per email class
keeps every lead email consistent. A `{% block subject %}` in the template
keeps the wording next to the rest of the email's text. None of them is
chosen yet.

## Trade offs

Leaving the subject undecided has a visible cost: lead emails currently go out
with an empty subject, because the booking handler never sets one. It's on
the list (see [Lessons and next steps](../lessons.md)).

The body is HTML only, with no plain-text version. A multipart message would
read better in plain-text clients, but every template would need a second,
text-only copy kept in sync. With the owner and the backend itself as the only
recipients, that upkeep isn't worth it yet.

The template name is only checked when an email is sent. A typo in a new
email class fails on the send thread, comes back as `EmailNotSent`, and the
customer sees an error. A startup check over every email class would catch it
earlier. It's cheap and simply not built yet.

Rendering runs on the send thread while it holds the connection lock (see
[Threading model](../smtp/threading.md)), so template work is serialized with
sending. Rendering a short template is small next to a round trip to Gmail,
which is why moving it off the lock hasn't been worth the extra machinery.

The design is backed by the tests in
[`email_models_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/email_models_test.py).
Because rendering is a pure function from an email and a template environment
to a message, it's tested with an in-memory template and no threads or
network.

- **Every message is a valid HTML email.**
  `test_mock_email_render_produces_expected_message` checks the `From`, `To`,
  and `Subject` headers and a `text/html` content type.
- **Only content fields reach the template.** The same test asserts the
  rendered body is exactly `<p>Hello, World!</p>\n`, including the newline
  `set_content` adds, and that the sender's address appears nowhere in it.
- **Sending doesn't depend on real templates.** The `Gmail` tests in
  [`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py)
  send a stub email with an empty template, so a template change can't break
  the threading tests.
