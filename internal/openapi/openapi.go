// Package openapi is the read-only, key-authenticated API other systems use to
// pull this platform's traffic data for reporting:
//
//	GET /api/open/v1/incidents   sự cố giao thông
//	GET /api/open/v1/jam-points  các điểm JamFactor
//	GET /api/open/v1/tti-routes  các tuyến TTI
//	GET /api/open/v1/ping        kiểm tra khóa
//
// Every data endpoint answers in one of two modes:
//
//	?from=…&to=…   a date range (YYYY-MM-DD, or RFC3339 / "YYYY-MM-DD HH:MM[:SS]"
//	               in Vietnam time; a bare `to` date includes that whole day)
//	?live=1        the current / most recent data
//
// Authentication: an Integration key (Admin → Tích hợp) whose allowed path is
// /api/open/v1, sent as X-API-Key or "Authorization: Bearer <key>" — the same
// machinery the inbound OMNIA / Hawkwise pushes use, including its per-IP
// lockout after repeated bad keys. See docs/open-api.md.
package openapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexxIT/go2rtc/internal/apilog"
	"github.com/AlexxIT/go2rtc/internal/auth"
)

// Prefix is the path prefix of every endpoint; give a key this as its
// "allowed path" to let it call all of them.
const Prefix = "/api/open/v1"

const (
	maxRangeDays = 31
	defaultLimit = 1000
	maxLimit     = 50000
	// rateLimitPerMin caps how many requests one key may make per minute.
	rateLimitPerMin = 120
)

var (
	vnLocation = loadVN()

	// swapped in tests
	validateKey = auth.ValidateIntegrationKey
	nowFunc     = time.Now
)

func loadVN() *time.Location {
	if l, err := time.LoadLocation("Asia/Ho_Chi_Minh"); err == nil {
		return l
	}
	return time.FixedZone("ICT", 7*3600)
}

// Init registers the endpoints.
func Init() {
	registerHandlers()
}

func registerHandlers() {
	http.HandleFunc(DocsPath, handleDocs)
	http.HandleFunc(Prefix+"/ping", guard(handlePing))
	http.HandleFunc(Prefix+"/incidents", guard(handleIncidents))
	http.HandleFunc(Prefix+"/jam-points", guard(handleJamPoints))
	http.HandleFunc(Prefix+"/tti-routes", guard(handleTTIRoutes))
}

// ── responses ───────────────────────────────────────────────────────────

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	var b errorBody
	b.Error.Code, b.Error.Message = code, msg
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

// envelope is the shape of every data response.
type envelope struct {
	Mode        string `json:"mode"` // "range" | "live"
	GeneratedAt string `json:"generated_at"`
	From        string `json:"from,omitempty"`
	To          string `json:"to,omitempty"`
	Total       int    `json:"total"`  // items matching the request, before paging
	Count       int    `json:"count"`  // items in this response
	Limit       int    `json:"limit"`  // page size used
	Offset      int    `json:"offset"` // first item returned
	Data        any    `json:"data"`
	// Routes: route metadata (tti-routes only)
	Routes any `json:"routes,omitempty"`
}

func newEnvelope(w window, total, count, limit, offset int, data any) envelope {
	e := envelope{
		Mode: "range", GeneratedAt: nowFunc().In(vnLocation).Format(time.RFC3339),
		Total: total, Count: count, Limit: limit, Offset: offset, Data: data,
	}
	if w.live {
		e.Mode = "live"
	} else {
		e.From, e.To = w.from.In(vnLocation).Format(time.RFC3339), w.to.In(vnLocation).Format(time.RFC3339)
	}
	return e
}

// ── authentication + rate limiting ───────────────────────────────────

func extractKey(r *http.Request) string {
	if k := r.Header.Get("X-API-Key"); k != "" {
		return k
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimPrefix(h, "Bearer ")
	}
	return ""
}

var (
	rlMu      sync.Mutex
	rlWindows = map[string]*rlWindow{}
)

type rlWindow struct {
	start time.Time
	n     int
}

// allow is a fixed one-minute window per integration; it returns the seconds
// to wait when the key is over its limit.
func allow(id string) (bool, int) {
	rlMu.Lock()
	defer rlMu.Unlock()
	now := nowFunc()
	w := rlWindows[id]
	if w == nil || now.Sub(w.start) >= time.Minute {
		rlWindows[id] = &rlWindow{start: now, n: 1}
		return true, 0
	}
	if w.n >= rateLimitPerMin {
		return false, int(time.Minute.Seconds()-now.Sub(w.start).Seconds()) + 1
	}
	w.n++
	return true, 0
}

