When an email can't be sent, the customer who submitted the booking gets an
error right away instead of a form that hangs, and an alert goes to the
backend's Gmail inbox. One bad email never blocks the ones queued behind it.

Neither background thread can die from an error. The send thread reconnects
and retries once when the connection has gone stale, and otherwise fails that
one email and moves on. The keep-alive thread reconnects when it can and logs
when it can't.

Built on `smtplib`'s exception types and Python's
[logging](https://docs.python.org/3/library/logging.html) module. A
`QueueListener` writes every failure to a rotating JSON-lines file and turns
errors into alert emails, and callers see a single `EmailNotSent` exception.

## Problems

An unhandled exception in a Python thread doesn't crash the process. It ends
that thread without a word. In an early version, nothing called
`fut.set_exception` on that path, so the request waiting on the email hung
forever.

The errors come from three places, and they don't share a base class that
covers all of them. `smtplib` raises `SMTPException` subclasses. Network
failures such as a DNS error, a refused connection, or a timeout arrive as
plain `OSError`. Bugs in the backend's own code, such as a missing template,
can raise anything. One refactor narrowed a handler to `SMTPException`, and
that reopened the silent thread-death bug for every raw `OSError`.

Some failures mean the connection is dead and a reconnect will fix them.
Others are about the message, such as a refused recipient, and retrying won't
help. `smtplib` reports a dead connection in more than one way: a
disconnection error, a 421 ("service closing") raised as a response error, or
a 421 buried inside the per-recipient results.

Before the fixes, no `smtplib` call had a timeout, so an unresponsive Gmail
could block a thread forever.

## Decisions

Both threads catch `Exception` rather than `OSError`. `OSError` looks like the
precise choice, because `SMTPException` is a subclass of it, so it covers every
SMTP and network failure. But it doesn't cover bugs in the backend's own code,
and a bug shouldn't be able to kill a thread any more than a dropped
connection should. The history argues for the broad catch too: the one time a
handler was narrowed, it reopened the silent thread-death bug.

Only a stale connection gets a retry, because it's the only failure a retry
can fix. Retrying a refused recipient sends the same bad message again and
doubles the customer's wait for the same error. And a stale connection gets
one retry, not several. If a fresh connection fails straight away, Gmail
itself is the problem, and more attempts only stretch out the wait that the
10-second timeouts exist to bound. The keep-alive thread follows the same
rule but only logs, because a failed keep-alive isn't a missed email. It
reports each kind of error once until a check succeeds, so a long outage reads
as one alert instead of one every two minutes.

Crashing the process on an unexpected error, and shutting down only the email
system, were both considered and rejected. The [overview](index.md) covers
why. The deeper reason is that crash-or-continue turned out to be the wrong
question. Whether an email is lost silently depends on whether anyone hears
about it, not on whether the process survives, and the two can be decided
separately. So the send thread only reports: it logs the failure with its
details, and the logging setup decides where that goes, to the JSON log and,
for errors, to an alert email. Persistence belongs to logging, not to the
email module.

Callers see one exception, `EmailNotSent`, whatever went wrong underneath.
The booking handler needs one answer, whether the email went out, and it
shouldn't have to know `smtplib`'s exception hierarchy to get it. Chaining
with `raise ... from e` keeps the original error for the log, and subclassing
`ShutDown` lets a send after shutdown fail the same way as any other (see
[Threading model](threading.md)).

## Trade offs

One retry means a second failure goes straight back to the customer as an
error. That's deliberate: an immediate error they can act on, by resubmitting
or calling, is better than a form that keeps trying behind a spinner.

A 421 sent in reply to the keep-alive's `noop()` isn't detected, because
`noop()` returns the code instead of raising. The next real send finds the
dead connection and pays for one reconnect. It's rare and costs one slow
booking, so it was left for later.

Alerts can feed themselves, and this one isn't a cost worth keeping. When a
send fails, the alert about it goes through the same Gmail connection. If
Gmail is the problem, the alert fails too and logs another error, which
triggers another alert. The keep-alive thread de-duplicates its errors and the
send thread doesn't, so during an outage the backend keeps retrying an alert
about the last failed alert until Gmail recovers. Only one is in flight at a
time, so it doesn't snowball, but it fills the log. It's on the list in
[Lessons and next steps](../lessons.md).

The log is the record of last resort, and it's short-lived. It keeps about
1 MB, and `fly.toml` mounts no volume, so a deploy replaces it. The booking
itself isn't saved anywhere either, because the database write only runs
after a successful response. That's acceptable only because the customer is
told at the moment of failure. They, not the log, are the reliable record
that something went wrong.

The behaviour is backed by the tests in
[`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py).
They run the real threads against a `FakeSMTP` that can be scripted to raise
a chosen exception once on a chosen method, so each failure happens exactly
where the test puts it.

- **One failed email affects no one else.**
  `test_bad_request_does_not_effect_preceding` queues two emails and fails the
  first. The first caller gets `EmailNotSent` with the original `ValueError`
  as its cause, and the second email still goes out.
- **An unexpected error doesn't kill the send thread.**
  `test_nonlisted_exception_does_not_panic` raises a `RuntimeError` mid-send,
  checks that the send thread is still alive, and sends another email through
  it.
- **A stale connection is repaired without the customer noticing.** In the
  first phase of
  `test_reconnect_is_reused_amongst_threads_not_replaced_redundantly`, the
  send fails with `SMTPServerDisconnected`. The send thread reconnects,
  retries, and the caller's `send()` returns normally.
