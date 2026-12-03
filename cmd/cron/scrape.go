package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/PuerkitoBio/goquery"
)

const (
	minPlausiblePrice = 1.0
	maxPlausiblePrice = 10.0
	snippetBytes      = 2048    // how much raw HTML to log when parsing fails
	maxBodyBytes      = 5 << 20 // the AAA page is ~200KB; anything far larger is not the page
	priceTolerance    = 0.00005 // half of the last of AAA's 4 decimal places
)

// Selectors for the AAA state page. div.average-price alone matches the NATIONAL badge first; always use the --blue (state) variant.
const (
	stateBadgeSelector = "div.average-price--blue"
	badgePriceSelector = "p.numb"
	gradesTableSel     = "table.table-mob"
	currentAvgLabel    = "Current Avg."
)

// gradesHeader is the expected header row of the state grades table, after the empty first cell. The metro tables use "Mid" instead.
var gradesHeader = []string{"Regular", "Mid-Grade", "Premium", "Diesel"}

// priceDateRe finds M/D/YY in badge text, which comes out as "Price as of12/2/26" because <br> adds no space.
var priceDateRe = regexp.MustCompile(`(?:^|\D)(\d{1,2}/\d{1,2}/\d{2})(?:\D|$)`)

var (
	// ErrChallenge means the response was a Cloudflare (or similar) bot challenge, not the price page.
	ErrChallenge = errors.New("aaa: received bot challenge page instead of prices")
	// ErrBadStatus means AAA answered with a non-200 status.
	ErrBadStatus = errors.New("aaa: unexpected HTTP status")
	// ErrParse means the page did not contain the expected structure or values.
	ErrParse = errors.New("aaa: could not parse gas prices")
	// ErrImplausible means a parsed price was outside [minPlausiblePrice, maxPlausiblePrice].
	ErrImplausible = errors.New("aaa: price outside plausible range")
	// ErrMismatch means the state badge's regular price disagreed with the table's Current Avg. regular price.
	ErrMismatch = errors.New("aaa: badge regular price does not match table")
	// ErrLayout means the grades table's header row no longer matches gradesHeader.
	ErrLayout = errors.New("aaa: grades table layout changed")
)

// GasPrices is one day's validated state averages, in dollars per gallon at full (4-decimal) precision.
type GasPrices struct {
	PriceDate civil.Date // the "Price as of" date from the state badge, not the run date
	Regular   float64
	MidGrade  float64
	Premium   float64
	Diesel    float64
}

// badge is what the state's div.average-price--blue holds.
type badge struct {
	Regular   float64
	PriceDate civil.Date
}

// gradeRow is the "Current Avg." row of the first table.table-mob, in column order.
type gradeRow struct {
	Regular  float64
	MidGrade float64
	Premium  float64
	Diesel   float64
}

