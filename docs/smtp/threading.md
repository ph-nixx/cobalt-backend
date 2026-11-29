The booking form never stalls while an email is being sent. A booking that
arrives while another one's email is in flight is still accepted and
validated straight away, instead of waiting behind a call to Gmail.

The backend runs two background threads next to the web server. One sends
queued emails, and the other checks the shared Gmail connection every two
minutes to keep it open. A request hands its email to the send thread and
waits for the answer without blocking anything else.

The threading is built with Python's standard library. A thread safe
[Queue](https://docs.python.org/3/library/queue.html) carries the work, one
`threading.Lock` guards the connection, and asyncio's
`loop.call_soon_threadsafe` carries each result back to the waiting request.

## Problems

`smtplib` is synchronous. Each call waits on Gmail, for up to the 10 second
socket timeout, and a call made on the event loop holds up every request in
flight. The blocking work has to run on another thread, but the handler that
asked for it still needs the result, success or the exact exception, back on
the event loop. asyncio futures aren't thread safe. Only the loop's own thread
may complete one.

Two threads share one `SMTP` object, and either can find it stale. A lock
around just the swap isn't enough. If the send thread sees a dead connection
and the keep alive thread replaces it in the meantime, the send thread replaces
it again or retries against the old, closed object. An early version did the second, and its retry called a method bound to the connection it had just closed.

Shutdown is a problem too. The send thread sits blocked in `Queue.get()`, and
the keep alive thread sits in a sleep. Neither wakes up on its own when the
server stops.

## Decisions

The queue carries a future alongside each piece of work because the two have
different owners. The work belongs to the send thread, which is the only
thread allowed to touch the connection. The future belongs to the event loop,
and only the loop's thread may complete it. So the send thread never resolves
the future itself. It asks the loop to, through `call_soon_threadsafe`, and
the waiting request wakes up on its own thread. An asyncio `Task` looks like a
neater package, a future with its work already attached, but a task needs an
event loop to drive it, and the send thread has none. The same constraint
explains why templates are rendered with Jinja2's plain `render` rather than
`render_async`.

Some designs keep everything async by giving the background side its own
event loop and an `asyncio.Queue`, so sending and keep alive run as coroutines
side by side. That's a good fit when there is a lot of concurrent I/O to
interleave, but here there is one connection that can only do one thing at a
time, and the cost is coordinating two event loops. `asyncio.to_thread` is the
other common answer. It moves each blocking call to a pool thread, but the
shared connection would still need a lock and the keep alive would still need
a thread of its own, so the pool adds threads without removing any
coordination. Two plain threads and one lock are, to me, the simplest of the
three to reason about.

The lock covers the whole use of the connection, not just the moment it's
replaced. A lock around only the swap protects the assignment but not the
decision that led to it, because by the time a thread acts on "this connection is
dead", the other thread may already have replaced it. Holding the lock from
the first attempt through the reconnect and retry makes the check and the fix
one step. The thread that finds the connection stale fixes it, and the other
one, once it gets the lock, simply finds a working connection.

`Queue.shutdown()` is a better stop signal than the `None` sentinel it
replaced, because it makes "closed" a property of the queue instead of a
message inside it. A sentinel only stops the reader. A queue that has been shut
down also refuses writers, so a `send()` that arrives during shutdown fails straight
away instead of waiting on a future no one will complete. That is also why
`EmailNotSent` subclasses `ShutDown` (see [Failure handling](/docs/smtp/failures.md)).
The keep alive thread gets the same treatment from a `threading.Event`, and it
waits on the event instead of sleeping, so stopping it is immediate. An
event based "open" flag was tried before either and dropped, because it
deadlocked on first use and never got set when a send failed.

## Trade offs

One send thread and one lock mean emails go out one at a time, and a booking
can wait behind the keep alive thread while it rebuilds a dead connection,
which takes three round trips to Gmail. That is the price of making the race
impossible rather than unlikely. At about 120 users a month two sends rarely
compete, so I'd rather pay in rare waits than in a reconnect bug.

The queue is unbounded, so nothing pushes back if emails arrive faster than
Gmail accepts them, and a burst grows every customer's wait. A bounded queue
would need a policy for when it's full, either rejecting the booking or making
it wait, and neither is worth designing for at this traffic.

Both threads are daemon threads, so a killed process takes any queued emails
with it. A clean shutdown drains the queue first. The
[overview](/docs/smtp/index.md) explains why that exposure is acceptable.

`Queue.shutdown()` ties the project to Python 3.14 or later. For a new service
with a single deployment target, that cost was easy to accept.

## Shared state

All of the state the threads share is set up in `Gmail.__init__` in
`src/emails/gmail.py`.

| Attribute | Type | Used by | Purpose |
|---|---|---|---|
| `_work` | `Queue[Work]` | `send`, `_worker`, `__exit__` | Carries work from the request handlers to the send thread |
| `_lock` | `threading.Lock` | `_worker`, `_poller`, `__exit__` | Held for every use of `_smtp`, reconnects included |
| `_smtp` | `smtplib.SMTP` | `_worker`, `_poller`, `__exit__` | The shared Gmail connection, opened in `__enter__` and replaced by `_with_reconnect` |
| `_stop` | `threading.Event` | `_poller`, `__exit__` | Set on shutdown, and waited on by `_poller` between checks |
| `_worker_thread` | `Thread`, daemon | `__enter__`, `__exit__` | Runs `_worker` |
| `_poller_thread` | `Thread`, daemon | `__enter__`, `__exit__` | Runs `_poller` with the `smtp_poll` interval |

## The work item

Each call to `Gmail.send` puts one `Work` tuple on the queue.

| Field | Type | Contents |
|---|---|---|
| `req` | `EmailRequest` | A callable that takes the connection, renders the email, and calls `send_message` |
| `email` | `_Email` | The email itself, kept so a failure can be logged with its sender and recipient |
| `fut` | `asyncio.Future[None]` | Completed with `None` on success, or with the exception on failure |
| `loop` | `asyncio.AbstractEventLoop` | The request's event loop, which `_worker` completes `fut` on through `call_soon_threadsafe` |

## Thread lifecycle

| | `_worker` | `_poller` |
|---|---|---|
| Started by | `Gmail.__enter__`, after the first login | `Gmail.__enter__`, after the first login |
| Waits on | `Queue.get()` | `_stop.wait(smtp_poll)` |
| Each cycle | Runs `req` through `_with_reconnect` under the lock | Runs `noop()` through `_with_reconnect` under the lock |
| Stops when | `Queue.get()` raises `ShutDown` once the queue is empty | `_stop` is set |

`Queue.shutdown()` needs Python 3.14, and `pyproject.toml` sets
`requires-python = ">=3.14"`.

## Tests

The tests are in
[`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py).
They start the real send and keep alive threads and replace only the SMTP
connection, so the lock, the queue, and the futures all behave as they do in
production.

| Test | What it checks |
|---|---|
| `test_bad_request_does_not_effect_preceding` | One send fails with a `ValueError`. The caller receives `EmailNotSent` with that same `ValueError` as its cause, carried across the thread boundary by the future. |
| `test_reconnect_is_reused_amongst_threads_not_replaced_redundantly` | The send thread finds the connection stale in one phase and the keep alive thread finds it stale in the other. Each phase passes only if the connection factory was called exactly twice, once to open and once to reconnect. |

[Testing concurrent code](/docs/smtp/testing.md#tests) lists every test.
