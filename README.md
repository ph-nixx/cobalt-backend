The backend for Cobalt Transportation, a private chauffeur service in the Atlanta area. 
It turns booking requests from the company website into instant leads
and PayPal invoice drafts for the owner, and records every paid invoice in
BigQuery next to the Google Ads click that brought the customer in. The site
serves around 120 users a month.

The backend started as a Python service with a Postgres database. I rewrote it
in Go, moved the data to BigQuery, and dropped the long lived Gmail connection
that the first version was built around. The case study covers both versions.

### Results

The owner now answers a new booking request in under 1 hour. It used to take
about 2 days. Each request arrives as an instant lead email with a PayPal
invoice draft already prepared.

Every paid invoice is now linked to the ad click that started it. There used to
be no link between Google Ads clicks and the money they brought in. When an
invoice is paid, the backend saves the payment to BigQuery with the ID of the
booking it came from, and that booking holds the ad click IDs.

The Python version cut the booking form's response from about 3 seconds to
under 1 second by keeping one Gmail connection open in the background. The Go
rewrite removed that connection because it wasn't worth its complexity, so each
booking opens a new one. I haven't measured the Go server's response time yet.

### How it works

```mermaid
flowchart TD
    A[Customer submits booking form] --> B[POST /api/bookings]
    B --> C[PayPal invoice draft created<br/>with the booking ID as its reference]
    B --> D[Lead email sent to owner<br/>with draft link]
    B --> E[(Booking, route and ad click IDs<br/>saved to BigQuery)]
    D --> F[Owner finalizes and sends invoice]
    F --> G[Customer pays]
    G --> H[PayPal webhook<br/>POST /api/hooks/paypal]
    H --> I[Signature verified]
    I --> J[Route looked up by invoice reference<br/>miles and minutes from the Routes API]
    J --> K[(Payment saved to BigQuery<br/>once per PayPal event)]
    K --> L[BigQuery views compute profit<br/>for Google Ads, planned]
```

### Case study

- Faster form submissions describes the Python version's SMTP client, which
  kept its Gmail connection open in the background, and why the Go rewrite
  removed it.
- Responding to leads within an hour covers the templated lead emails and the
  automatic PayPal invoice drafts.
- Knowing which ads make money covers the verified PayPal webhooks that link
  paid invoices back to ad clicks.
- Lessons and next steps covers what I'd change and what's still open.

### Stack

- Go 1.27 with the standard library's `net/http` and `html/template`
- BigQuery
- Google Routes API
- PayPal Invoicing REST API and webhooks
- Gmail SMTP
- Fly.io

The first version used Python 3.14, Starlette, PostgreSQL with asyncpg,
pydantic, Jinja2 and httpx.