// fetchPage makes exactly one GET to url with the job's User-Agent and returns the body, failing on non-200 or a challenge page.
// On those failures it still returns the body so the caller can log a snippet.
func fetchPage(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("aaa: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("aaa: GET %s: %w", url, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, fmt.Errorf("aaa: read body: %w", err)
	}

	if isChallengePage(resp.StatusCode, resp.Header, body) {
		return body, fmt.Errorf("%w (status %d, cf-ray %q)", ErrChallenge, resp.StatusCode, resp.Header.Get("Cf-Ray"))
	}
	if resp.StatusCode != http.StatusOK {
		return body, fmt.Errorf("%w: %d %s", ErrBadStatus, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return body, nil
}

// isChallengePage reports whether a response is a Cloudflare challenge. It ignores the /cdn-cgi/challenge-platform script, which normal pages also load.
func isChallengePage(status int, header http.Header, body []byte) bool {
	if strings.EqualFold(header.Get("Cf-Mitigated"), "challenge") {
		return true
	}
	fromCloudflare := strings.Contains(strings.ToLower(header.Get("Server")), "cloudflare")
	if fromCloudflare && (status == http.StatusForbidden || status == http.StatusServiceUnavailable) {
		return true
	}
	return bytes.Contains(bytes.ToLower(body), []byte("<title>just a moment"))
}

// ParseGasPrices extracts and validates Georgia's averages from an AAA state page, cross-checking the badge against the table.
func ParseGasPrices(r io.Reader) (GasPrices, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return GasPrices{}, fmt.Errorf("%w: read HTML: %v", ErrParse, err)
	}

	b, err := parseStateBadge(doc)
	if err != nil {
		return GasPrices{}, err
	}
	row, err := parseCurrentAvgRow(doc)
	if err != nil {
		return GasPrices{}, err
	}
	if math.Abs(b.Regular-row.Regular) > priceTolerance {
		return GasPrices{}, fmt.Errorf("%w: badge %.4f, table %.4f", ErrMismatch, b.Regular, row.Regular)
	}

	return GasPrices{
		PriceDate: b.PriceDate,
		Regular:   row.Regular,
		MidGrade:  row.MidGrade,
		Premium:   row.Premium,
		Diesel:    row.Diesel,
	}, nil
}

// parseStateBadge reads the regular price and "Price as of" date from the state (blue) badge.
func parseStateBadge(doc *goquery.Document) (badge, error) {
	sel := doc.Find(stateBadgeSelector)
	if sel.Length() != 1 {
		return badge{}, fmt.Errorf("%w: want 1 %q, found %d", ErrParse, stateBadgeSelector, sel.Length())
	}

	numb := sel.Find(badgePriceSelector)
	if numb.Length() != 1 {
		return badge{}, fmt.Errorf("%w: want 1 %q in state badge, found %d", ErrParse, badgePriceSelector, numb.Length())
	}
	regular, err := parsePrice(numb.Text())
	if err != nil {
		return badge{}, fmt.Errorf("state badge price: %w", err)
	}

	date, err := parsePriceDate(sel.Text())
	if err != nil {
		return badge{}, fmt.Errorf("state badge date: %w", err)
	}
	return badge{Regular: regular, PriceDate: date}, nil
}

// parseCurrentAvgRow checks the first table.table-mob's header against gradesHeader, then reads the four prices from its "Current Avg." row.
func parseCurrentAvgRow(doc *goquery.Document) (gradeRow, error) {
	table := doc.Find(gradesTableSel).First()
	if table.Length() == 0 {
		return gradeRow{}, fmt.Errorf("%w: no %q", ErrParse, gradesTableSel)
	}

	var header []string
	table.Find("thead th").Each(func(_ int, th *goquery.Selection) {
		header = append(header, strings.TrimSpace(th.Text()))
	})
	if len(header) != len(gradesHeader)+1 || header[0] != "" {
		return gradeRow{}, fmt.Errorf("%w: header %q", ErrLayout, header)
	}
	for i, want := range gradesHeader {
		if header[i+1] != want {
			return gradeRow{}, fmt.Errorf("%w: header %q, want %q after the label column", ErrLayout, header, gradesHeader)
		}
	}

	var cells []string
	found := 0
	table.Find("tbody tr").Each(func(_ int, tr *goquery.Selection) {
		tds := tr.Find("td")
		if strings.TrimSpace(tds.First().Text()) != currentAvgLabel {
			return
		}
		found++
		cells = cells[:0]
		tds.Each(func(_ int, td *goquery.Selection) {
			cells = append(cells, td.Text())
		})
	})
	if found != 1 {
		return gradeRow{}, fmt.Errorf("%w: want 1 %q row, found %d", ErrParse, currentAvgLabel, found)
	}
	if len(cells) < len(gradesHeader)+1 {
		return gradeRow{}, fmt.Errorf("%w: %q row has %d cells, want %d", ErrParse, currentAvgLabel, len(cells), len(gradesHeader)+1)
	}

	prices := make([]float64, len(gradesHeader))
	for i, name := range gradesHeader {
		p, err := parsePrice(cells[i+1])
		if err != nil {
			return gradeRow{}, fmt.Errorf("%s %s: %w", currentAvgLabel, name, err)
		}
		prices[i] = p
	}
	return gradeRow{Regular: prices[0], MidGrade: prices[1], Premium: prices[2], Diesel: prices[3]}, nil
}

// parsePrice turns text like " $3.0141 " into a float and checks it is within the plausible range.
func parsePrice(s string) (float64, error) {
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "$"))
	if t == "" {
		return 0, fmt.Errorf("%w: empty price", ErrParse)
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%w: price %q is not a number", ErrParse, s)
	}
	if v < minPlausiblePrice || v > maxPlausiblePrice {
		return 0, fmt.Errorf("%w: %.4f not in [%.2f, %.2f]", ErrImplausible, v, minPlausiblePrice, maxPlausiblePrice)
	}
	return v, nil
}

// parsePriceDate finds an M/D/YY date in the badge text (e.g. "Price as of12/2/26") and turns it into a civil.Date.
func parsePriceDate(s string) (civil.Date, error) {
	sub := priceDateRe.FindStringSubmatch(s)
	if sub == nil {
		return civil.Date{}, fmt.Errorf("%w: no M/D/YY date in %q", ErrParse, strings.Join(strings.Fields(s), " "))
	}
	m := sub[1]
	t, err := time.Parse("1/2/06", m)
	if err != nil {
		return civil.Date{}, fmt.Errorf("%w: date %q: %v", ErrParse, m, err)
	}
	return civil.DateOf(t), nil
}

// htmlSnippet returns up to n bytes of body as a string, for logging when parsing fails.
func htmlSnippet(body []byte, n int) string {
	if len(body) > n {
		body = body[:n]
	}
	return strings.ToValidUTF8(string(body), "")
}
