When an email can't be sent, the customer who submitted the booking gets an
error right away instead of a form that hangs, and an alert goes to the
backend's Gmail inbox. One bad email never blocks the ones queued behind it.

Neither background thread can die from an error. The send thread reconnects
and retries once when the connection has gone stale, and otherwise fails that
one email and moves on. The keep alive thread reconnects when it can and logs
when it can't.

The failure handling is built on `smtplib`'s exception types and Python's
[logging](https://docs.python.org/3/library/logging.html) module. A
`QueueListener` writes every failure to a rotating JSON lines file and turns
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
that reopened the silent thread death bug for every raw `OSError`.

Some failures mean the connection is dead and a reconnect will fix them.
Others are about the message, such as a refused recipient, and retrying won't
help. `smtplib` reports a dead connection in more than one way. It can raise a
disconnection error, raise a 421 ("service closing") as a response error, or
bury a 421 inside the per recipient results.

Before the fixes, no `smtplib` call had a timeout, so an unresponsive Gmail
could block a thread forever.

## Decisions

Both threads catch `Exception` rather than `OSError`. `OSError` looks like the
precise choice, because `SMTPException` is a subclass of it, so it covers every
SMTP and network failure. But it doesn't cover bugs in the backend's own code,
and a bug shouldn't be able to kill a thread any more than a dropped
connection should. The history argues for the broad catch too, because the one time a
handler was narrowed, it reopened the silent thread death bug.

Only a stale connection gets a retry, because it's the only failure a retry
can fix. Retrying a refused recipient sends the same bad message again and
doubles the customer's wait for the same error. And a stale connection gets
one retry, not several. If a fresh connection fails straight away, Gmail
itself is the problem, and more attempts only stretch out the wait that the
10 second timeouts exist to bound. The keep alive thread follows the same
rule but only logs, because a failed keep alive isn't a missed email. It
reports each kind of error once until a check succeeds, so a long outage reads
as one alert instead of one every two minutes.

Crashing the process on an unexpected error, and shutting down only the email
system, were both considered and rejected. The [overview](/docs/smtp/index.md) covers
why. The deeper reason is that choosing between crashing and continuing turned out
to be the wrong question. Whether an email is lost silently depends on whether anyone hears
about it, not on whether the process survives, and the two can be decided
separately. So the send thread only reports. It logs the failure with its
details, and the logging setup decides where that goes, to the JSON log and,
for errors, to an alert email. Persistence belongs to logging, not to the
email module.

Callers see one exception, `EmailNotSent`, whatever went wrong underneath.
The booking handler needs one answer, whether the email went out, and it
shouldn't have to know `smtplib`'s exception hierarchy to get it. Chaining
with `raise ... from e` keeps the original error for the log, and subclassing
`ShutDown` lets a send after shutdown fail the same way as any other (see
[Threading model](/docs/smtp/threading.md)).

## Trade offs

One retry means a second failure goes straight back to the customer as an
error. That's deliberate, because an immediate error they can act on, by resubmitting
or calling, is better than a form that keeps trying behind a spinner.

A 421 sent in reply to the keep alive's `noop()` isn't detected, because
`noop()` returns the code instead of raising. The next real send finds the
dead connection and pays for one reconnect. It's rare and costs one slow
booking, so it was left for later.

Alerts can feed themselves, and this one isn't a cost worth keeping. When a
send fails, the alert about it goes through the same Gmail connection. If
Gmail is the problem, the alert fails too and logs another error, which
triggers another alert. The keep alive thread deduplicates its errors and the
send thread doesn't, so during an outage the backend keeps retrying an alert
about the last failed alert until Gmail recovers. Only one is in flight at a
time, so it doesn't snowball, but it fills the log. It's on the list in
[Lessons and next steps](/docs/lessons.md).

The log is the record of last resort, and it's short lived. It keeps about
1 MB, and `fly.toml` mounts no volume, so a deploy replaces it. The booking
itself isn't saved anywhere either, because the database write only runs
after a successful response. That's acceptable only because the customer is
told at the moment of failure. They, not the log, are the reliable record
that something went wrong.

## Stale connections

`Gmail._with_reconnect` in `src/emails/gmail.py` treats three errors as a
stale connection. It raises every other error unchanged.

| Error | Counts as stale when |
|---|---|
| `SMTPServerDisconnected` | Always |
| `SMTPResponseException` | Its `smtp_code` is 421 |
| `SMTPRecipientsRefused` | Any recipient's code is 421 |

When the connection is stale, it closes it, builds a new one with the
factory, calls `starttls()` and `login()`, and makes the same call once more.
An error from that second attempt is raised to the thread.

## Errors in each thread

| | Send thread (`_worker`) | Keep alive thread (`_poller`) |
|---|---|---|
| Catches | `Exception` | `Exception` |
| Log message | `Failed to send email to %s: %s` | `Poller failed to reconnect: %s` |
| Log level | `ERROR` | `ERROR` |
| Extra log fields | `sender`, `recipient`, `error_type`, `error_message` | `error_type`, `error_message` |
| Repeats | Every failure is logged | Each error type is logged once until a check succeeds |
| Afterward | Sets the exception on the request's future and takes the next item | Waits for the next check |

## What callers see

`Gmail.send` raises `EmailNotSent` for every failure, with the original error
as its `__cause__`. That includes a send made after the queue has shut down.
`EmailNotSent` subclasses both `queue.ShutDown` and `OSError`. The booking
handler answers `EmailNotSent` with a 500.

## Logging

`Log` in `src/cfg.py` attaches a `QueueHandler` to the root logger at
`DEBUG`. A `QueueListener` thread passes each record to two handlers.

| Handler | Level | Destination |
|---|---|---|
| `RotatingFileHandler` with `JSONLFormatter` | `INFO` | `LOG_PATH`, default `logs/app.jsonl`, 250,000 bytes per file with 3 backups |
| `GmailAlertHandler` | `ERROR` | A `LogAlert` email to `SMTP_USER` with the subject `[LEVEL] logger: message` |

Each JSON line has the keys `level`, `message`, `timestamp`, `logger`,
`module`, `function`, `line`, and `thread_name`. It also has every field
passed in `extra`, and `exc_info` or `stack_info` when the record has them.

## Tests

The tests are in
[`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py).
They run the real threads against a `FakeSMTP` that can be scripted to raise
a chosen exception once on a chosen method, so each failure happens exactly
where the test puts it.

| Test | What it checks |
|---|---|
| `test_bad_request_does_not_effect_preceding` | Two emails are queued and the first fails. The first caller gets `EmailNotSent` with the original `ValueError` as its cause, and the second email still goes out. |
| `test_nonlisted_exception_does_not_panic` | A `RuntimeError` is raised in the middle of a send. The send thread is still alive afterward and sends another email. |
| `test_reconnect_is_reused_amongst_threads_not_replaced_redundantly` | In the first phase the send fails with `SMTPServerDisconnected`. The send thread reconnects and retries, and the caller's `send()` returns normally. |

[Testing concurrent code](/docs/smtp/testing.md#tests) lists every test.
