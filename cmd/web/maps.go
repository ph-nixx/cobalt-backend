package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const (
	routesAPIURL    = "https://routes.googleapis.com/directions/v2:computeRoutes"
	routesFieldMask = "routes.distanceMeters,routes.duration"
	routesTimeout   = 5 * time.Second
	metersPerMile   = 1609.344
)

// errNoRoute means the Routes API found no driving route between the two addresses.
var errNoRoute = errors.New("no driving route found")

// MapsClient asks the Google Routes API for the driving distance and time between two addresses.
type MapsClient struct {
	apiKey string
	url    string
	http   *http.Client
}

// routesRequest is the computeRoutes request body.
type routesRequest struct {
	Origin      routesWaypoint `json:"origin"`
	Destination routesWaypoint `json:"destination"`
	TravelMode  string         `json:"travelMode"` // "DRIVE"
}

// routesWaypoint is one end of a computeRoutes request: a place ID, or a free-text address the Routes API geocodes. Exactly one is set.
type routesWaypoint struct {
	PlaceID string `json:"placeId,omitempty"`
	Address string `json:"address,omitempty"`
}

// Place is one end of a trip: the Google place ID the customer picked, if any, and the address text as typed or shown.
type Place struct {
	PlaceID string
	Address string
}

// waypoint routes p by place ID when it has one, since that pins Google's own arrival point; otherwise by address.
func (p Place) waypoint() routesWaypoint {
	if p.PlaceID != "" {
		return routesWaypoint{PlaceID: p.PlaceID}
	}
	return routesWaypoint{Address: p.Address}
}

// routesResponse is the part of the computeRoutes response selected by routesFieldMask.
type routesResponse struct {
	Routes []struct {
		DistanceMeters int    `json:"distanceMeters"`
		Duration       string `json:"duration"` // e.g. "1234s"
	} `json:"routes"`
}

// NewMapsClient returns a MapsClient that authenticates with apiKey.
func NewMapsClient(apiKey string, client *http.Client) *MapsClient {
	return &MapsClient{apiKey: apiKey, url: routesAPIURL, http: client}
}

// Drive returns the miles and minutes of the first driving route from origin to destination, each routed by place ID when it has one.
func (m *MapsClient) Drive(ctx context.Context, origin, destination Place) (miles, minutes float64, err error) {
	ctx, cancel := context.WithTimeout(ctx, routesTimeout)
	defer cancel()

	payload, err := json.Marshal(routesRequest{
		Origin:      origin.waypoint(),
		Destination: destination.waypoint(),
		TravelMode:  "DRIVE",
	})
	if err != nil {
		return 0, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.url, bytes.NewReader(payload))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", m.apiKey)
	req.Header.Set("X-Goog-FieldMask", routesFieldMask)

	resp, err := m.http.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, 0, err
	}
	if resp.StatusCode/100 != 2 {
		return 0, 0, fmt.Errorf("routes api status %d: %s", resp.StatusCode, raw)
	}

	var body routesResponse
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0, 0, fmt.Errorf("decode routes response: %w", err)
	}
	if len(body.Routes) == 0 {
		return 0, 0, errNoRoute
	}
	d, err := time.ParseDuration(body.Routes[0].Duration)
	if err != nil {
		return 0, 0, fmt.Errorf("parse route duration: %w", err)
	}
	return float64(body.Routes[0].DistanceMeters) / metersPerMile, d.Minutes(), nil
}
