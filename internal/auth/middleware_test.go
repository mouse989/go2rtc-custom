package auth

import "testing"

// TestUserCanAccessPathMapRoute is a regression test: map.html's "🛣 Theo
// tuyến" tool is gated client-side by canMapRoute() (AllowMapRoute), but
// userCanAccessPath had no matching server-side allow for
// /api/vietmap/route — every viewer request 403'd regardless of the flag,
// since the path sat in neither viewerDefaultPaths nor
// tabExtraPaths[TabMap] (no such key existed). Admin never hit this,
// because the role check short-circuits above it.
func TestUserCanAccessPathMapRoute(t *testing.T) {
	gated := &User{Role: RoleViewer, AllowMapRoute: true}
	if !userCanAccessPath(gated, "/api/vietmap/route?point=10.1,106.1&point=10.2,106.2") {
		t.Fatal("a viewer with AllowMapRoute should reach /api/vietmap/route")
	}
	ungated := &User{Role: RoleViewer, AllowMapRoute: false}
	if userCanAccessPath(ungated, "/api/vietmap/route?point=10.1,106.1&point=10.2,106.2") {
		t.Fatal("a viewer without AllowMapRoute must not reach /api/vietmap/route")
	}
}

// TestUserCanAccessPathMapTrafficFlow mirrors
// TestUserCanAccessPathMapRoute above — added at the same time as
// AllowMapTrafficFlow itself specifically so this permission never ships
// with the "frontend gate exists, server-side allow forgotten" bug that
// AllowMapRoute shipped with.
func TestUserCanAccessPathMapTrafficFlow(t *testing.T) {
	gated := &User{Role: RoleViewer, AllowMapTrafficFlow: true}
	if !userCanAccessPath(gated, "/api/trafficflow/latest") {
		t.Fatal("a viewer with AllowMapTrafficFlow should reach /api/trafficflow/latest")
	}
	ungated := &User{Role: RoleViewer, AllowMapTrafficFlow: false}
	if userCanAccessPath(ungated, "/api/trafficflow/latest") {
		t.Fatal("a viewer without AllowMapTrafficFlow must not reach /api/trafficflow/latest")
	}
}

// TestUserCanAccessPathDashboardRoute: the Dashboard's travel-time route
// detail map draws the real road-following path via /api/vietmap/route —
// same endpoint as map.html's "🛣 Theo tuyến" tool, but a Dashboard viewer
// needs it regardless of whether they also have the separate AllowMapRoute
// flag (see tabExtraPaths[TabDashboard]'s own comment).
func TestUserCanAccessPathDashboardRoute(t *testing.T) {
	dashViewer := &User{Role: RoleViewer, Tabs: []string{TabDashboard}, AllowMapRoute: false}
	if !userCanAccessPath(dashViewer, "/api/vietmap/route?point=10.1,106.1&point=10.2,106.2") {
		t.Fatal("a viewer with the Dashboard tab should reach /api/vietmap/route even without AllowMapRoute")
	}
	noDash := &User{Role: RoleViewer, Tabs: []string{TabMap}, AllowMapRoute: false}
	if userCanAccessPath(noDash, "/api/vietmap/route?point=10.1,106.1&point=10.2,106.2") {
		t.Fatal("a viewer without the Dashboard tab and without AllowMapRoute must not reach /api/vietmap/route")
	}
}

// TestUserCanAccessPathDashboardTrafficData: Dashboard 02's persistent-jam-
// point KPI reads historical scan files via /api/traffic/data, which is
// otherwise admin-only (requireTrafficAccess gates config/start/stop/scan/
// status/logs). A Dashboard-tab viewer must reach /api/traffic/data without
// needing the separate admin role, same shape as /api/vietmap/route above.
func TestUserCanAccessPathDashboardTrafficData(t *testing.T) {
	dashViewer := &User{Role: RoleViewer, Tabs: []string{TabDashboard}}
	if !userCanAccessPath(dashViewer, "/api/traffic/data?file=2026-10-15.json") {
		t.Fatal("a viewer with the Dashboard tab should reach /api/traffic/data")
	}
	noDash := &User{Role: RoleViewer, Tabs: []string{TabMap}}
	if userCanAccessPath(noDash, "/api/traffic/data?file=2026-10-15.json") {
		t.Fatal("a viewer without the Dashboard tab must not reach /api/traffic/data")
	}
	// requireTrafficAccess (admin-only) must remain in force for the
	// control-plane handlers even for a Dashboard-tab viewer.
	if userCanAccessPath(dashViewer, "/api/traffic/start") {
		t.Fatal("a non-admin Dashboard viewer must not reach /api/traffic/start")
	}
}

// TestUserCanAccessPathDashboardTrafficFlowHourly: Dashboard 02's "Lưu
// lượng phương tiện" module reads /api/trafficflow/hourly, which is
// intentionally NOT gated by AllowMapTrafficFlow (that flag is specific to
// map.html's traffic-flow layer) — a Dashboard-tab viewer must reach it on
// the Dashboard tab alone, mirroring /api/traffic/data above.
func TestUserCanAccessPathDashboardTrafficFlowHourly(t *testing.T) {
	dashViewer := &User{Role: RoleViewer, Tabs: []string{TabDashboard}, AllowMapTrafficFlow: false}
	if !userCanAccessPath(dashViewer, "/api/trafficflow/hourly?date=2026-10-15") {
		t.Fatal("a viewer with the Dashboard tab should reach /api/trafficflow/hourly even without AllowMapTrafficFlow")
	}
	noDash := &User{Role: RoleViewer, Tabs: []string{TabMap}, AllowMapTrafficFlow: false}
	if userCanAccessPath(noDash, "/api/trafficflow/hourly?date=2026-10-15") {
		t.Fatal("a viewer without the Dashboard tab and without AllowMapTrafficFlow must not reach /api/trafficflow/hourly")
	}
}

