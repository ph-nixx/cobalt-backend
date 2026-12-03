package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"github.com/PuerkitoBio/goquery"
)

// aaaGeorgiaPage is a read-only excerpt of https://gasprices.aaa.com/?state=GA captured 2026-12-02 (Georgia regular 3.0141, national 3.4961).
// It keeps the parts that could fool the parser: the national badge, which comes first; the mobile badges, which lack the --blue class;
// a metro table that reuses table.table-mob; and the Cloudflare beacon script that normal pages load.
const aaaGeorgiaPage = `<main id="maincontent">
    <div class="mobi-average-price mobi-average-price--red">
    <p class="price-text price-text--red">
      Today’s AAA National Average $3.4961              <i class="fa fa-caret-up" aria-hidden="true"></i>
          </p>
    <p>Price as of 12/2/26</p>
</div>
  <div class="mobi-average-price">
    <p class="price-text price-text--blue">
      Today's AAA Georgia Avg. $3.0141              <i class="fa fa-caret-down" aria-hidden="true"></i>
          </p>
    <p>Price as of 12/2/26</p>
  </div>
    <div class="map-box state-page">
        <div class="container">
            <div class="map-badges state-page">
                <div class="average-price"><p>Today’s AAA<br>
National Average </p>
    <p class="numb">
      $3.4961              <i class="fa fa-caret-up" aria-hidden="true"></i>
          </p>
    <span>Price as of<br>12/2/26</span>
</div>
<br>
  <div class="average-price average-price--blue">
    <p>Today's AAA <br>Georgia Avg.</p>
    <p class="numb">
      $3.0141              <i class="fa fa-caret-down" aria-hidden="true"></i>
          </p>
    <span>Price as of<br>12/2/26</span>
  </div>
            </div>
        </div>
    </div>
    <div class="container mob-cont">
        <div class="tblwrap"><table class="table-mob">
            <thead>
                <tr>
                    <th></th>
                    <th>Regular</th>
                    <th>Mid-Grade</th>
                    <th>Premium</th>
                    <th>Diesel</th>
                </tr>
            </thead>
            <tbody>
                <tr>
                    <td>Current Avg.</td>
                    <td>$3.0141</td>
                    <td>$3.5125</td>
                    <td>$3.9528</td>
                    <td>$5.1298</td>
                </tr>
                <tr>
                    <td>Yesterday Avg.</td>
                    <td>$3.0152</td>
                    <td>$3.4965</td>
                    <td>$3.9351</td>
                    <td>$5.1264</td>
                </tr>
            </tbody>
        </table></div>
        <div class="accordion-prices metros-js">
            <h3 data-cost="2.9196000">Albany</h3><div>
                <div class="tblwrap"><table class="table-mob">
                    <thead>
                        <tr>
                            <th></th>
                            <th>Regular</th>
                            <th>Mid</th>
                            <th>Premium</th>
                            <th>Diesel</th>
                        </tr>
                    </thead>
                    <tbody>
                        <tr>
                            <td>Current Avg.</td>
                            <td>$2.9196</td>
                            <td>$3.4345</td>
                            <td>$3.8153</td>
                            <td>$5.0803</td>
                        </tr>
                    </tbody>
                </table></div>
            </div>
        </div>
    </div>
</main>
<script>(function(){function c(){var b=a.contentDocument||(a.contentWindow&&a.contentWindow.document);if(b){var d=b.createElement('script');d.innerHTML="window.__CF$cv$params={r:'a63e9eb22a02a4f8',t:'MTc5NjI1OTQ3NA=='};var l=window.parent.location,o;try{o=new URL(l.origin).origin}catch(e){try{o=new URL(new URL(l.href).origin).origin}catch(e){o=''}}var u='/cdn-cgi/challenge-platform/scripts/jsd/main.js?ray=a63e9eb22a02a4f8',a=document.createElement('script');a.src=o?new URL(u,o).href:u;document.getElementsByTagName('head')[0].appendChild(a);";b.getElementsByTagName('head')[0].appendChild(d)}}})();</script>`

// nationalBadgeSelector picks out the national average badge, so the live test can confirm the parser never returned it.
const nationalBadgeSelector = "div.average-price:not(.average-price--blue) p.numb"

