The backend answers the booking form with a lead email and an invoice draft
ready for the owner, and records every paid invoice in BigQuery next to the ad
click that brought the customer in.

Most of what broke during development broke at the boundaries between
systems, not inside any one of them. Most of what's left to do is making
silent failures loud.

These notes come from the development journal kept alongside the code, from a
review of `src/` before the first deploy, and from rewriting the backend in Go.

## Lessons

Mocks check logic, not contracts. The unit tests fake PayPal and Gmail, and
that's the right call for testing locks and retries. But both of the worst
bugs in the first version were contract bugs. The invoice reference was a
`str` on one side and a `UUID` on the other, and only the end to end sandbox
test caught it. The conversion model demanded columns its query never fetched,
and no test caught it at all. I'd now write one test against the real boundary
before writing several against fakes.

A fixture is a guess about someone else's system. The Go rewrite carried over
the first version's webhook payloads, and the new server was written to match
them. They were wrong in three places. PayPal sends `resource_type` as
`invoices`, wraps the invoice in `resource.invoice`, and marks a payment the
owner records by hand `MARKED_AS_PAID`. Every test passed, and the first deploy
of the Go server rejected every real webhook. A test that made PayPal's sandbox
send a real event found it in one run. The event PayPal sent is now the
fixture, because a payload copied from the real system can't drift from it.

Crash or continue is the wrong question. Whether a background thread should
take the process down felt like the central decision about handling failures,
but it wasn't. Crashing doesn't save a queued email, and continuing doesn't
lose one. What decides whether a failure is silent is whether someone hears
about it. The customer's error response, the log, and the alert are how they
hear.

A test that reads shared state is another thread. The reconnect test raced
the code it was testing until it took the same lock. Making the threads
correct wasn't enough. The test had to be correct too.

Machinery has to keep paying for itself. The long lived Gmail connection made
the form fast, and it brought two threads, a lock, a keep alive, an alert loop,
and a gap where a dying connection went unnoticed. At about 120 users a month
that wasn't worth it, so the Go rewrite opens a new connection for each email
and has none of those parts. I haven't measured what that costs the form yet.

Store what happened, and decide later what it means. The first version dropped
a paid invoice when it had no reference, no matching booking, or no click ID,
and a dropped payment left nothing behind to count. The Go server records every
paid invoice as it is and leaves attribution and profit to views in BigQuery. A
recorded payment can always be filtered out, but a dropped one can't be brought
back.

Side effects before validation leak. In the first version, the invoice draft
was created before the email model was validated and before the email was sent,
so every failure after that point left a draft behind. Debugging runs alone left
enough of them that cleaning up needed a script. The Go version still creates
the draft before the email is sent, so a failed send still leaves one behind.

Review the deploy, not just the diff. The read of `src/` before the first
deploy found a production app running with `debug=True`, which returned
tracebacks to anyone who triggered an error, and a happy path that failed on
every real webhook. Neither showed up in a test.

## Next steps

- Hear about errors. The rewrite removed the alert emails, so a failed BigQuery
  write or a rejected webhook now only reaches the log, and nobody is told
  until someone reads it.
- Keep logs longer. Errors go to Fly's log stream, which only shows recent
  logs, so ship them to a log drain.
- Measure the form. Time the booking endpoint on the Go server and compare it
  with the first version.
- Build the views. Profit, attribution and the hashed contact details that
  Google Ads needs are all meant to be computed in BigQuery, and none of those
  views exist yet. The check that a click is less than 30 days old belongs there
  too.
- Give lead emails a subject line.
- Stop orphaning drafts. Create the invoice draft only once the email is ready
  to send, and look into an idempotency key so a resubmitted booking reuses its
  draft.
- Close the test gaps. Add a test for a webhook with a bad signature, and run
  the PayPal sandbox test automatically instead of by hand.

The rewrite closed several earlier items. The end to end test from booking to
paid webhook to conversion row now runs against the PayPal sandbox. The webhook
caches PayPal's certificate by URL, so a rotated certificate is fetched instead
of needing a restart. Paid invoices that can't be linked to a booking are
recorded instead of dropped. The live Gmail rendering check runs again as an end
to end test. The alert loop, the missed 421 on the keep alive, and the queue's
throughput benchmark went away with the threads.
