package auth

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/apilog"
)

// ── Presence tracking ──────────────────────────────────────────────
// JWT auth is stateless, so "online users" is approximated by recording
// the last authenticated request per user (username key).

type presenceInfo struct {
	LastSeen   time.Time
	RemoteAddr string // client IP (X-Forwarded-For preferred, else RemoteAddr host)
	UserAgent  string
}

var (
	presenceMu sync.Mutex
	presence   = map[string]presenceInfo{}
)

func touchPresence(r *http.Request, username string) {
	// Prefer the leftmost X-Forwarded-For address (closest to real client).
	ip := r.RemoteAddr
	if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
		ip = strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
	} else if h, _, err := net.SplitHostPort(ip); err == nil {
		ip = h
	}
	presenceMu.Lock()
	presence[username] = presenceInfo{
		LastSeen:   time.Now(),
		RemoteAddr: ip,
		UserAgent:  r.Header.Get("User-Agent"),
	}
	presenceMu.Unlock()
}

// ActiveUsers returns the number of distinct users who made an
// authenticated request within the given window (e.g. 5 minutes).
func ActiveUsers(window time.Duration) int {
	cutoff := time.Now().Add(-window)
	presenceMu.Lock()
	defer presenceMu.Unlock()
	n := 0
	for u, info := range presence {
		if info.LastSeen.After(cutoff) {
			n++
		} else if time.Since(info.LastSeen) > 24*time.Hour {
			delete(presence, u) // garbage-collect stale entries
		}
	}
	return n
}

// ActiveUserDetail holds per-user presence info for the activity API.
type ActiveUserDetail struct {
	Username    string `json:"username"`
	Role        string `json:"role"`
	LastSeenSec int64  `json:"last_seen_sec"` // seconds since last request
	RemoteAddr  string `json:"remote_addr"`   // client IP
	UserAgent   string `json:"user_agent"`
}

