package traffic

import (
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/gis"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

func leg(i int, fromLng, toLng float64, dur, base int) traveltime.RouteLegStat {
	return traveltime.RouteLegStat{LegIndex: i, FromLat: 10.8, FromLng: fromLng, ToLat: 10.8, ToLng: toLng,
		LengthM: 330, DurationSec: dur, BaseSec: base, TTI: float64(dur) / float64(base)}
}

func TestGisRoutingLegsPerLegTTIMatrixAndTimeline(t *testing.T) {
	ensureTravelTimeInit(t)
	ensureGisInit(t)

	layer := &gis.Layer{Name: "legs layer"}
	if err := gis.CreateLayer(layer); err != nil {
		t.Fatal(err)
	}
	zone := &gis.Feature{LayerID: layer.ID, Label: "Tuyến L", Kind: gis.FeatureKindSegment,
		Line: [][2]float64{{106.700, 10.8}, {106.706, 10.8}}, RadiusM: 50}
	if err := gis.CreateFeature(zone); err != nil {
		t.Fatal(err)
	}
	r, err := traveltime.CreateRoute(&traveltime.Route{Name: "L thuận", Origin: "10.8,106.700", Waypoints: "10.8,106.703",
		Destination: "10.8,106.706", GisLayerID: layer.ID, GisFeatureID: zone.ID, Direction: traveltime.RouteDirForward})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	t1, t2 := now.Add(-2*time.Hour), now.Add(-1*time.Hour)
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(traveltime.RecordRouteLegs(r.ID, r.Name, t1, []traveltime.RouteLegStat{leg(0, 106.700, 106.703, 100, 100), leg(1, 106.703, 106.706, 300, 100)}))
	must(traveltime.RecordRouteLegs(r.ID, r.Name, t2, []traveltime.RouteLegStat{leg(0, 106.700, 106.703, 120, 100), leg(1, 106.703, 106.706, 250, 100)}))
	// A reading from before the route's points were edited — must not count.
	must(traveltime.RecordRouteLegs(r.ID, r.Name, t2, []traveltime.RouteLegStat{leg(0, 106.690, 106.703, 900, 100)}))

	from, to := now.Add(-24*time.Hour), now
	legs, err := computeGisRoutingLegs(layer.ID, "", from, to, 0)
	if err != nil {
		t.Fatalf("computeGisRoutingLegs: %v", err)
	}
	if len(legs) != 2 {
		t.Fatalf("expected the route's 2 current legs, got %d", len(legs))
	}
	l0, l1 := legs[0], legs[1]
	if l0.LegIndex != 0 || l0.MeasureCount != 2 || l0.TTI != 1.1 || l0.CongestedCount != 0 || l0.LOSLabel == "" {
		t.Errorf("leg 0 = %+v, want 2 readings, TTI 1.1 (stale-geometry reading excluded)", *l0)
	}
	if l1.MeasureCount != 2 || l1.TTI != 2.75 || l1.CongestedCount != 2 || l1.LastSeenAt == "" || l1.LegCount != 2 {
		t.Errorf("leg 1 = %+v, want TTI 2.75, 2 congested", *l1)
	}
	if l1.FeatureID != zone.ID || l1.RouteName != r.Name || l1.LengthM != 330 {
		t.Errorf("leg 1 identity/length = %+v", *l1)
	}

	m, err := computeGisRoutingLegMatrix(layer.ID, zone.ID, from, to, 0)
	if err != nil {
		t.Fatalf("computeGisRoutingLegMatrix: %v", err)
	}
	if len(m.Legs) != 2 || len(m.SlotLabels) != 48 {
		t.Fatalf("matrix: %d legs, %d slots", len(m.Legs), len(m.SlotLabels))
	}
	sum := func(xs []int) (n int) {
		for _, x := range xs {
			n += x
		}
		return
	}
	row := m.Legs[1]
	if sum(row.SlotReadings) != 2 || sum(row.DayReadings) != 2 {
		t.Errorf("leg 1 matrix readings: slots %d, days %d, want 2/2", sum(row.SlotReadings), sum(row.DayReadings))
	}
	slot1 := t1.In(vnLocation).Hour()*2 + t1.In(vnLocation).Minute()/30
	if row.SlotTTI[slot1] != 3.0 {
		t.Errorf("leg 1 TTI in t1's slot = %v, want 3.0", row.SlotTTI[slot1])
	}

	tl, err := computeGisRoutingTimeline(layer.ID, zone.ID, r.ID, 1, from, to, 0)
	if err != nil {
		t.Fatalf("leg timeline: %v", err)
	}
	total, congested := 0, 0
	for _, s := range tl.Slots {
		total += s.ReadingCount
		congested += s.Count
	}
	if total != 2 || congested != 2 || tl.Label != "L thuận — chặng 2/2" {
		t.Errorf("leg timeline: %d readings, %d congested, label %q", total, congested, tl.Label)
	}
	if _, err := computeGisRoutingTimeline(layer.ID, zone.ID, r.ID, 5, from, to, 0); err == nil {
		t.Error("a leg index past the route's last leg must be rejected")
	}
	if _, err := computeGisRoutingTimeline(layer.ID, zone.ID, "", 0, from, to, 0); err == nil {
		t.Error("legIndex without routeId must be rejected")
	}
}
