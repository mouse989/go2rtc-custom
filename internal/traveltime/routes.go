package traveltime

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

// Route describes a named road segment to monitor.
type Route struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Origin      string `json:"origin"`              // "lat,lng"
	Destination string `json:"destination"`         // "lat,lng"
	Waypoints   string `json:"waypoints,omitempty"` // "lat,lng|lat,lng|..."
	// Region/RoadType are optional classification tags — "" means chưa
	// phân loại, same as every route created before these fields existed.
	// Region must be one of ListRegions() (see regions.go), RoadType one
	// of RoadTypes — validated in the HTTP handler (api.go), not here, so
	// createRoute/updateRoute themselves stay agnostic to what's "valid"
	// the same way they already are about every other field.
	Region   string `json:"region,omitempty"`
	RoadType string `json:"roadType,omitempty"`

	// Source: "" (tạo thủ công — every route saved before this field
	// existed) or RouteSourceGisAuto (sinh tự động từ một đối tượng GIS).
	// Auto-generated routes live in this SAME store as manual ones, so the
	// scheduler, logs, dashboards and the Config page treat them
	// identically; this only drives the "🤖 Tự tạo" badge.
	Source string `json:"source,omitempty"`
	// GisLayerID/GisFeatureID tie the route to one internal/gis Feature
	// ("khu vực") — its zone TTI is Σ duration / Σ base across every route
	// linked to it. Manual routes can be linked too.
	GisLayerID   string `json:"gisLayerId,omitempty"`
	GisFeatureID string `json:"gisFeatureId,omitempty"`
	// Direction: "" | RouteDirForward | RouteDirReverse — routing is
	// directional, so a two-way road needs one route per direction.
	Direction string `json:"direction,omitempty"`
	// GisGeomHash fingerprints the GIS feature's geometry (+ spacing) the
	// route was generated from — lets the UI warn "hình dạng GIS đã thay
	// đổi kể từ khi sinh tuyến" without auto-regenerating anything.
	GisGeomHash string `json:"gisGeomHash,omitempty"`
}

const (
	RouteSourceGisAuto = "gis_auto"
	RouteDirForward    = "forward"
	RouteDirReverse    = "reverse"
)

// routeLinkKeys are the JSON keys handleRoutes' PUT preserves from the
// stored route when the request body omits them — see mergeRouteLink.
var routeLinkKeys = []string{"source", "gisLayerId", "gisFeatureId", "direction", "gisGeomHash"}

// mergeRouteLink copies each GIS-link field from existing into upd unless
// the PUT body explicitly carried that key (present keys win, even ""
// — that's how a route gets unlinked). Without this, editing a route from
// any form that doesn't know these fields (an older admin.html, the
// tti-suggest page) would silently wipe its zone link, because PUT
// replaces the whole route.
func mergeRouteLink(upd, existing *Route, present map[string]bool) {
	if !present["source"] {
		upd.Source = existing.Source
	}
	if !present["gisLayerId"] {
		upd.GisLayerID = existing.GisLayerID
	}
	if !present["gisFeatureId"] {
		upd.GisFeatureID = existing.GisFeatureID
	}
	if !present["direction"] {
		upd.Direction = existing.Direction
	}
	if !present["gisGeomHash"] {
		upd.GisGeomHash = existing.GisGeomHash
	}
}

// routeLinkKeysPresent reports which routeLinkKeys a PUT body actually
// carried (regardless of value).
func routeLinkKeysPresent(body []byte) map[string]bool {
	var keys map[string]json.RawMessage
	_ = json.Unmarshal(body, &keys)
	present := make(map[string]bool, len(routeLinkKeys))
	for _, k := range routeLinkKeys {
		_, present[k] = keys[k]
	}
	return present
}

func getRoute(id string) (*Route, bool) {
	rstore.mu.RLock()
	defer rstore.mu.RUnlock()
	for _, r := range rstore.routes {
		if r.ID == id {
			cp := *r
			return &cp, true
		}
	}
	return nil, false
}

type routeStore struct {
	mu     sync.RWMutex
	path   string
	routes []*Route
}

var rstore *routeStore

func initRoutes(path string) {
	rstore = &routeStore{path: path}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &rstore.routes)
	}
	if rstore.routes == nil {
		rstore.routes = []*Route{}
	}
}

func listRoutes() []*Route {
	rstore.mu.RLock()
	defer rstore.mu.RUnlock()
	out := make([]*Route, len(rstore.routes))
	for i, r := range rstore.routes {
		cp := *r
		out[i] = &cp
	}
	return out
}

// ListRoutes is listRoutes' exported form — for other packages
// (internal/trafficinsight) that need each route's Region/RoadType to
// filter/group the city-wide TTI trend by it, called directly rather than
// through this package's own (admin-only) HTTP endpoint, same principle
// trafficinsight already follows for traffic.PersistentPointsInRange/
// incidents.List.
func ListRoutes() []*Route {
	return listRoutes()
}

// CreateRoute is createRoute's exported form — currently only used by
// internal/trafficinsight's own tests, which need routes with known
// IDs/Region/RoadType actually present in this package's store to verify
// the Region/RoadType filter end-to-end against ListRoutes() above
// (writeTravelTimeDay there writes raw log fixtures directly and has no
// other way to seed a matching route).
func CreateRoute(r *Route) (*Route, error) {
	return createRoute(r)
}

func createRoute(r *Route) (*Route, error) {
	rstore.mu.Lock()
	defer rstore.mu.Unlock()
	cp := *r
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	cp.ID = "r_" + hex.EncodeToString(b)
	rstore.routes = append(rstore.routes, &cp)
	if err := rstore.saveLocked(); err != nil {
		return nil, err
	}
	ret := cp
	return &ret, nil
}

func updateRoute(r *Route) error {
	rstore.mu.Lock()
	defer rstore.mu.Unlock()
	for i, e := range rstore.routes {
		if e.ID == r.ID {
			cp := *r
			rstore.routes[i] = &cp
			return rstore.saveLocked()
		}
	}
	return fmt.Errorf("route %q not found", r.ID)
}

func reorderRoutes(ids []string) error {
	rstore.mu.Lock()
	defer rstore.mu.Unlock()
	idx := make(map[string]*Route, len(rstore.routes))
	for _, r := range rstore.routes {
		idx[r.ID] = r
	}
	seen := make(map[string]bool)
	ordered := make([]*Route, 0, len(rstore.routes))
	for _, id := range ids {
		if r, ok := idx[id]; ok && !seen[id] {
			ordered = append(ordered, r)
			seen[id] = true
		}
	}
	for _, r := range rstore.routes {
		if !seen[r.ID] {
			ordered = append(ordered, r)
		}
	}
	rstore.routes = ordered
	return rstore.saveLocked()
}

func deleteRoute(id string) error {
	rstore.mu.Lock()
	defer rstore.mu.Unlock()
	for i, r := range rstore.routes {
		if r.ID == id {
			rstore.routes = append(rstore.routes[:i], rstore.routes[i+1:]...)
			return rstore.saveLocked()
		}
	}
	return fmt.Errorf("route %q not found", id)
}

func (s *routeStore) saveLocked() error {
	data, err := json.MarshalIndent(s.routes, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(s.path, data, 0644)
}
