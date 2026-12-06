package traveltime

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestParseLatLng(t *testing.T) {
	cases := []struct {
		in      string
		wantLat float64
		wantLng float64
	}{
		{"10.77,106.70", 10.77, 106.70},
		{" 10.77 , 106.70 ", 10.77, 106.70},
		{"10.776530,106.700981", 10.776530, 106.700981},
		{"not-a-point", 0, 0},
		{"", 0, 0},
		{"10.77", 0, 0}, // missing lng
	}
	for _, c := range cases {
		lat, lng := parseLatLng(c.in)
		if lat != c.wantLat || lng != c.wantLng {
			t.Errorf("parseLatLng(%q) = (%v, %v), want (%v, %v)", c.in, lat, lng, c.wantLat, c.wantLng)
		}
	}
}

func TestRoundTTI(t *testing.T) {
	cases := []struct {
		in, want float64
	}{
		{1.0, 1.0},
		{1.005, 1.0}, // rounds to nearest .01, not up blindly
		{1.236, 1.24},
		{1.234, 1.23},
		{2.0, 2.0},
	}
	for _, c := range cases {
		if got := roundTTI(c.in); got != c.want {
			t.Errorf("roundTTI(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestGetRouteStatsFetchesLegsInParallelAndKeepsOrder(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	prev := fetchSegmentFn
	t.Cleanup(func() { fetchSegmentFn = prev })
	fetchSegmentFn = func(ctx context.Context, _ *http.Client, _, origin, dest string) (*vietmapSegResp, error) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		lat, _ := parseLatLng(origin) // leg i starts at lat i → distinct, checkable values
		v := &vietmapSegResp{}
		v.Distance.Value = 100 * (int(lat) + 1)
		v.Duration.Value = 20
		v.BaseDuration.Value = 10
		return v, nil
	}

	r := &Route{Origin: "0,106", Waypoints: "1,106|2,106|3,106|4,106|5,106", Destination: "6,106"}
	stats, legs, err := getRouteStats(context.Background(), nil, "k", r)
	if err != nil {
		t.Fatal(err)
	}
	if len(legs) != 6 {
		t.Fatalf("legs = %d, want 6", len(legs))
	}
	for i, l := range legs {
		if l.LegIndex != i || l.LengthM != 100*(i+1) || l.FromLat != float64(i) {
			t.Errorf("leg %d out of order or wrong: %+v", i, l)
		}
	}
	if stats.LengthM != 2100 || stats.TTI != 2 {
		t.Errorf("aggregate = %+v", stats)
	}
	if maxInFlight < 2 || maxInFlight > legConcurrency {
		t.Errorf("max legs in flight = %d, want parallel but <= %d", maxInFlight, legConcurrency)
	}

	// One failing leg fails the whole route.
	fetchSegmentFn = func(ctx context.Context, _ *http.Client, _, origin, _ string) (*vietmapSegResp, error) {
		if origin == "3,106" {
			return nil, errors.New("boom")
		}
		v := &vietmapSegResp{}
		v.BaseDuration.Value = 10
		return v, nil
	}
	if _, _, err := getRouteStats(context.Background(), nil, "k", r); err == nil {
		t.Error("expected an error when one leg fails")
	}
}
