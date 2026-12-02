This chapter describes the SMTP client in the first version of the backend,
which was written in Python. When I rewrote the backend in Go, I dropped this
client entirely. The Go server opens a new Gmail connection for each email and
closes it once the email is sent, so there is no queue, no background thread and no keep alive left to go wrong. I
decided the long lived connection wasn't worth that machinery at about 120
users a month, even though it means every booking pays for the handshake
again. I haven't measured what that costs the Go server's response time yet.

Every booking request on Cobalt Transportation's website emails the owner before
the form responds, and sending that email used to take the form about 3 seconds to process.
With this client, the form processed in under 1 second.

Instead of connecting to Gmail for every form submission, the Python backend
kept one connection open in the background and reused it. When an email failed,
the form reported the error to the customer instead of hanging, and an alert
email was sent out.

The backend was built with Python and [Starlette](https://starlette.dev/). A work
queue passes emails from the async request handlers to two background threads
that share one long lived Gmail SMTP connection. One thread sends emails, and
the other keeps the connection alive.

## Problems

Opening a connection is the slow part of sending an email. Before a message can
go out, the server has to connect to Gmail, set up encryption, and log in. Each
step waits on a reply from Gmail, and the old backend went through all of them
on every booking request.

Keeping one connection open avoids that cost, but it creates problems of its
own. Gmail drops connections that sit idle, so the connection can go stale
between bookings without anyone noticing. Python's [smtplib](https://docs.python.org/3/library/smtplib.html) also blocks.
While it waits on Gmail, the server can't do anything else.

Starlette serves every request from a single async event loop, so one blocking
`smtplib` call holds up every request in flight. The SMTP work has to move to a
background thread, and that brings in the usual threading hazards. The send
thread and the keep alive thread share one connection, so both can find it
stale at the same moment and race to replace it. If a background thread dies
from an unhandled exception, it fails silently, and the request waiting on its
email hangs forever.

## Decisions

The simplest way to make the form fast would have been to stop waiting for the
email, by responding to the customer right away and sending the email afterward. The
backend already does this when it saves each booking to the database, which
happens after the response goes out. I chose not to treat the email the same
way. A failed database write loses ad tracking data. A failed email loses the customer,
because the owner never hears about the request, and the customer has no idea something went wrong.
Waiting for the send costs the customer a moment. In exchange, if something goes wrong
they find out immediately and can try again or call.

Systems that queue background work usually hand it to a dedicated message
broker such as RabbitMQ or Amazon SQS, which keeps queued messages safe through
a crash. For a site serving about 120 users a month, a broker would mean running
a second service to protect a handful of emails. The work queue I decided to use is
Python's thread safe [Queue](https://docs.python.org/3/library/queue.html).

Inside the server, the question was how async request handlers should pass
blocking SMTP work to a background thread and wait for the result. One option
was to give the background thread its own event loop and an `asyncio.Queue`, so
sending and keep alive could run as coroutines side by side. That keeps the
design async throughout, but it means coordinating two event loops. Two plain
threads with one lock are simpler, and to me seems simpler to reason about. Each
thread holds the lock for the whole time it uses the connection, reconnects
included, so they can never race to replace it. The request handler waits on an
asyncio future, and the send thread completes that future when it finishes.

The harder question was what a background thread should do when something
unexpected goes wrong. Crashing the whole process (`os._exit`) is a common way
to make failures impossible to miss, and I considered it. But a crash doesn't
prevent lost email, because the queue lives in memory, so crashing throws away
everything still in it. Visibility is what prevents silent loss. Every failed
send is logged, triggers an alert email, and fails its future, so the waiting
request returns an error. A middle ground was to let a failing thread shut down
only the email system (`Queue.shutdown(immediate=True)`), but that had problems
of its own. The keep alive thread could take up to two minutes to notice the
shutdown, and emails already in the queue were abandoned with their requests
still waiting. Both threads now log the error and keep running.

## Trade offs

The clearest cost is the in memory queue. If the server crashes, any emails
still waiting in the queue are gone. In practice the exposure is small. At about
120 users a month the queue is almost always empty, and an email only waits in
it until the send thread picks it up. Planned restarts, such as deploys, lose
nothing, because shutdown lets the queue drain before the threads stop. And
because each customer waits for their own email, a crash in the middle of a send cuts off
their request too, so it fails instead of reporting success. A broker would
close the remaining gap, but I'd rather accept a rare, visible failure than run
a second service to prevent it.

Waiting for the email also ties every booking's response time to Gmail. When
Gmail is slow, the form is slow. There is a single send thread, so emails go out
one at a time and bookings that arrive together wait in line. A 10 second
timeout on each network call stops an unresponsive Gmail from holding a request
forever, but it doesn't make a slow Gmail fast. At this traffic, two bookings
rarely arrive at the same moment.

The keep alive doesn't catch every dead connection. When Gmail closes the
connection outright, `noop()` raises an error and the keep alive thread
reconnects. When Gmail instead replies with a 421 ("service closing"),
`smtplib` returns the code without raising, so the connection looks healthy
until the next real send fails on it. That booking then pays the full reconnect
cost, the same handshake the long lived connection exists to avoid.

Error alerts are sent through the same Gmail connection they report on. When
Gmail itself is the problem, the alert can't go out, and the only record is the
log file on the server. Customers still see the error, so no request disappears
unnoticed, but nobody is alerted to a Gmail outage until someone reads the logs.

## Components

Everything here lives in `src/emails/gmail.py` except `Log`, which is in
`src/cfg.py`.

| Name | Kind | Role |
|---|---|---|
| `Gmail` | Context manager | Opens the connection, starts both threads, and drains the queue on exit |
| `Gmail.send` | Async method | Puts an email on the work queue and waits on its future |
| `Gmail._worker` | Send thread | Takes work off the queue and sends it under the lock |
| `Gmail._poller` | Keep alive thread | Calls `noop()` on the connection every `SMTP_POLL` seconds |
| `Gmail._with_reconnect` | Method | Runs one SMTP call, and reconnects and retries once if the connection is stale |
| `EmailNotSent` | Exception | The only exception `Gmail.send` raises |
| `Log` | Context manager | Sends log records to the JSON lines file and turns errors into alert emails |

## Connection settings

| Setting | Value | Defined in |
|---|---|---|
| Host | `smtp.gmail.com` | `Gmail._HOST` |
| Port | `587`, upgraded with `starttls()` | `Gmail._PORT` |
| Socket timeout | 10 seconds | `Gmail._TIMEOUT` |
| Keep alive interval | `SMTP_POLL`, 6 to 120 seconds, default 120 | `Settings` in `src/cfg.py` |
| Login | `SMTP_USER` and `SMTP_PASSWORD` | `Settings` in `src/cfg.py` |
| Lead recipient | `COBALT_GMAIL` | `Settings` in `src/cfg.py` |
| Alert recipient | `SMTP_USER` | `GmailAlertHandler` in `src/cfg.py` |

## Startup and shutdown

`lifespan` in `src/cfg.py` opens the database pool, then `Gmail`, then `Log`,
then the httpx client, and closes them in the reverse order.

`Gmail.__exit__` stops the client in four steps.

1. It sets the stop event, which wakes `_poller`.
2. It shuts down the work queue, so `_worker` finishes what is queued and
   new calls to `send` fail with `EmailNotSent`.
3. It joins both threads.
4. It calls `quit()` on the connection under the lock and ignores any error.

## Tests

The tests are in [`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/139463e/src/emails/gmail_test.py). [Testing concurrent code](/docs/smtp/testing.md)
lists each one and describes the fakes they run against.
