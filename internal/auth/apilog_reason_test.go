package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/AlexxIT/go2rtc/internal/apilog"
)

func tokenWithExp(t *testing.T, username string, exp time.Time) string {
	t.Helper()
	header := b64([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(Claims{Username: username, Role: RoleViewer, Exp: exp.Unix()})
	in := header + "." + b64(payload)
	mac := hmac.New(sha256.New, jwtSecret)
	mac.Write([]byte(in))
	return in + "." + b64(mac.Sum(nil))
}

// A refused API request must say WHO (when the token is genuine) and WHY, so
// the API log doesn't show a bare 401 with an empty user column.
func TestRefusalsAreLoggedWithUserAndReason(t *testing.T) {
	dir := t.TempDir()
	if err := initSecret(filepath.Join(dir, ".jwt_secret")); err != nil {
		t.Fatal(err)
	}
	if err := initStore(filepath.Join(dir, "users.json")); err != nil {
		t.Fatal(err)
	}
	if err := CreateUser(&User{Username: "viewer1", Role: RoleViewer, Enabled: true}, "pw"); err != nil {
		t.Fatal(err)
	}
	if u, ok := GetUser("viewer1"); ok { // new accounts must change their password first; not what this case tests
		cp := *u
		cp.MustChangePassword = false
		if err := UpdateUser(&cp, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := CreateUser(&User{Username: "locked", Role: RoleViewer, Enabled: false}, "pw"); err != nil {
		t.Fatal(err)
	}
	apilog.Start(t.TempDir())
	if _, err := apilog.SetEnabled(true, 0); err != nil {
		t.Fatal(err)
	}
	h := apilog.Middleware(Middleware(http.NotFoundHandler()))

	do := func(path, query string, mod func(*http.Request)) {
		req := httptest.NewRequest(http.MethodGet, path+query, nil)
		req.RemoteAddr = "198.51.100.9:4000"
		if mod != nil {
			mod(req)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	bearer := func(tok string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
	}
	do("/api/proxy/frame", "?id=a&token="+tokenWithExp(t, "viewer1", time.Now().Add(-2*time.Hour)), nil) // expired
	do("/api/a", "", bearer("garbage.token.value"))
	do("/api/b", "", nil)
	do("/api/c", "", bearer(tokenWithExp(t, "ghost", time.Now().Add(time.Hour))))
	do("/api/d", "", bearer(tokenWithExp(t, "locked", time.Now().Add(time.Hour))))
	do("/api/users", "", bearer(tokenWithExp(t, "viewer1", time.Now().Add(time.Hour)))) // viewer may not manage users

	res, err := apilog.Query(apilog.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]apilog.Entry{}
	for _, e := range res.Entries {
		got[e.Path] = e
	}
	want := map[string][3]any{ // path → status, user, reason
		"/api/proxy/frame": {401, "viewer1", "token hết hạn"},
		"/api/a":           {401, "", "token không hợp lệ"},
		"/api/b":           {401, "", "không có token"},
		"/api/c":           {401, "ghost", "tài khoản không còn tồn tại"},
		"/api/d":           {401, "locked", "tài khoản bị vô hiệu hóa"},
		"/api/users":       {403, "viewer1", "không có quyền truy cập đường dẫn này"},
	}
	if u, ok := GetUser("viewer1"); !ok || u.MustChangePassword {
		t.Fatal("test setup: viewer1 must be allowed past the password-change gate")
	}
	for path, w := range want {
		e, ok := got[path]
		if !ok {
			t.Errorf("%s not logged", path)
			continue
		}
		if e.Status != w[0].(int) || e.User != w[1].(string) || e.Reason != w[2].(string) {
			t.Errorf("%s: status %d user %q reason %q, want %v", path, e.Status, e.User, e.Reason, w)
		}
	}
	// a forged token must never be trusted for the user column
	if e := got["/api/a"]; e.User != "" {
		t.Errorf("a token with a bad signature must not name a user: %+v", e)
	}
}
