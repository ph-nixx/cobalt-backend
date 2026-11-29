The backend does its three jobs. The booking form responds in under a second,
the owner gets a lead email with an invoice draft ready, and paid invoices are
traced back to the ad clicks that brought customers in.

Most of what broke during development broke at the boundaries between
systems, not inside any one of them. Most of what's left to do is making
silent failures loud.

These notes come from the development journal kept alongside the code, and
from a review of `src/` before the first deploy.

## Lessons

- **Mocks check logic, not contracts.** The unit tests fake PayPal and Gmail,
  and that's the right call for testing locks and retries. But both of the
  worst bugs were contract bugs. The invoice reference was a `str` on one side
  and a `UUID` on the other, and only the end to end sandbox test caught it.
  The conversion model demanded columns its query never fetched, and no test
  caught it at all. I'd now write one test against the real boundary before
  writing several against fakes.
- **Crash or continue is the wrong question.** Whether a background thread
  should take the process down felt like the central decision about
  handling failures. It wasn't. Crashing doesn't save a queued email, and continuing
  doesn't lose one. What decides whether a failure is silent is whether
  someone hears about it. The customer's error response, the log, and
  the alert are how they hear.
- **A test that reads shared state is another thread.** The reconnect test
  raced the code it was testing until it took the same lock. Making the
  threads correct wasn't enough. The test had to be correct too.
- **Side effects before validation leak.** The invoice draft is created before
  the email model is validated and before the email is sent, so every failure
  after that point leaves a draft behind. Debugging runs alone left enough of
  them that cleaning up needed a script.
- **Review the deploy, not just the diff.** The read of `src/` before the
  deploy found a production app running with `debug=True`, which returned tracebacks
  to anyone who triggered an error, and a happy path that failed on every real
  webhook. Neither showed up in a test.

## Next steps

- **Make dropped conversions visible.** Log and alert on paid invoices that
  can't be linked to a booking or a click, instead of dropping them.
- **Stop alerts from feeding themselves.** Deduplicate the send thread's
  errors as the keep alive thread already does, or don't alert on failed
  alerts, so a Gmail outage doesn't loop.
- **Catch a 421 on the keep alive.** Check the code `noop()` returns, so a
  closing connection is replaced before the next real send finds it.
- **Keep logs past a deploy.** Move the JSON log to a Fly volume or a log
  drain.
- **Give lead emails a subject line.**
- **Stop orphaning drafts.** Create the invoice draft only after the email
  model validates, and look into an idempotency key so a resubmitted booking
  reuses its draft.
- **Survive a PayPal certificate rotation.** Cache the webhook certificate by
  URL and refetch it when verification fails, instead of needing a restart.
- **Check click age.** Add a check that the click is less than 30 days old
  before recording a conversion.
- **Close the test gaps.** Restore the webhook's test for a failed signature,
  add one end to end test from booking to paid webhook to conversion row against
  the PayPal sandbox, and turn the throughput benchmark and the live
  Gmail rendering check back on.

A durable queue, such as a message broker, stays off the list until traffic
makes the in memory queue's exposure worth a second service.
