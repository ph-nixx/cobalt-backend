package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
)

// fakeRoutesAPI serves computeRoutes, recording each request's waypoints. It rejects any request that has a place ID in rejectPlaceID, like Routes does for an unknown ID.
type fakeRoutesAPI struct {
	mu            sync.Mutex
	requests      []routesRequest
	rejectPlaceID string
}

func (f *fakeRoutesAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req routesRequest
	body, _ := io.ReadAll(r.Body)
	if err := json.Unmarshal(body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()

	if f.rejectPlaceID != "" && (req.Origin.PlaceID == f.rejectPlaceID || req.Destination.PlaceID == f.rejectPlaceID) {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"code":400,"message":"Place ID is invalid.","status":"INVALID_ARGUMENT"}}`)
		return
	}
	io.WriteString(w, `{"routes":[{"distanceMeters":160934,"duration":"5400s"}]}`) // 100 miles, 90 minutes
}

// newFakeMaps returns a MapsClient pointed at api.
func newFakeMaps(t *testing.T, api *fakeRoutesAPI) *MapsClient {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	m := NewMapsClient("test-key", srv.Client())
	m.url = srv.URL
	return m
}

// Each end is sent as a placeId when it has one and as an address otherwise, never both.
func TestDriveSendsPlaceIDOrAddress(t *testing.T) {
	api := &fakeRoutesAPI{}
	m := newFakeMaps(t, api)

	miles, minutes, err := m.Drive(t.Context(),
		Place{PlaceID: "ChIJ-pickup", Address: "ATL airport"},
		Place{Address: "1 Lake Oconee Trail, Greensboro, GA"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if int(miles+0.5) != 100 || minutes != 90 {
		t.Errorf("got %.2f miles, %.0f minutes, want 100 and 90", miles, minutes)
	}
	got := api.requests[0]
	if got.Origin != (routesWaypoint{PlaceID: "ChIJ-pickup"}) {
		t.Errorf("origin = %+v, want only the place ID", got.Origin)
	}
	if got.Destination != (routesWaypoint{Address: "1 Lake Oconee Trail, Greensboro, GA"}) {
		t.Errorf("destination = %+v, want only the address", got.Destination)
	}
}

// webhookAppWithRoute is an App whose warehouse returns route for any submission and whose maps client calls api.
func webhookAppWithRoute(t *testing.T, route Route, api *fakeRoutesAPI) *App {
	t.Helper()
	app := newTestApp(testConfig(), nil)
	app.log = slog.New(slog.DiscardHandler)
	app.store = &fakeWarehouse{route: &route}
	app.maps = newFakeMaps(t, api)
	return app
}

// paidEventFor is a validated PAID event whose invoice references submissionID.
func paidEventFor(submissionID string) PaypalEvent {
	return PaypalEvent{
		ID:         "WH-TEST",
		CreateTime: time.Now(),
		Resource: EventResource{Invoice: Invoice{
			ID:     "INV2-TEST",
			Status: "PAID",
			Detail: Detail{InvoiceNumber: "1", Reference: submissionID},
			Amount: Amount{CurrencyCode: "USD", Value: "100.00"},
		}},
	}
}

// With valid place IDs the route is computed once, by place ID.
func TestConversionRoutesByPlaceID(t *testing.T) {
	api := &fakeRoutesAPI{}
	app := webhookAppWithRoute(t, Route{Pickup: "ATL", PickupPlaceID: "ChIJ-a", Dropoff: "Reynolds", DropoffPlaceID: "ChIJ-b"}, api)

	row := app.buildConversion(t.Context(), paidEventFor("6f1c5a52-6f4c-4f2e-9a43-2b1f3d1c1a10"))
	if !row.Miles.Valid || !row.Minutes.Valid {
		t.Fatalf("miles/minutes = %v/%v, want both set", row.Miles, row.Minutes)
	}
	if len(api.requests) != 1 {
		t.Fatalf("routes calls = %d, want 1", len(api.requests))
	}
	if r := api.requests[0]; r.Origin.PlaceID != "ChIJ-a" || r.Destination.PlaceID != "ChIJ-b" {
		t.Errorf("request = %+v, want both ends by place ID", r)
	}
}

// When Routes rejects a place ID, the conversion is routed again by address text and still gets miles and minutes.
func TestConversionFallsBackToAddressWhenPlaceIDFails(t *testing.T) {
	api := &fakeRoutesAPI{rejectPlaceID: "ChIJ-retired"}
	app := webhookAppWithRoute(t, Route{Pickup: "ATL airport", PickupPlaceID: "ChIJ-retired", Dropoff: "Reynolds Lake Oconee", DropoffPlaceID: "ChIJ-b"}, api)

	row := app.buildConversion(t.Context(), paidEventFor("6f1c5a52-6f4c-4f2e-9a43-2b1f3d1c1a10"))
	if !row.Miles.Valid || !row.Minutes.Valid {
		t.Fatalf("miles/minutes = %v/%v, want both set by the fallback", row.Miles, row.Minutes)
	}
	if len(api.requests) != 2 {
		t.Fatalf("routes calls = %d, want 2 (place IDs, then addresses)", len(api.requests))
	}
	retry := api.requests[1]
	if retry.Origin != (routesWaypoint{Address: "ATL airport"}) || retry.Destination != (routesWaypoint{Address: "Reynolds Lake Oconee"}) {
		t.Errorf("retry = %+v, want both ends by address only", retry)
	}
}

// Without place IDs there is nothing to fall back from: one address call, and a failure leaves miles and minutes null.
func TestConversionWithoutPlaceIDsDoesNotRetry(t *testing.T) {
	api := &fakeRoutesAPI{}
	app := webhookAppWithRoute(t, Route{Pickup: "ATL airport", Dropoff: "Reynolds Lake Oconee"}, api)
	app.maps.url = "http://127.0.0.1:1" // nothing listens here, so the only call fails

	row := app.buildConversion(t.Context(), paidEventFor("6f1c5a52-6f4c-4f2e-9a43-2b1f3d1c1a10"))
	if row.Miles.Valid || row.Minutes.Valid {
		t.Errorf("miles/minutes = %v/%v, want null after a failed call", row.Miles, row.Minutes)
	}
	if len(api.requests) != 0 {
		t.Errorf("fake API calls = %d, want 0", len(api.requests))
	}
}

// The conversion keeps the invoice's billing email and phone, which may belong to a company rather than the booker.
func TestConversionHasBillingContact(t *testing.T) {
	app := webhookAppWithRoute(t, Route{Pickup: "ATL", Dropoff: "Reynolds"}, &fakeRoutesAPI{})
	e := paidEventFor("6f1c5a52-6f4c-4f2e-9a43-2b1f3d1c1a10")
	e.Resource.Invoice.PrimaryRecipients = []PrimaryRecipient{
		{BillingInfo: BillingInfo{EmailAddress: "  "}},
		{BillingInfo: BillingInfo{
			EmailAddress: " ap@acme-corp.example ",
			Phones:       []invoicePhone{{CountryCode: "1", NationalNumber: "4045550100"}},
		}},
	}
	row := app.buildConversion(t.Context(), e)
	if row.Email != (bigquery.NullString{StringVal: "ap@acme-corp.example", Valid: true}) {
		t.Errorf("email = %v, want the first non-blank billing email, trimmed", row.Email)
	}
	if row.Phone != (bigquery.NullString{StringVal: "+14045550100", Valid: true}) {
		t.Errorf("phone = %v, want +14045550100", row.Phone)
	}

	none := app.buildConversion(t.Context(), paidEventFor("6f1c5a52-6f4c-4f2e-9a43-2b1f3d1c1a10"))
	if none.Email.Valid || none.Phone.Valid {
		t.Errorf("email/phone = %v/%v, want null for an invoice without billing contact", none.Email, none.Phone)
	}
}