// TestUserCanAccessPathDashboard2IsIndependentOfDashboard: TabDashboard2
// (dashboard2.html) is a separate grant from TabDashboard (dashboard.html)
// — an admin may hand either out without the other — but reaches the exact
// same backend paths. Catches the same "server-side allow forgotten"
// mistake AllowMapRoute originally shipped with, now for the new tab.
func TestUserCanAccessPathDashboard2IsIndependentOfDashboard(t *testing.T) {
	d2Only := &User{Role: RoleViewer, Tabs: []string{TabDashboard2}}
	for _, p := range []string{"/api/dashboard/summary", "/api/traffic/data?file=2026-10-15.json", "/api/trafficflow/hourly", "/api/traveltime/forecast"} {
		if !userCanAccessPath(d2Only, p) {
			t.Fatalf("a viewer with only TabDashboard2 should reach %s", p)
		}
	}
	neither := &User{Role: RoleViewer, Tabs: []string{TabMap}}
	if userCanAccessPath(neither, "/api/dashboard/summary") {
		t.Fatal("a viewer with neither TabDashboard nor TabDashboard2 must not reach /api/dashboard/summary")
	}
}

// TestUserCanAccessPathDashboard3IsIndependentOfDashboard2 mirrors
// TestUserCanAccessPathDashboard2IsIndependentOfDashboard above, one grant
// further: TabDashboard3 (dashboard3.html) is its own permission, separate
// from both TabDashboard and TabDashboard2, even though it reads the same
// backend paths today.
func TestUserCanAccessPathDashboard3IsIndependentOfDashboard2(t *testing.T) {
	d3Only := &User{Role: RoleViewer, Tabs: []string{TabDashboard3}}
	for _, p := range []string{"/api/dashboard/summary", "/api/traffic/data?file=2026-10-15.json", "/api/trafficflow/hourly", "/api/traveltime/forecast"} {
		if !userCanAccessPath(d3Only, p) {
			t.Fatalf("a viewer with only TabDashboard3 should reach %s", p)
		}
	}
	d2Only := &User{Role: RoleViewer, Tabs: []string{TabDashboard2}}
	if userCanAccessPath(d2Only, "/api/dashboard/summary") == false {
		t.Fatal("sanity check: TabDashboard2 should still reach /api/dashboard/summary on its own")
	}
	neither := &User{Role: RoleViewer, Tabs: []string{TabMap}}
	if userCanAccessPath(neither, "/api/dashboard/summary") {
		t.Fatal("a viewer with none of TabDashboard/TabDashboard2/TabDashboard3 must not reach /api/dashboard/summary")
	}
}

// TestUserCanAccessPathAIAnalyze mirrors TestUserCanAccessPathMapRoute
// above, for the AI Analyze feature's own permission.
func TestUserCanAccessPathAIAnalyze(t *testing.T) {
	gated := &User{Role: RoleViewer, AllowAIAnalyze: true}
	for _, p := range []string{"/api/ai-analyze/model", "/api/ai-analyze/model/meta"} {
		if !userCanAccessPath(gated, p) {
			t.Fatalf("a viewer with AllowAIAnalyze should reach %s", p)
		}
	}
	ungated := &User{Role: RoleViewer, AllowAIAnalyze: false}
	if userCanAccessPath(ungated, "/api/ai-analyze/model") {
		t.Fatal("a viewer without AllowAIAnalyze must not reach /api/ai-analyze/model")
	}

	// AllowAIWatch alone (no AllowAIAnalyze) must also reach the same
	// endpoints — both buttons read the same published model.
	watchOnly := &User{Role: RoleViewer, AllowAIWatch: true}
	if !userCanAccessPath(watchOnly, "/api/ai-analyze/model") {
		t.Fatal("a viewer with AllowAIWatch (but not AllowAIAnalyze) should reach /api/ai-analyze/model")
	}
	neitherFlag := &User{Role: RoleViewer}
	if userCanAccessPath(neitherFlag, "/api/ai-analyze/model") {
		t.Fatal("a viewer with neither AllowAIAnalyze nor AllowAIWatch must not reach /api/ai-analyze/model")
	}
}

// The read-only open API authenticates by X-API-Key inside its own handlers,
// so the JWT middleware must let /api/open/v1/* through — and nothing broader.
func TestOpenAPIPathsArePublicToTheJWTMiddleware(t *testing.T) {
	for _, p := range []string{"/api/open/v1/incidents", "/api/open/v1/jam-points", "/api/open/v1/tti-routes", "/api/open/v1/ping"} {
		if !isPublicPath(p) {
			t.Errorf("%s should be public", p)
		}
	}
	for _, p := range []string{"/api/open", "/api/open/v2/incidents", "/api/incidents", "/api/openx/v1/incidents"} {
		if isPublicPath(p) {
			t.Errorf("%s must not be public", p)
		}
	}
}

// The "API mở" guide behind the API Docs page is for users holding that tab —
// not public, and not for viewers without it.
func TestOpenDocsPathBelongsToTheAPIDocsTab(t *testing.T) {
	found := false
	for _, p := range tabExtraPaths[TabAPIDocs] {
		if p == "/api/open-docs" {
			found = true
		}
	}
	if !found {
		t.Error("/api/open-docs must be allowed for the api_docs tab")
	}
	if isPublicPath("/api/open-docs") {
		t.Error("/api/open-docs must require login")
	}
	for tab, paths := range tabExtraPaths {
		if tab == TabAPIDocs {
			continue
		}
		for _, p := range paths {
			if p == "/api/open-docs" {
				t.Errorf("tab %s unexpectedly grants /api/open-docs", tab)
			}
		}
	}
}
