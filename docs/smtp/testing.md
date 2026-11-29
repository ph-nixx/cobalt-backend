The SMTP client's concurrency tests give the same result on every run, and
none of them sleeps for a fixed time. Writing them also exposed a race in the
test code itself, which is now fixed.

The tests run the real background threads, lock, and queue, and replace only
the connection to Gmail. Production code needed one change to make that possible, which was a constructor argument that builds the SMTP connection.

The tests are built with pytest and `pytest-asyncio`, plus two handwritten test
doubles,
`FakeSMTP` and `FakeSMTPFactory`. No mocking library is used and nothing is
patched.

## Problems

Concurrency bugs depend on timing. A test that sleeps for a fixed time and
then checks the result is either slow, if the sleep is long, or flaky, if it
is short. The bugs worth testing here, such as two threads racing to replace a
stale connection, happen only when the real threads run, so the tests can't
swap them out for something deterministic.

The network has to go, though. A test can't depend on Gmail being up, and it
can't make Gmail drop a connection on cue. The fake has to fail on demand, at
a point in the protocol the test chooses, without caring which thread gets
there first.

The test itself is a third thread. While it reads the connection or the
factory's call count, the background threads may be halfway through replacing
the connection. An early version of the reconnect test read that state without
the lock and had its own race.

## Decisions

There were three ways to keep the network out. A test could subclass `Gmail` and override
how it connects, patch `smtplib.SMTP` where it's used, or pass the connection
builder in. Injection is better than the other two, because the factory then
works like any other function argument. Patching swaps a name behind the
test's back and breaks quietly when an import moves. Subclassing ties the test
to `Gmail`'s internals. The factory is also used for reconnects, so a test
that supplies it controls every connection the client will ever open.

The fake fails by method name, not by call count or timing, because the test
cares about the outcome, not the interleaving. Which thread reaches `noop()`
or `send_message()` first is exactly what a threaded test can't control.
Scripting "the first call to this method fails" lets either thread trip it,
and the test then checks the result that matters, which is how many connections the
factory built. For example, a stale keep alive is
`FakeSMTP(raise_on={"noop": SMTPServerDisconnected()})`, and the first `noop()`
call raises, whichever thread makes it.

The test waits by checking a condition under the client's own lock, not by
sleeping. A fixed sleep guesses how long the threads need. Polling with a
ceiling checks the real condition and stops as soon as it holds. The lock is
what keeps the test's own reads from racing the threads it is watching, so
`_wait_until` and every direct check of `gmail._smtp` or the factory's count run
inside `with gmail._lock:`. With that in place, the reconnect test can run the
keep alive thread every 10 ms and still expect exactly two connections in each
phase.
Injecting a separate lock was considered, but `gmail._lock` already exists and
Python has no truly private attributes, so the test simply takes the same one.
An earlier version avoided threads entirely by calling the reconnect helper
directly. It was deterministic, but it couldn't fail for the reason the test
exists, so it was replaced.

Some things are kept out of these tests on purpose. Templates are replaced by
an empty stub environment, not by a mock email that overrides rendering,
because that mock would have to track `Gmail`'s internals. Rendering gets its
own tests (see [Templated emails](/docs/leads/emails.md)). The throughput
benchmark reports a number and asserts nothing, because any threshold would be
arbitrary and would fail on slow machines, and `pytest-benchmark` wasn't worth
a new dependency for one test.

## Trade offs

The tests reach into the private attributes `_lock`, `_smtp`, and
`_worker_thread`. Renaming an internal breaks tests even when behaviour hasn't
changed. That's cheaper than adding a test only API to production code just
so tests can look inside.

`FakeSMTP` models calls, not the SMTP protocol. Its `noop()` always succeeds,
so the gap where Gmail replies 421 to a keep alive (see
[Failure handling](/docs/smtp/failures.md)) can't show up here at all. Modelling the
protocol would mean reimplementing SMTP in the tests. Catching what the fake
can't is the job of the live end to end tier.

