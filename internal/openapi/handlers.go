package openapi

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AlexxIT/go2rtc/internal/auth"
	"github.com/AlexxIT/go2rtc/internal/incidents"
	"github.com/AlexxIT/go2rtc/internal/traffic"
	"github.com/AlexxIT/go2rtc/internal/trafficmetrics"
	"github.com/AlexxIT/go2rtc/internal/traveltime"
)

// ── incidents ────────────────────────────────────────────────────────

type incidentDTO struct {
	ID                  string   `json:"id"`
	Time                string   `json:"time"`
	Category            string   `json:"category"`
	Severity            int      `json:"severity,omitempty"` // 1-4, absent = not set
	Content             string   `json:"content"`
	Unit                string   `json:"unit"`
	Location            string   `json:"location,omitempty"`
	Note                string   `json:"note,omitempty"`
	Lat                 *float64 `json:"lat,omitempty"`
	Lng                 *float64 `json:"lng,omitempty"`
	CongestionRiskPoint bool     `json:"congestion_risk_point,omitempty"`
	TimeSlot            string   `json:"time_slot,omitempty"`
	Status              string   `json:"status"` // "open" | "resolved"
	EndTime             string   `json:"end_time,omitempty"`
	// DurationMin: minutes from Time to EndTime, only when the end was really recorded by a person (absent
	// for open incidents and for old incidents closed by a one-off backfill). OpenMinutes: for open
	// incidents, minutes elapsed so far.
	DurationMin *float64 `json:"duration_min,omitempty"`
	OpenMinutes *float64 `json:"open_min,omitempty"`
}

func toIncidentDTO(in *incidents.Incident) incidentDTO {
	d := incidentDTO{
		ID: in.ID, Time: in.Time.In(vnLocation).Format(time.RFC3339), Category: in.Category, Severity: in.Severity,
		Content: in.Content, Unit: in.Unit, Location: in.Location, Note: in.Note,
		CongestionRiskPoint: in.CongestionRiskPoint, TimeSlot: in.TimeSlot, Status: "open",
	}
	if in.Lat != 0 || in.Lng != 0 {
		lat, lng := in.Lat, in.Lng
		d.Lat, d.Lng = &lat, &lng
	}
	if in.EndTime != nil {
		d.Status = "resolved"
		d.EndTime = in.EndTime.In(vnLocation).Format(time.RFC3339)
	}
	d.DurationMin, d.OpenMinutes = in.DurationMin, in.OpenMin
	return d
}

// GET /api/open/v1/incidents?from=&to=[&category=&unit=][&limit=&offset=]
// GET /api/open/v1/incidents?live=1   — every incident not yet resolved
func handleIncidents(w http.ResponseWriter, r *http.Request, _ *auth.Integration) {
	win, perr := parseWindow(r, 366)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	limit, offset, perr := parsePaging(r)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	q := r.URL.Query()
	var list []*incidents.Incident
	var total int
	var err error
	if win.live {
		list, err = incidents.ListOpen()
		total = len(list)
		if err == nil {
			s, e := page(total, limit, offset)
			list = list[s:e]
		}
	} else {
		list, total, err = incidents.ListRange(win.from, win.to, q.Get("category"), q.Get("unit"), limit, offset)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	data := make([]incidentDTO, 0, len(list))
	for _, in := range list {
		data = append(data, toIncidentDTO(in))
	}
	writeJSON(w, newEnvelope(win, total, len(data), limit, offset, data))
}

// ── jam-factor points ────────────────────────────────────────────────

// GET /api/open/v1/jam-points?from=&to=[&type=persistent|filtered&min_jf=][&limit=&offset=]
// GET /api/open/v1/jam-points?live=1  — the most recent scan
//
// One item per scan ({scanned_at, points[]}); limit/offset page over scans.
func handleJamPoints(w http.ResponseWriter, r *http.Request, _ *auth.Integration) {
	win, perr := parseWindow(r, maxRangeDays)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	limit, offset, perr := parsePaging(r)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	q := r.URL.Query()
	kind := traffic.JamKindPersistent
	switch strings.ToLower(q.Get("type")) {
	case "", traffic.JamKindPersistent:
	case traffic.JamKindFiltered:
		kind = traffic.JamKindFiltered
	default:
		badRequest(w, &paramError{"invalid_type", "type must be persistent or filtered"})
		return
	}
	var minJF float64
	if s := q.Get("min_jf"); s != "" {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || v < 0 || v > 10 {
			badRequest(w, &paramError{"invalid_min_jf", "min_jf must be a number from 0 to 10"})
			return
		}
		minJF = v
	}

	var scans []traffic.OpenJamScan
	if win.live {
		s, err := traffic.LatestJamScan(kind, minJF)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		scans = []traffic.OpenJamScan{}
		if s != nil {
			scans = append(scans, *s)
		}
	} else {
		var err error
		if scans, err = traffic.JamScansInRange(win.from, win.to, kind, minJF); err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
	}
	total := len(scans)
	s, e := page(total, limit, offset)
	writeJSON(w, newEnvelope(win, total, e-s, limit, offset, scans[s:e]))
}

// ── TTI routes ───────────────────────────────────────────────────────

type ttiRouteDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Origin       string `json:"origin"`
	Destination  string `json:"destination"`
	Waypoints    string `json:"waypoints,omitempty"`
	GisLayerID   string `json:"gis_layer_id,omitempty"`
	GisFeatureID string `json:"gis_feature_id,omitempty"`
	Direction    string `json:"direction,omitempty"`
}