// ActiveUserDetails returns details for all users seen within window.
func ActiveUserDetails(window time.Duration) []ActiveUserDetail {
	cutoff := time.Now().Add(-window)
	now := time.Now()
	presenceMu.Lock()
	defer presenceMu.Unlock()
	var out []ActiveUserDetail
	for username, info := range presence {
		if !info.LastSeen.After(cutoff) {
			continue
		}
		role := RoleViewer
		if u, ok := GetUser(username); ok {
			role = u.Role
		}
		out = append(out, ActiveUserDetail{
			Username:    username,
			Role:        role,
			LastSeenSec: int64(now.Sub(info.LastSeen).Seconds()),
			RemoteAddr:  info.RemoteAddr,
			UserAgent:   info.UserAgent,
		})
	}
	// sort: most recently active first
	for i := 0; i < len(out)-1; i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].LastSeenSec < out[i].LastSeenSec {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// Middleware wraps an http.Handler with JWT auth + permission checks.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Geo-block (see geoblock.go) runs before anything else, including
		// public/static paths — a request from outside Vietnam should never
		// reach even the login page while the feature is enabled. A
		// private/loopback/CGNAT address (LAN, VPN, this server's own
		// loopback calls) is always exempt, and the whole check is a no-op
		// unless an admin has turned it on.
		if !geoBlockAllows(clientIP(r)) {
			apilog.SetReason(r.Context(), "bị chặn theo quốc gia (geo-block)")
			respondGeoBlocked(w, r)
			return
		}

		// Allow public paths (login, logout) and static files without auth
		if isPublicPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// Allow internal loopback requests from the counting module
		if isInternalRequest(r) {
			apilog.Skip(r.Context()) // the server talking to itself, not an API caller
			next.ServeHTTP(w, r)
			return
		}

		token := extractToken(r)
		if token == "" {
			apilog.SetReason(r.Context(), "không có token")
			respondUnauthorized(w, r)
			return
		}

		claims, err := parseTokenClaims(token)
		if err != nil {
			if claims != nil { // genuine signature, just expired: we know whose it was
				apilog.SetUser(r.Context(), claims.Username)
				apilog.SetReason(r.Context(), "token hết hạn")
			} else {
				apilog.SetReason(r.Context(), "token không hợp lệ")
			}
			respondUnauthorized(w, r)
			return
		}

		user, ok := GetUser(claims.Username)
		if !ok || !user.Enabled {
			apilog.SetUser(r.Context(), claims.Username)
			if !ok {
				apilog.SetReason(r.Context(), "tài khoản không còn tồn tại")
			} else {
				apilog.SetReason(r.Context(), "tài khoản bị vô hiệu hóa")
			}
			respondUnauthorized(w, r)
			return
		}
		apilog.SetUser(r.Context(), user.Username)

		// A user who must still set their own password can only reach the
		// handful of endpoints needed to do that (or to give up and log
		// out) — everything else, including admin's own default access,
		// is blocked until they change it.
		if user.MustChangePassword && !mustChangePasswordAllowedPaths[r.URL.Path] {
			apilog.SetReason(r.Context(), "phải đổi mật khẩu trước")
			http.Error(w, "password change required", http.StatusForbidden)
			return
		}

		// Check path permission
		if !userCanAccessPath(user, r.URL.Path) {
			apilog.SetReason(r.Context(), "không có quyền truy cập đường dẫn này")
			onUnauthorizedAccess(user.Username, clientIP(r), r.URL.Path)
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// Step-up device-binding check: a path may be permission-allowed
		// above yet still require a verified device for this particular
		// user (see device_binding.go's scope catalog + User.DeviceBindingScopes).
		// Admins are never gated — same convention as every other
		// permission check in this function.
		if user.Role != RoleAdmin {
			if scope := deviceScopeForPath(r.URL.Path); scope != "" && user.RequiresDeviceBindingFor(scope) {
				if !requestHasVerifiedDevice(r, user.Username) {
					apilog.SetReason(r.Context(), "cần xác minh thiết bị ("+scope+")")
					respondDeviceVerificationRequired(w, scope)
					return
				}
			}
		}

		touchPresence(r, user.Username)

		ctx := context.WithValue(r.Context(), userContextKey, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// UserFromContext retrieves the authenticated user from a request context.
func UserFromContext(ctx context.Context) (*User, bool) {
	u, ok := ctx.Value(userContextKey).(*User)
	return u, ok
}

// CanAccessStream reports whether the user in ctx may view streamName.
func CanAccessStream(ctx context.Context, streamName string) bool {
	u, ok := UserFromContext(ctx)
	if !ok {
		return false
	}
	return UserCanAccessStream(u, streamName)
}

// CanAccessStreamRequest reports whether r may view streamName. Unlike
// CanAccessStream, it also honors the same internal-loopback bypass as
// Middleware (X-Internal: counting from 127.0.0.1/::1) — such requests never
// go through Middleware, so r.Context() carries no user — used by go2rtc's
// own counting/snapshot subsystem to fetch a keyframe from the loopback API.
func CanAccessStreamRequest(r *http.Request, streamName string) bool {
	if isInternalRequest(r) {
		return true
	}
	if CanAccessStream(r.Context(), streamName) {
		return true
	}
	if u, ok := UserFromContext(r.Context()); ok {
		onUnauthorizedAccess(u.Username, clientIP(r), "stream:"+streamName)
	}
	return false
}

// UserCanAccessStream reports whether u may view streamName, given u directly
// rather than via a request context (e.g. for non-HTTP protocols like RTSP).
func UserCanAccessStream(u *User, streamName string) bool {
	if u == nil {
		return false
	}
	if u.Role == RoleAdmin {
		return true
	}
	// Explicit per-camera grant, or membership in one of the user's
	// assigned regions ("địa bàn") — see regions.go.
	if slices.Contains(u.Streams, streamName) {
		return true
	}
	return userStreamInAnyRegion(u, streamName)
}

// HasTab reports whether the user in ctx has the given tab permission.
func HasTab(ctx context.Context, tab string) bool {
	u, ok := UserFromContext(ctx)
	if !ok {
		return false
	}
	return slices.Contains(u.EffectiveTabs(), tab)
}

// tabExtraPaths maps tab keys to API paths accessible only to users with that tab.
// These are checked in addition to viewerDefaultPaths.
var tabExtraPaths = map[string][]string{
	TabMonitor: {"/api/system/stats"},
	// /api/vietmap/route here (not just under AllowMapRoute below) is for
	// the Dashboard's travel-time route detail map, which draws the real
	// road-following path for the route's own admin-configured origin/
	// waypoints/destination — a Dashboard viewer needs this regardless of
	// whether they also have map.html's separate "🛣 Theo tuyến" (free-form
	// route-building) permission; the two features use the same proxy but
	// are otherwise unrelated.
	TabDashboard: {"/api/dashboard", "/api/heatmap-cfg", "/api/traveltime/appearance", "/api/traveltime/forecast", "/api/vietmap/route", "/api/traffic/data", "/api/trafficflow/hourly"},
	// TabDashboard2 is a separate grant from TabDashboard (Dashboard 02 is a
	// different page an admin may want to hand out independently of the
	// original Dashboard) — same extra-path list since it reads the exact
	// same backend data, just under its own permission.
	TabDashboard2: {"/api/dashboard", "/api/heatmap-cfg", "/api/traveltime/appearance", "/api/traveltime/forecast", "/api/vietmap/route", "/api/traffic/data", "/api/trafficflow/hourly"},
	// TabDashboard3 is a separate grant again, independent of both
	// TabDashboard and TabDashboard2 (Dashboard 03 started as a trimmed
	// clone of Dashboard 02 but is expected to grow its own content later,
	// for a possibly different audience) — same extra-path list for now
	// since today it reads the exact same backend data.
	TabDashboard3: {"/api/dashboard", "/api/heatmap-cfg", "/api/traveltime/appearance", "/api/traveltime/forecast", "/api/vietmap/route", "/api/traffic/data", "/api/trafficflow/hourly"},
	TabLog:        {"/api/log"},
	// The "API mở" guide shown on the API Docs page (internal/openapi/docs.go).
	TabAPIDocs:   {"/api/open-docs"},
	TabConfig:    {"/api/config", "/api/restart"},
	TabCounting:  {"/api/counting"},
	TabIncidents: {"/api/incidents"},
	// /api/traveltime/appearance here too: the "Top 10 tuyến đường" panel
	// colors its TTI bars by the same admin-configured tiers Dashboard/
	// Dashboard 02 use, and this is a read of a shared display config
	// (handler itself is "any logged-in user"), not Dashboard-specific data.
	TabTrafficInsight: {"/api/trafficinsight", "/api/traveltime/appearance"},
	// /api/flowcapture/* is a thin, read-only passthrough onto
	// internal/traffic's flow_capture_db.go (flowcapture_page_api.go) —
	// separate from /api/traffic/flow-capture/* (admin-only, the Traffic
	// Monitor tool's own viewer) for the same reason TabTrafficInsight gets
	// its own paths above.
	TabFlowCapture: {"/api/flowcapture"},
	// requireSubAdmin (api_subadmin.go) does the real per-action gating
	// (SubAdminCan* flags + SubAdminManagedUsers membership) — this entry
	// only gets a sub admin account past the outer path check, same as
	// every other tab here.
	TabSubAdmin: {"/api/subadmin"},
	// /api/heatmap-replay/points (internal/traffic) is the "load a time
	// range straight from the database" option on /heatmap-replay.html —
	// same PersistentPointsInRange data the admin-only "Xuất điểm
	// Persistent (CSV)" tool's /api/traffic/persistent-export already
	// serves, just open to any viewer holding this tab instead of
	// requireTrafficAccess's hard admin-only check.
	TabHeatmapReplay: {"/api/heatmap-replay"},
	// /tti-suggest.html's own API (hotspot list) plus the three
	// internal/traveltime endpoints its "draw a new route" tool needs:
	// /api/traveltime/routes (list for the "already tracked" overlay, and
	// POST to save a new one — handleRoutes itself still restricts
	// PUT/DELETE of an EXISTING route to the admin role, see
	// requireAdminOrTtiSuggest), /api/traveltime/route-regions (GET only,
	// to populate the optional "Khu vực" tag on a new route — same
	// handler, PUT still admin-only), and /api/vietmap/route (the road-
	// snapping preview, same proxy TabDashboard/TabDashboard2/
	// TabDashboard3 already unlock above for their own route-detail map).
	TabTtiSuggest: {"/api/tti-suggest", "/api/traveltime/routes", "/api/traveltime/route-regions", "/api/vietmap/route"},
	// /api/thong-ke is this page's own API (internal/traffic/gis_stats_api.go).
	// /api/gis/data here too (read-only layer+feature list, same path
	// map.html's own "Dữ liệu GIS" menu reads) — this page needs it to
	// populate its own "Lọc theo layer GIS" dropdown and draw each zone on
	// its map, regardless of whether this user also holds the separate
	// AllowMapGIS flag; internal/gis/api.go's own requireGISViewer accepts
	// either. Nothing under /api/gis/layers (layer/feature CRUD) is listed
	// here — this tab is read-only, same as every other GIS viewer.
	TabThongKe: {"/api/thong-ke", "/api/gis/data", "/api/jamhist"},
}

func extractToken(r *http.Request) string {
	// 1. Authorization: Bearer <token>  (regular HTTP requests)
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	// 2. Cookie (set by login handler)
	if cookie, err := r.Cookie("go2rtc_token"); err == nil {
		return cookie.Value
	}
	// 3. ?token= query param  ← used by WebSocket, MJPEG <img>, HLS <video> etc.
	//    WebSocket JS cannot set Authorization headers, so token must be in URL.
	return r.URL.Query().Get("token")
}

func userCanAccessPath(u *User, path string) bool {
	if u.Role == RoleAdmin {
		return true
	}
	// Use user-specific allow list if defined, otherwise use role defaults
	allowed := u.AllowPaths
	if len(allowed) == 0 {
		allowed = viewerDefaultPaths
	}
	for _, p := range allowed {
		if strings.HasPrefix(path, p) {
			return true
		}
	}
	// Check tab-specific extra paths
	for _, tab := range u.EffectiveTabs() {
		for _, p := range tabExtraPaths[tab] {
			if strings.HasPrefix(path, p) {
				return true
			}
		}
	}
	// Station data access for map users with station permissions.
	// These paths are accessible without the "counting" tab — only map tab
	// + allow_view_stations or allow_config_stations is required.
	if u.AllowViewStations || u.AllowConfigStations {
		for _, p := range []string{"/api/counting/stations", "/api/counting/station-types", "/api/counting/summary", "/api/counting/rolling15", "/api/counting/data", "/api/counting/export-csv"} {
			if strings.HasPrefix(path, p) {
				return true
			}
		}
	}
	if u.AllowConfigStations {
		if strings.HasPrefix(path, "/api/counting/cameras") {
			return true
		}
	}
	// Monitor sub-permissions
	if slices.Contains(u.EffectiveTabs(), TabMonitor) {
		if u.AllowMonitorStreaming {
			if strings.HasPrefix(path, "/api/system/activity") {
				return true
			}
		}
		if u.AllowMonitorSnapshot {
			// Covers both /api/proxy/snapshot-stats and /api/proxy/snapshot-ping
			// (the on-demand per-camera reachability check in the detail view).
			if strings.HasPrefix(path, "/api/proxy/snapshot") {
				return true
			}
		}
		if u.AllowMonitorDevices {
			if strings.HasPrefix(path, "/api/device-stats") {
				return true
			}
		}
		if u.AllowMonitorWorkers {
			if strings.HasPrefix(path, "/api/workers/status") {
				return true
			}
		}
	}
	if u.AllowTrafficLive {
		if strings.HasPrefix(path, "/api/traffic-live/") {
			return true
		}
	}
	// 🧊 3D mode: real-height building tiles (internal/buildings3d). The handlers re-check the
	// flag; the admin-only config/build/data endpoints re-check the role.
	if u.AllowMap3D {
		if strings.HasPrefix(path, "/api/buildings3d/status") || strings.HasPrefix(path, "/api/buildings3d/tile") {
			return true
		}
	}
	// AllowMapRoute gates map.html's "🛣 Theo tuyến" tool client-side
	// (canMapRoute() hides the button), but that was never matched by a
	// server-side allow — /api/vietmap/route sat in neither
	// viewerDefaultPaths nor tabExtraPaths[TabMap] (no such key exists),
	// so every viewer request 403'd regardless of this flag. Admin never
	// hit this path (role check short-circuits above), which is why only
	// non-admin users saw it.
	if u.AllowMapRoute {
		if strings.HasPrefix(path, "/api/vietmap/route") {
			return true
		}
	}
	if u.AllowPTZ {
		if strings.HasPrefix(path, "/api/ptz/") {
			return true
		}
	}
	if u.AllowMapAIEvents {
		// /api/aievent/omnia/v1/push (the inbound webhook) is intentionally
		// NOT covered here — it's listed in isPublicPath below and does its
		// own API-key auth (see internal/aievent), never a user permission.
		if strings.HasPrefix(path, "/api/aievent/active") || strings.HasPrefix(path, "/api/aievent/image") {
			return true
		}
	}
	if u.AllowAIAnalyze || u.AllowAIWatch {
		// GET /api/ai-analyze/model(/meta) is what these flags are actually
		// for — AI ANALYZE and Watch both read the same published model, so
		// either flag alone is enough to reach it; POST .../publish and PUT
		// /api/ai-analyze/model also match this prefix but are separately
		// re-gated to admin-only INSIDE internal/aianalyze/api.go's own
		// handlers (requireAdmin) — same double-gate convention as the rest
		// of this codebase, not a hole.
		if strings.HasPrefix(path, "/api/ai-analyze/") {
			return true
		}
	}
	if u.AllowMapTrafficFlow {
		// /api/trafficdata/hawkwise/v1/flow-push (the inbound webhook) is
		// intentionally NOT covered here, same reasoning as
		// /api/aievent/omnia/v1/push above — it's in isPublicPath and does
		// its own API-key auth (see internal/trafficflow).
		if strings.HasPrefix(path, "/api/trafficflow/latest") {
			return true
		}
	}
	if u.AllowMapGIS {
		// Layer/feature CRUD under /api/gis/layers stays admin-only —
		// enforced INSIDE internal/gis/api.go (requireGISAdmin on
		// everything except GET .../icon, which requireGISViewer allows
		// any GIS viewer), not here. This outer gate only needs to let the
		// request THROUGH to that handler; listing the prefix does not
		// itself grant write access. Before /api/gis/layers had any entry
		// here, GET .../layers/{id}/icon 403'd before ever reaching that
		// handler's own correct check — invisible as an error
		// (map.loadImage() just silently fails), so a non-admin GIS viewer
		// saw only the buffer-zone area for a layer with a captured KMZ
		// icon, never the actual icon, while an admin viewing the same
		// layer saw it fine.
		// /api/regions is listed here too — map.html's "📂 Dữ liệu GIS"
		// menu shows region boundaries (🗺 Địa bàn) alongside internal/gis
		// layers via one Promise.all, and this gate blocking /api/regions
		// outright (it used to have no entry anywhere in this function)
		// 403'd that whole call for every non-admin GIS viewer regardless
		// of what regionsHandler's own internal check allowed — see
		// api_regions.go, which still keeps writes (POST/PUT/DELETE)
		// admin-only itself.
		if strings.HasPrefix(path, "/api/gis/data") || strings.HasPrefix(path, "/api/regions") || strings.HasPrefix(path, "/api/gis/layers") {
			return true
		}
	}
	return false
}

// isInternalRequest reports whether r is go2rtc's own counting/snapshot
// subsystem calling its loopback API. A request that passed through a
// reverse proxy on this machine (e.g. the standalone HTTPS proxy) also
// arrives from 127.0.0.1, so anything carrying forwarding headers is never
// treated as internal — otherwise an outside client could send
// "X-Internal: counting" through the proxy and skip authentication.
func isInternalRequest(r *http.Request) bool {
	if r.Header.Get("X-Internal") != "counting" || !isLoopback(r.RemoteAddr) {
		return false
	}
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip", "Forwarded", "Via"} {
		if r.Header.Get(h) != "" {
			return false
		}
	}
	return true
}

func isLoopback(remoteAddr string) bool {
	h := remoteAddr
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		h = host
	}
	return h == "127.0.0.1" || h == "::1"
}

// mustChangePasswordAllowedPaths are reachable even while User.MustChangePassword
// is set. /api/auth/login and /api/auth/logout need no entry here — they're
// already in isPublicPath, checked before a user is even resolved.
var mustChangePasswordAllowedPaths = map[string]bool{
	"/api/auth/me":              true,
	"/api/auth/change-password": true,
}

func isPublicPath(path string) bool {
	// Explicit public API endpoints (no auth required)
	public := []string{
		"/api/auth/login",
		"/api/auth/logout",
		// Inbound push from an external AI detection system (OMNIA today —
		// see docs/omnia-integration-api-spec.md). There is no go2rtc user
		// on the other end of this call, so it can't go through the normal
		// JWT check at all; it authenticates itself via X-API-Key against
		// the Integration store (internal/auth/integrations.go) instead,
		// entirely inside the handler — see internal/aievent's push handler.
		"/api/aievent/omnia/v1/push",
		// Inbound push from Hawkwise's Advanced Traffic Density product
		// (see docs/hawkwise-flow-integration-plan.md) — same reasoning as
		// the OMNIA push above: no go2rtc user on the other end, auth is
		// X-API-Key against the Integration store inside the handler itself
		// (internal/trafficflow's push handler).
		"/api/trafficdata/hawkwise/v1/flow-push",
	}
	for _, p := range public {
		if path == p {
			return true
		}
	}
	// Read-only open API for other systems (internal/openapi): there is no
	// go2rtc user on the other end, each handler authenticates its caller by
	// X-API-Key against the Integration store itself.
	if strings.HasPrefix(path, "/api/open/v1/") {
		return true
	}
	// Everything that is NOT under /api/ is a static file — served without auth.
	// The Go binary embeds www/*.html, www/*.js, www/*.css etc.
	return !strings.HasPrefix(path, "/api/")
}

// requestHasVerifiedDevice reports whether r carries a still-valid
// device-verified cookie (see webauthn.go) for username.
func requestHasVerifiedDevice(r *http.Request, username string) bool {
	cookie, err := r.Cookie(deviceVerifiedCookieName)
	if err != nil {
		return false
	}
	return verifyDeviceVerifiedToken(cookie.Value, username)
}

// respondDeviceVerificationRequired returns 403 with a machine-readable
// error code the frontend recognizes to trigger the WebAuthn step-up
// ceremony (POST /api/auth/webauthn/verify/begin then /finish) rather than
// just showing a generic "forbidden" message.
func respondDeviceVerificationRequired(w http.ResponseWriter, scope string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "device_verification_required",
		"scope": scope,
	})
}

// respondUnauthorized returns 401. For WebSocket upgrade requests it also
// closes the connection cleanly (browsers don't retry WS on 401 without help).
func respondUnauthorized(w http.ResponseWriter, r *http.Request) {
	// WebSocket upgrade requests need a plain-text 401 so the browser JS
	// receives a proper close event and can redirect to /login.html.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "401 Unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
}

// ContextWithUser returns ctx carrying u as the authenticated user, exactly as
// the auth middleware does. Intended for other packages' handler tests; it
// bypasses nothing in the HTTP stack (the middleware still decides who gets a
// user in a real request).
func ContextWithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, userContextKey, u)
}