// guard authenticates every request: GET only, a valid key scoped to this
// path, per-IP lockout after repeated failures, per-key rate limit.
func guard(next func(http.ResponseWriter, *http.Request, *auth.Integration)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "only GET is supported")
			return
		}
		ip := auth.ClientIP(r)
		if locked, remaining := auth.IntegrationAuthLocked(ip); locked {
			w.Header().Set("Retry-After", strconv.Itoa(int(remaining.Seconds())+1))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many failed authentication attempts from this address, try again later")
			return
		}
		key := extractKey(r)
		if key == "" {
			writeError(w, http.StatusUnauthorized, "missing_api_key", "X-API-Key (or Authorization: Bearer <key>) header is required")
			return
		}
		integ, ok := validateKey(r.URL.Path, key, ip)
		if !ok {
			if auth.RecordIntegrationAuthFailure(ip) {
				auth.RaiseIntegrationAuthFailedAlert(ip)
			}
			writeError(w, http.StatusUnauthorized, "invalid_api_key", "the provided API key is invalid, revoked, or not allowed for this endpoint")
			return
		}
		auth.RecordIntegrationAuthSuccess(ip)
		apilog.SetActor(r.Context(), integ.Name)
		if ok, retry := allow(integ.ID); !ok {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeError(w, http.StatusTooManyRequests, "rate_limited", "rate limit exceeded for this key ("+strconv.Itoa(rateLimitPerMin)+" requests per minute)")
			return
		}
		next(w, r, integ)
	}
}

func handlePing(w http.ResponseWriter, r *http.Request, integ *auth.Integration) {
	writeJSON(w, map[string]any{
		"ok": true, "integration": integ.Name,
		"server_time": nowFunc().In(vnLocation).Format(time.RFC3339),
	})
}

// ── request parsing ─────────────────────────────────────────────────

// window is the requested time scope: live, or [from, to].
type window struct {
	live     bool
	from, to time.Time
}

type paramError struct{ code, msg string }

func (e *paramError) Error() string { return e.msg }

// parseTime reads a Vietnam-time instant. A date-only value is the start of
// that day, or — for `to` — the end of it.
func parseTime(s string, isTo bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02T15:04:05", "2006-01-02T15:04"} {
		if t, err := time.ParseInLocation(layout, s, vnLocation); err == nil {
			return t, nil
		}
	}
	if t, err := time.ParseInLocation("2006-01-02", s, vnLocation); err == nil {
		if isTo {
			return t.AddDate(0, 0, 1).Add(-time.Millisecond), nil
		}
		return t, nil
	}
	return time.Time{}, &paramError{"invalid_time", "cannot read " + strconv.Quote(s) + "; use YYYY-MM-DD, \"YYYY-MM-DD HH:MM[:SS]\" (Vietnam time) or RFC3339"}
}

func parseWindow(r *http.Request, maxDays int) (window, *paramError) {
	q := r.URL.Query()
	liveRaw := q.Get("live")
	live := liveRaw == "1" || strings.EqualFold(liveRaw, "true")
	fromS, toS := q.Get("from"), q.Get("to")
	if live {
		if fromS != "" || toS != "" {
			return window{}, &paramError{"bad_request", "use either live=1 or from/to, not both"}
		}
		return window{live: true}, nil
	}
	if fromS == "" || toS == "" {
		return window{}, &paramError{"missing_parameter", "give from and to (a date range), or live=1 for the current data"}
	}
	from, err := parseTime(fromS, false)
	if err != nil {
		return window{}, err.(*paramError)
	}
	to, err := parseTime(toS, true)
	if err != nil {
		return window{}, err.(*paramError)
	}
	if to.Before(from) {
		return window{}, &paramError{"invalid_range", "to must not be before from"}
	}
	if to.Sub(from) > time.Duration(maxDays)*24*time.Hour {
		return window{}, &paramError{"range_too_large", "the range may span at most " + strconv.Itoa(maxDays) + " days; request it in several pieces"}
	}
	return window{from: from, to: to}, nil
}

func parsePaging(r *http.Request) (limit, offset int, perr *paramError) {
	q := r.URL.Query()
	limit = defaultLimit
	if s := q.Get("limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 1 || v > maxLimit {
			return 0, 0, &paramError{"invalid_limit", "limit must be a number from 1 to " + strconv.Itoa(maxLimit)}
		}
		limit = v
	}
	if s := q.Get("offset"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			return 0, 0, &paramError{"invalid_offset", "offset must be a number ≥ 0"}
		}
		offset = v
	}
	return limit, offset, nil
}

func badRequest(w http.ResponseWriter, e *paramError) {
	writeError(w, http.StatusBadRequest, e.code, e.msg)
}

// page returns the [offset, offset+limit) slice bounds of n items.
func page(n, limit, offset int) (int, int) {
	if offset > n {
		offset = n
	}
	end := offset + limit
	if end > n {
		end = n
	}
	return offset, end
}
