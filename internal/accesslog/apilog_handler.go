package accesslog

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/AlexxIT/go2rtc/internal/apilog"
	"github.com/AlexxIT/go2rtc/internal/auth"
)

// handleAPILog  GET /api/api-log  (admin only)
//
//	?from=YYYY-MM-DD&to=YYYY-MM-DD&method=GET|POST|PUT|PATCH|DELETE|WRITE&status=2xx|3xx|4xx|5xx|error&q=&limit=
//
// The API request log (see internal/apilog): newest entries first, plus the
// total number of matches.
func handleAPILog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := auth.UserFromContext(r.Context())
	if !ok || user.Role != auth.RoleAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	res, err := apilog.Query(apilog.Filter{
		From: q.Get("from"), To: q.Get("to"), Method: q.Get("method"),
		Status: q.Get("status"), Q: q.Get("q"), Limit: limit,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// handleAPILogConfig  (admin only)
//
//	GET  /api/api-log/config                       → {enabled, until, active}
//	POST /api/api-log/config  {"enabled":true,"minutes":60}
//
// The on/off switch of the API request log. It is off by default (the log is
// large and only useful while debugging); minutes > 0 makes it turn itself off.
func handleAPILogConfig(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserFromContext(r.Context())
	if !ok || user.Role != auth.RoleAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	st := apilog.GetStatus()
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost, http.MethodPut:
		var body struct {
			Enabled bool `json:"enabled"`
			Minutes int  `json:"minutes"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			http.Error(w, "invalid JSON body", http.StatusBadRequest)
			return
		}
		var err error
		if st, err = apilog.SetEnabled(body.Enabled, body.Minutes); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}