type ttiMeasurementDTO struct {
	Timestamp   string  `json:"timestamp"`
	RouteID     string  `json:"route_id"`
	RouteName   string  `json:"route_name"`
	LengthM     int     `json:"length_m"`
	DurationSec int     `json:"duration_sec"`
	BaseSec     int     `json:"base_sec"`
	DelaySec    int     `json:"delay_sec"`
	TTI         float64 `json:"tti"`
	LOS         string  `json:"los"` // A–F per the platform's configured TTI levels
}

// GET /api/open/v1/tti-routes?from=&to=[&route_id=][&limit=&offset=]
// GET /api/open/v1/tti-routes?live=1[&route_id=]  — each route's latest measurement
//
// data = measurements (oldest first in range mode); routes = metadata of the
// routes concerned.
func handleTTIRoutes(w http.ResponseWriter, r *http.Request, _ *auth.Integration) {
	win, perr := parseWindow(r, maxRangeDays)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	limit, offset, perr := parsePaging(r)
	if perr != nil {
		badRequest(w, perr)
		return
	}
	routeID := r.URL.Query().Get("route_id")

	var entries []traveltime.LogEntry
	var err error
	if win.live {
		entries, err = traveltime.LatestPerRoute(7)
		if routeID != "" {
			kept := entries[:0]
			for _, e := range entries {
				if e.RouteID == routeID {
					kept = append(kept, e)
				}
			}
			entries = kept
		}
	} else {
		entries, err = traveltime.LogsInRange(win.from, win.to, routeID)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}

	levels := trafficmetrics.GetConfig().LOSLevels
	total := len(entries)
	s, e := page(total, limit, offset)
	data := make([]ttiMeasurementDTO, 0, e-s)
	for _, m := range entries[s:e] {
		ts := m.Timestamp
		if t, err := time.Parse(time.RFC3339, m.Timestamp); err == nil {
			ts = t.In(vnLocation).Format(time.RFC3339)
		}
		data = append(data, ttiMeasurementDTO{
			Timestamp: ts, RouteID: m.RouteID, RouteName: m.RouteName, LengthM: m.LengthM,
			DurationSec: m.DurationSec, BaseSec: m.BaseSec, DelaySec: m.DelaySec, TTI: m.TTI,
			LOS: trafficmetrics.ClassifyLOS(m.TTI, levels).Label,
		})
	}

	routes := []ttiRouteDTO{}
	for _, rt := range traveltime.ListRoutes() {
		if routeID != "" && rt.ID != routeID {
			continue
		}
		routes = append(routes, ttiRouteDTO{
			ID: rt.ID, Name: rt.Name, Origin: rt.Origin, Destination: rt.Destination, Waypoints: rt.Waypoints,
			GisLayerID: rt.GisLayerID, GisFeatureID: rt.GisFeatureID, Direction: rt.Direction,
		})
	}
	env := newEnvelope(win, total, len(data), limit, offset, data)
	env.Routes = routes
	writeJSON(w, env)
}