The one second ceiling in `_wait_until` is generous for a 10 ms keep alive,
but a heavily loaded machine could still miss it and fail a correct test.
That's the cost of a ceiling at all. Without one, a real failure would hang
the suite instead of failing it.

Two tests, the throughput benchmark and the live Gmail rendering check, are
switched off by a leading underscore, which stops pytest from collecting them.
Right now nothing guards either the handoff's speed or how emails look in a
real inbox. The 9,400 emails per second figure is from the benchmark's last
run.

## Test doubles

| Name | File | Stands in for | Behaviour |
|---|---|---|---|
| `FakeSMTP(raise_on=None)` | `gmail_test.py` | `smtplib.SMTP` | Appends each method name to `calls`. A method named in `raise_on` raises its exception the first time it's called and succeeds after that. `noop()` returns `(250, b"OK")` and `send_message()` returns `{}`. |
| `FakeSMTPFactory(instances)` | `gmail_test.py` | `default_factory` | Returns the next `FakeSMTP` from `instances` on each call and counts the calls in `call_count` |
| `_StubEmail` | `gmail_test.py` | A real email model | Has no content fields and renders `stub.html` |
| `_TEST_ENV` | `gmail_test.py` | The template environment | A `DictLoader` with one empty template, `stub.html` |
| `MockEmail` | `email_models_test.py` | A real email model | Has one field, `greeting`, and renders `mock.html` |
| `_TEST_ENV` | `email_models_test.py` | The template environment | A `DictLoader` with `mock.html` set to `<p>{{ greeting }}</p>` |

## Waiting on a condition

`_wait_until(gmail, predicate, timeout=1.0, poll=0.005)` checks `predicate`
under `gmail._lock` every 5 ms. It returns `True` as soon as the predicate
holds. After `timeout` seconds it checks once more under the lock and
returns that result.

## Private attributes

| Attribute | Read by |
|---|---|
| `gmail._lock` | `_wait_until` and the reconnect test |
| `gmail._smtp` | The reconnect test |
| `gmail._worker_thread` | `test_nonlisted_exception_does_not_panic` |

## Test selection

`pyproject.toml` sets `asyncio_mode = "auto"` and `addopts = "-m 'not e2e'"`.
A plain `pytest` run skips every test marked `e2e`, and `pytest -m e2e` runs
only those. The e2e tests read their credentials from `.env.local` at the
repository root.

| Disabled test | Marker | What it does |
|---|---|---|
| `_test_queue_drain_throughput` | None | Sends 500 emails through a `FakeSMTP` and prints the rate |
| `_test_html_renders_properly_in_gmail` | `e2e` | Sends an email through live Gmail to `SMTP_USER` with a UUID as its subject and body |

## Tests

Every `Gmail` test opens the client as a context manager, which starts its
real threads, and passes only a fake factory and a stub template environment.
The two disabled tests are listed under [Test selection](#test-selection).

| Test | File | What it checks |
|---|---|---|
| `test_bad_request_does_not_effect_preceding` | [`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py) | Two emails are queued and the first send fails with a `ValueError`. The first caller gets `EmailNotSent` with that `ValueError` as its cause, carried across the thread boundary by the future, and the second email still goes out. |
| `test_nonlisted_exception_does_not_panic` | [`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py) | A `RuntimeError` is raised in the middle of a send. The send thread is still alive afterward and sends another email. |
| `test_reconnect_is_reused_amongst_threads_not_replaced_redundantly` | [`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py) | The keep alive thread runs every 10 ms. The send thread finds the connection stale in one phase and the keep alive thread finds it stale in the other. Each phase passes only if the factory built exactly two connections, once to open and once to reconnect. |
| `test_mock_email_render_produces_expected_message` | [`email_models_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/email_models_test.py) | `_render` is called with an in memory template and no threads. The message has the expected headers and content type, and the body is exactly the rendered template. |
