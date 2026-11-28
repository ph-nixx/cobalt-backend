The SMTP client's concurrency tests give the same result on every run, and
none of them sleeps for a fixed time. Writing them also exposed a race in the
test code itself, which is now fixed.

The tests run the real background threads, lock, and queue, and replace only
the connection to Gmail. Production code needed one change to make that
possible: a constructor argument that builds the SMTP connection.

Built with pytest and pytest-asyncio, plus two hand-written test doubles,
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

There were three ways to keep the network out: subclass `Gmail` and override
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
and the test then checks the result that matters: how many connections the
factory built.

The test waits by checking a condition under the client's own lock, not by
sleeping. A fixed sleep guesses how long the threads need. Polling with a
ceiling checks the real condition and stops as soon as it holds. The lock is
what keeps the test's own reads from racing the threads it is watching.
Injecting a separate lock was considered, but `gmail._lock` already exists and
Python has no truly private attributes, so the test simply takes the same one.
An earlier version avoided threads entirely by calling the reconnect helper
directly. It was deterministic, but it couldn't fail for the reason the test
exists, so it was replaced.

Some things are kept out of these tests on purpose. Templates are replaced by
an empty stub environment, not by a mock email that overrides rendering,
because that mock would have to track `Gmail`'s internals. Rendering gets its
own tests (see [Templated emails](../leads/emails.md)). The throughput
benchmark reports a number and asserts nothing, because any threshold would be
arbitrary and would fail on slow machines, and `pytest-benchmark` wasn't worth
a new dependency for one test.

## Trade offs

The tests reach into private attributes: `_lock`, `_smtp`, and
`_worker_thread`. Renaming an internal breaks tests even when behaviour hasn't
changed. That's cheaper than adding a test-only API to production code just
so tests can look inside.

`FakeSMTP` models calls, not the SMTP protocol. Its `noop()` always succeeds,
so the gap where Gmail replies 421 to a keep-alive (see
[Failure handling](failures.md)) can't show up here at all. Modelling the
protocol would mean reimplementing SMTP in the tests. Catching what the fake
can't is the job of the live end-to-end tier.

The one-second ceiling in `_wait_until` is generous for a 10 ms keep-alive,
but a heavily loaded machine could still miss it and fail a correct test.
That's the cost of a ceiling at all. Without one, a real failure would hang
the suite instead of failing it.

Two tests are switched off by a leading underscore, which stops pytest from
collecting them: the throughput benchmark and the live Gmail rendering check.
Right now nothing guards either the handoff's speed or how emails look in a
real inbox. The 9,400 emails per second figure is from the benchmark's last
run.

The approach is visible in
[`gmail_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/gmail_test.py)
and
[`email_models_test.py`](https://github.com/ph-nixx/cobalt-backend/blob/main/src/emails/email_models_test.py).
Every `Gmail` test opens the client as a context manager, which starts its
real threads, and passes only a fake factory and a stub template environment.

- **Failures are scripted by method, not by timing.** A test that needs a
  stale keep-alive passes `FakeSMTP(raise_on={"noop": SMTPServerDisconnected()})`.
  The first `noop()` call raises, whichever thread makes it, and every later
  call succeeds.
- **The test's own reads can't race the threads.** `_wait_until` and every
  direct check of `gmail._smtp` or the factory's count run inside
  `with gmail._lock:`. The reconnect test runs the keep-alive thread every
  10 ms and still asserts an exact factory count of two in each phase.
- **Rendering is tested without threads at all.**
  `test_mock_email_render_produces_expected_message` calls `_render` on a test
  email with an in-memory template and checks the resulting message directly.
