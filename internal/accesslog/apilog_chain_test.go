package accesslog

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/AlexxIT/go2rtc/internal/apilog"
	"github.com/AlexxIT/go2rtc/internal/auth"
)

// The log sits OUTSIDE the auth middleware, so a request the middleware
// refuses is still recorded — with its 401 and how it tried to authenticate.
func TestRefusedRequestsAreLoggedByTheRealChain(t *testing.T) {
	apilog.Start(t.TempDir())
	if _, err := apilog.SetEnabled(true, 0); err != nil {
		t.Fatal(err)
	}
	h := apilog.Middleware(auth.Middleware(http.NotFoundHandler()))

	req := httptest.NewRequest(http.MethodPost, "/api/incidents?token=abc", nil)
	req.RemoteAddr = "198.51.100.9:4000"
	h.ServeHTTP(httptest.NewRecorder(), req)

	res, err := apilog.Query(apilog.Filter{Method: "POST", Status: "4xx"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Total != 1 {
		t.Fatalf("refused request not logged: %+v", res)
	}
	e := res.Entries[0]
	if e.Status != http.StatusUnauthorized || e.Path != "/api/incidents" || e.IP != "198.51.100.9" || e.Auth != "query_token" || e.Query != "token=***" {
		t.Errorf("entry = %+v", e)
	}
}
