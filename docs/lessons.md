The backend answers the booking form with a lead email and an invoice draft
ready for the owner, and records every paid invoice in BigQuery next to the ad
click that brought the customer in.

Most of what broke during development broke at the boundaries between
systems, not inside any one of them. Most of what's left to do is making
silent failures loud.

These notes come from the development journal kept alongside the code, from a
review of the whole Python backend before its first deploy, and from rewriting the backend in Go.

## Lessons

A test against a fake can pass while the real system rejects what the code
sends, because the fake only agrees with the code it was written alongside.
The unit tests fake PayPal and Gmail, and that's the right call for testing
locks and retries. But both of the worst bugs in the first version were
mismatches between two pieces that each worked on their own. The invoice reference was a
`str` on one side and a `UUID` on the other, and only the end to end sandbox
test caught it. The conversion model demanded columns its query never fetched,
and no test caught it at all. I'd now write one test against the real boundary
before writing several against fakes.

A test payload written by hand is only a guess at what another system sends,
and when the guess is wrong, the tests built on it pass anyway. The Go rewrite carried over
the first version's webhook payloads, and the new server was written to match
them. They were wrong in three places. PayPal sends `resource_type` as
`invoices`, wraps the invoice in `resource.invoice`, and marks a payment the
owner records by hand `MARKED_AS_PAID`. Every test passed, and the first deploy
of the Go server rejected every real webhook. A test that made PayPal's sandbox
send a real event found it in one run. The event PayPal sent is now the
fixture, because a payload copied from the real system can't drift from it.

Deciding whether a background thread should crash the process felt like the
central decision about handling failures in the first version, but it didn't
decide whether a failure went unnoticed. Crashing doesn't save a queued email, and continuing doesn't
lose one. What decides whether a failure is silent is whether someone hears
about it. The customer's error response, the log, and the alert are how they
hear.

A test that reads state the background threads share runs as one more thread,
so it can race them like any other. The test for the SMTP client's reconnect logic raced
the code it was testing until it took the same lock. Making the threads
correct wasn't enough. The test had to be correct too.

Extra machinery is only worth keeping while it saves more than it costs to run
and debug. The long lived Gmail connection made
the form fast, and it brought two threads, a lock, a keep alive, an alert loop,
and a gap where a dying connection went unnoticed. At about 120 users a month
that wasn't worth it, so the Go rewrite opens a new connection for each email
and has none of those parts. I haven't measured what that costs the form yet.

The server should record every event as it arrived and leave its meaning, such
as whether a payment counts as an ad conversion, to views in BigQuery. The first version dropped
a paid invoice when it had no reference, no matching booking, or no click ID,
and a dropped payment left nothing behind to count. The Go server records every
paid invoice as it is and leaves attribution and profit to views in BigQuery. A
recorded payment can always be filtered out, but a dropped one can't be brought
back.

A side effect that runs before the last step that can fail leaves something
behind every time that step fails. In the first version, the invoice draft
was created before the email model was validated and before the email was sent,
so every failure after that point left a draft behind. Debugging runs alone left
enough of them that cleaning up needed a script. The Go version still creates
the draft before the email is sent, so a failed send still leaves one behind.

Reading the whole app as it would run in production finds problems that
reviewing each change on its own misses. Before the first deploy, I read
through the whole Python backend and found two problems. The production app
ran with `debug=True`, which returned tracebacks to anyone who triggered an
error, and the happy path for PayPal's webhook failed on every real webhook.
Neither showed up in a test.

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