// TestParseGasPrices checks aaaGeorgiaPage parses to 12/2/2026 and the state table's Current Avg. row (3.0141, 3.5125, 3.9528, 5.1298).
// Regular must not be the national 3.4961, and nothing may come from the Albany table. Edited copies of the page must fail with the right error.
func TestParseGasPrices(t *testing.T) {
	got, err := ParseGasPrices(strings.NewReader(aaaGeorgiaPage))
	if err != nil {
		t.Fatalf("ParseGasPrices: %v", err)
	}
	want := GasPrices{
		PriceDate: civil.Date{Year: 2026, Month: time.December, Day: 2},
		Regular:   3.0141,
		MidGrade:  3.5125,
		Premium:   3.9528,
		Diesel:    5.1298,
	}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got.Regular == 3.4961 {
		t.Error("regular is the national average")
	}
	if got.Regular == 2.9196 {
		t.Error("regular came from the Albany metro table")
	}

	broken := []struct {
		name    string
		old     string
		new     string
		wantErr error
	}{
		{"badge disagrees with table", "<td>$3.0141</td>", "<td>$3.0142</td>", ErrMismatch},
		{"columns reordered", "<th>Mid-Grade</th>\n                    <th>Premium</th>", "<th>Premium</th>\n                    <th>Mid-Grade</th>", ErrLayout},
		{"no state badge", "average-price average-price--blue", "average-price", ErrParse},
		{"no date in badge", "<span>Price as of<br>12/2/26</span>\n  </div>", "<span>Price as of</span>\n  </div>", ErrParse},
		{"price out of range", "<td>$5.1298</td>", "<td>$51.298</td>", ErrImplausible},
	}
	for _, tc := range broken {
		t.Run(tc.name, func(t *testing.T) {
			page := strings.Replace(aaaGeorgiaPage, tc.old, tc.new, 1)
			if page == aaaGeorgiaPage {
				t.Fatalf("edit %q not found in aaaGeorgiaPage", tc.old)
			}
			_, err := ParseGasPrices(strings.NewReader(page))
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// TestParsePrice checks "$" and whitespace stripping, 4-decimal precision, and rejection of empty, non-numeric, and out-of-range values.
func TestParsePrice(t *testing.T) {
	ok := []struct {
		in   string
		want float64
	}{
		{"$3.0141", 3.0141},
		{"\n      $3.0141              \n          ", 3.0141},
		{"$ 5.1298", 5.1298},
		{"3.5125", 3.5125},
		{"$1.0000", 1.0},
		{"$10.0000", 10.0},
	}
	for _, tc := range ok {
		got, err := parsePrice(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parsePrice(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}

	bad := []struct {
		in      string
		wantErr error
	}{
		{"", ErrParse},
		{"  $  ", ErrParse},
		{"$abc", ErrParse},
		{"$NaN", ErrParse},
		{"$Inf", ErrParse},
		{"$0.9999", ErrImplausible},
		{"$10.0001", ErrImplausible},
		{"$-3.01", ErrImplausible},
	}
	for _, tc := range bad {
		if _, err := parsePrice(tc.in); !errors.Is(err, tc.wantErr) {
			t.Errorf("parsePrice(%q) err = %v, want %v", tc.in, err, tc.wantErr)
		}
	}
}

// TestParsePriceDate checks it finds the date in "Price as of12/2/26" (the badge text, with no space after <br>) and rejects text with no valid date.
func TestParsePriceDate(t *testing.T) {
	ok := []struct {
		in   string
		want civil.Date
	}{
		{"Price as of12/2/26", civil.Date{Year: 2026, Month: time.December, Day: 2}},
		{"Price as of 1/15/27", civil.Date{Year: 2027, Month: time.January, Day: 15}},
		{"Today's AAA Georgia Avg.\n $3.0141 \nPrice as of\n12/31/26\n", civil.Date{Year: 2026, Month: time.December, Day: 31}},
	}
	for _, tc := range ok {
		got, err := parsePriceDate(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("parsePriceDate(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
	}

	for _, in := range []string{"", "Price as of", "Price as of 13/2/26", "Price as of 2/30/26", "Price as of 12/2/2026x"} {
		if _, err := parsePriceDate(in); !errors.Is(err, ErrParse) {
			t.Errorf("parsePriceDate(%q) err = %v, want ErrParse", in, err)
		}
	}
}

// TestIsChallengePage checks aaaGeorgiaPage with status 200 is not flagged even though it loads the /cdn-cgi/challenge-platform script,
// and that a response with the cf-mitigated: challenge header is flagged.
func TestIsChallengePage(t *testing.T) {
	page := []byte(aaaGeorgiaPage)
	if !strings.Contains(aaaGeorgiaPage, "/cdn-cgi/challenge-platform") {
		t.Fatal("aaaGeorgiaPage lost its Cloudflare beacon script")
	}
	if isChallengePage(http.StatusOK, http.Header{"Server": {"cloudflare"}}, page) {
		t.Error("normal page with Cloudflare beacon flagged as a challenge")
	}
	if !isChallengePage(http.StatusForbidden, http.Header{"Cf-Mitigated": {"challenge"}}, nil) {
		t.Error("cf-mitigated: challenge not flagged")
	}
	if !isChallengePage(http.StatusServiceUnavailable, http.Header{"Server": {"cloudflare"}}, nil) {
		t.Error("503 from Cloudflare not flagged")
	}
	if isChallengePage(http.StatusServiceUnavailable, http.Header{"Server": {"nginx"}}, nil) {
		t.Error("503 from origin flagged as a challenge; it should surface as a bad status")
	}
}

// TestScrapeLive fetches sourceURL once and checks the parsed result: all four grades are in the plausible range,
// regular differs from the national badge, mid-grade <= premium, and price_date is within 2 days of today.
func TestScrapeLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*httpTimeout)
	defer cancel()

	body, err := fetchPage(ctx, &http.Client{Timeout: httpTimeout}, sourceURL)
	if err != nil {
		t.Fatalf("fetchPage: %v\n%s", err, htmlSnippet(body, snippetBytes))
	}
	got, err := ParseGasPrices(strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("ParseGasPrices: %v\n%s", err, htmlSnippet(body, snippetBytes))
	}
	t.Logf("live: %+v", got)

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	national, err := parsePrice(doc.Find(nationalBadgeSelector).First().Text())
	if err != nil {
		t.Fatalf("national badge: %v", err)
	}
	if got.Regular == national {
		t.Errorf("regular %.4f equals the national average", got.Regular)
	}

	if got.MidGrade > got.Premium {
		t.Errorf("mid-grade %.4f > premium %.4f", got.MidGrade, got.Premium)
	}

	today := civil.DateOf(time.Now().In(easternTime(t)))
	if d := today.DaysSince(got.PriceDate); d < -1 || d > 2 {
		t.Errorf("price_date %s is %d days from today %s", got.PriceDate, d, today)
	}
}

// TestStoreLive creates the scratch dataset and table named by GCP_PROJECT_ID, BQ_DATASET and BQ_TABLE_TEST (from .env.local) if they are missing,
// calls InsertIfAbsent twice with one row, and checks the first call inserts and the second doesn't. It skips if any of them is unset.
// If the test created the dataset, it deletes it and everything in it when the test ends; a dataset that already existed is left alone.
func TestStoreLive(t *testing.T) {
	project, dataset, table := os.Getenv("GCP_PROJECT_ID"), os.Getenv("BQ_DATASET"), os.Getenv("BQ_TABLE_TEST")
	if project == "" || dataset == "" || table == "" {
		t.Skip("set GCP_PROJECT_ID, BQ_DATASET and BQ_TABLE_TEST (see .env.local) to run")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	store, err := NewStore(ctx, project, dataset, table)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })

	created, err := store.EnsureDataset(ctx)
	if err != nil {
		t.Fatalf("EnsureDataset: %v", err)
	}
	if created {
		// ctx is cancelled when the test function returns, before cleanups run, so use a fresh one.
		t.Cleanup(func() {
			cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
			defer ccancel()
			if err := store.bq.Dataset(dataset).DeleteWithContents(cctx); err != nil {
				t.Errorf("delete dataset %s.%s: %v", project, dataset, err)
			}
		})
	}

	if err := store.EnsureTable(ctx); err != nil {
		t.Fatalf("EnsureTable: %v", err)
	}

	row := newPriceRow(GasPrices{
		PriceDate: civil.Date{Year: 2000, Month: time.January, Day: 1},
		Regular:   3.0141,
		MidGrade:  3.5125,
		Premium:   3.9528,
		Diesel:    5.1298,
	}, "TEST", time.Now())

	// The scratch table keeps rows between runs, so clear this test's key first.
	deleteRow(ctx, t, store, row)

	inserted, err := store.InsertIfAbsent(ctx, row)
	if err != nil {
		t.Fatalf("first InsertIfAbsent: %v", err)
	}
	if !inserted {
		t.Error("first InsertIfAbsent did not insert")
	}

	inserted, err = store.InsertIfAbsent(ctx, row)
	if err != nil {
		t.Fatalf("second InsertIfAbsent: %v", err)
	}
	if inserted {
		t.Error("second InsertIfAbsent inserted a duplicate")
	}
}

// deleteRow removes every row with row's price_date and state from the store's table.
func deleteRow(ctx context.Context, t *testing.T, s *Store, row PriceRow) {
	t.Helper()
	q := s.bq.Query(fmt.Sprintf("DELETE FROM %s WHERE price_date = @price_date AND state = @state", s.qualified()))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "price_date", Value: row.PriceDate},
		{Name: "state", Value: row.State},
	}
	job, err := q.Run(ctx)
	if err != nil {
		t.Fatalf("delete test row: %v", err)
	}
	status, err := job.Wait(ctx)
	if err == nil {
		err = status.Err()
	}
	if err != nil {
		t.Fatalf("delete test row: %v", err)
	}
}

// easternTime loads America/New_York, where AAA dates its prices.
func easternTime(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load America/New_York: %v", err)
	}
	return loc
}
