package its

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// NeoVDS is a read-only session on NeoosVDS (Keycloak authorization code + PKCE).
type NeoVDS struct {
	base                 *url.URL
	c                    *client
	realm, clientID      string
	user, pass           string
	access, refresh      string
	expires              time.Time
	ExpiresIn, RefreshIn int
	Roles                []string

	// Detail is the "detail" member of a chart request, left out when empty. The
	// specification shows a boolean; the server only accepts a string.
	Detail string
}

// NeoConfig configures a NeoVDS session.
type NeoConfig struct {
	BaseURL, Realm, ClientID, User, Pass string
	CertSHA256                           string // pinned self-signed certificate; empty = normal verification
}

var neoCharts = []string{"vehicle-pie-chart", "vehicle-chart", "speed-chart", "density-chart", "occupancy-chart"}

func neoRules(bp, realm string) []Rule {
	kc := bp + "/auth/realms/" + realm
	rules := []Rule{
		{Method: "GET", Path: bp + "/assets/appconfig.json"},
		{Method: "GET", Path: kc + "/.well-known/openid-configuration"},
		{Method: "GET", Path: kc + "/protocol/openid-connect/auth", AnyParams: true},
		{Method: "POST", Path: kc + "/login-actions/authenticate", AnyParams: true},
		{Method: "GET", Path: kc + "/login-actions/authenticate", AnyParams: true},
		{Method: "POST", Path: kc + "/protocol/openid-connect/token"},
	}
	for _, p := range []string{"/api/users/me", "/api/location", "/api/devices", "/api/devices/status"} {
		rules = append(rules, Rule{Method: "GET", Path: bp + p})
	}
	window := map[string]*regexp.Regexp{"id": reAny, "start": reAny, "stop": reAny}
	for _, ch := range neoCharts {
		p := bp + "/api/data/dashboard/" + ch
		// POST here only carries the filter of a query.
		rules = append(rules, Rule{Method: "GET", Path: p, Params: window}, Rule{Method: "POST", Path: p, Params: window})
	}
	return rules
}

// Fingerprint connects (no request, nothing sent) and reports the server certificate.
func Fingerprint(ctx context.Context, baseURL string) (map[string]string, error) {
	base, err := ParseBase(baseURL)
	if err != nil {
		return nil, err
	}
	if base.Scheme != "https" {
		return nil, errors.New("địa chỉ không dùng https nên không có chứng chỉ")
	}
	addr := base.Host
	if base.Port() == "" {
		addr = net.JoinHostPort(base.Hostname(), "443")
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 8 * time.Second}, Config: &tls.Config{InsecureSkipVerify: true}}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, errors.New("không kết nối được: " + err.Error())
	}
	defer conn.Close()
	cert := conn.(*tls.Conn).ConnectionState().PeerCertificates[0]
	sum := sha256.Sum256(cert.Raw)
	return map[string]string{
		"sha256": hex.EncodeToString(sum[:]), "subject": cert.Subject.String(), "issuer": cert.Issuer.String(),
		"notAfter": cert.NotAfter.Format("2006-01-02"),
	}, nil
}

// NewNeoVDS prepares a session.
func NewNeoVDS(cfg NeoConfig, onStep func(Step)) (*NeoVDS, error) {
	base, err := ParseBase(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	if cfg.Realm == "" || cfg.ClientID == "" {
		return nil, errors.New("chưa có realm / client ID")
	}
	if !reWord.MatchString(cfg.Realm) {
		return nil, errors.New("realm không hợp lệ")
	}
	tr := &http.Transport{}
	if pin := strings.ToLower(strings.TrimSpace(cfg.CertSHA256)); pin != "" {
		// Self-signed server: accept exactly the certificate the admin approved, nothing else.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) == 0 {
				return errors.New("máy chủ không gửi chứng chỉ")
			}
			sum := sha256.Sum256(s.PeerCertificates[0].Raw)
			if hex.EncodeToString(sum[:]) != pin {
				return errors.New("chứng chỉ máy chủ KHÁC với chứng chỉ đã tin — kiểm tra lại trước khi tiếp tục")
			}
			return nil
		}}
	}
	g := &Guard{Scheme: base.Scheme, Host: base.Host, Rules: neoRules(base.Path, cfg.Realm), OnStep: onStep}
	return &NeoVDS{base: base, c: newSession(g, tr), realm: cfg.Realm, clientID: cfg.ClientID, user: cfg.User, pass: cfg.Pass}, nil
}

// Secrets lists every value that must never appear in saved output.
func (n *NeoVDS) Secrets() []string { return n.c.secrets }

func (n *NeoVDS) kc(path string) string { return n.base.String() + "/auth/realms/" + n.realm + path }

// Get fetches a public or authorised path.
func (n *NeoVDS) Get(ctx context.Context, path string) ([]byte, error) {
	return n.api(ctx, "GET", path, nil, nil)
}

// AppConfig reads the public web configuration (no login).
func (n *NeoVDS) AppConfig(ctx context.Context) ([]byte, error) {
	r, err := send(ctx, n.c.http, "GET", n.base.String()+"/assets/appconfig.json", nil, nil)
	if err != nil {
		return nil, err
	}
	if r.status != 200 {
		return nil, fmt.Errorf("HTTP %d", r.status)
	}
	return r.body, nil
}

// Discovery reads the public OIDC metadata (no login).
func (n *NeoVDS) Discovery(ctx context.Context) ([]byte, error) {
	r, err := send(ctx, n.c.http, "GET", n.kc("/.well-known/openid-configuration"), nil, nil)
	if err != nil {
		return nil, err
	}
	if r.status != 200 {
		return nil, fmt.Errorf("HTTP %d", r.status)
	}
	return r.body, nil
}

var reForm = regexp.MustCompile(`(?is)<form\b[^>]*>`)

// FormAction finds the Keycloak login form target, unescaped.
func FormAction(page string) string {
	first := ""
	for _, tag := range reForm.FindAllString(page, -1) {
		a := attrs(tag)
		if a["id"] == "kc-form-login" {
			return a["action"]
		}
		if first == "" {
			first = a["action"]
		}
	}
	return first
}

func random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Login runs the browser-equivalent PKCE flow.
func (n *NeoVDS) Login(ctx context.Context) error {
	if n.user == "" || n.pass == "" {
		return errors.New("chưa nhập tài khoản/mật khẩu NeoosVDS")
	}
	verifier, state := random(32), random(16)
	sum := sha256.Sum256([]byte(verifier))
	redirect := n.base.String() + "/"
	n.c.secret(verifier, n.pass)
	auth := n.kc("/protocol/openid-connect/auth") + "?" + url.Values{
		"client_id": {n.clientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {"openid"},
		"state": {state}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode()
	r, err := send(ctx, n.c.http, "GET", auth, nil, nil)
	if err != nil {
		return err
	}
	action := FormAction(string(r.body))
	if r.status != 200 || action == "" {
		return fmt.Errorf("không thấy form đăng nhập Keycloak (HTTP %d) — kiểm tra realm/client ID", r.status)
	}
	at, _ := url.Parse(auth)
	if at, err = at.Parse(action); err != nil {
		return errors.New("địa chỉ form không hợp lệ")
	}
	form := url.Values{"username": {n.user}, "password": {n.pass}, "credentialId": {""}}
	r, err = send(ctx, n.c.http, "POST", at.String(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil {
		return err
	}
	var code string
	for hop := 0; hop < 10 && r.status >= 300 && r.status < 400; hop++ {
		next, err := at.Parse(r.location)
		if err != nil {
			break
		}
		at = next
		if c := at.Query().Get("code"); c != "" {
			if at.Query().Get("state") != state {
				return errors.New("phản hồi đăng nhập sai tham số state — dừng lại")
			}
			code = c
			break
		}
		if r, err = send(ctx, n.c.http, "GET", at.String(), nil, nil); err != nil {
			return err
		}
	}
	if code == "" {
		if r.status == 200 {
			return ErrBadLogin
		}
		return fmt.Errorf("không nhận được mã đăng nhập (HTTP %d)", r.status)
	}
	n.c.secret(code)
	return n.token(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {n.clientID}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier}})
}

func (n *NeoVDS) token(ctx context.Context, form url.Values) error {
	r, err := send(ctx, n.c.http, "POST", n.kc("/protocol/openid-connect/token"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil {
		return err
	}
	var t struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int    `json:"expires_in"`
		RefreshIn int    `json:"refresh_expires_in"`
		Error     string `json:"error"`
		Desc      string `json:"error_description"`
	}
	_ = json.Unmarshal(r.body, &t)
	if r.status != 200 || t.Access == "" {
		return fmt.Errorf("không lấy được token (HTTP %d %s %s)", r.status, t.Error, t.Desc)
	}
	n.access, n.refresh = t.Access, t.Refresh
	n.c.secret(t.Access, t.Refresh)
	n.ExpiresIn, n.RefreshIn = t.ExpiresIn, t.RefreshIn
	n.expires = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
	if parts := strings.Split(t.Access, "."); len(parts) == 3 {
		if b, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var claims struct {
				Realm struct{ Roles []string } `json:"realm_access"`
			}
			if json.Unmarshal(b, &claims) == nil {
				n.Roles = claims.Realm.Roles
			}
		}
	}
	return nil
}

// Refresh renews the access token.
func (n *NeoVDS) Refresh(ctx context.Context) error {
	if n.refresh == "" {
		return errors.New("không có refresh token")
	}
	return n.token(ctx, url.Values{"grant_type": {"refresh_token"}, "client_id": {n.clientID}, "refresh_token": {n.refresh}})
}

func (n *NeoVDS) api(ctx context.Context, method, path string, q url.Values, body []byte) ([]byte, error) {
	if n.refresh != "" && time.Until(n.expires) < time.Minute {
		if err := n.Refresh(ctx); err != nil {
			if err := n.Login(ctx); err != nil {
				return nil, err
			}
		}
	}
	target := n.base.String() + path
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	header := map[string]string{"Authorization": "Bearer " + n.access, "Accept": "application/json"}
	if body != nil {
		header["Content-Type"] = "application/json"
	}
	r, err := send(ctx, n.c.http, method, target, header, body)
	if err != nil {
		return nil, err
	}
	if r.status < 200 || r.status > 299 {
		return nil, fmt.Errorf("%s: HTTP %d %s", path, r.status, Snippet(r.body, 200))
	}
	return r.body, nil
}

// ZoneFilter selects the lanes of one detector.
type ZoneFilter struct {
	ZoneID string `json:"zoneId"`
	Lanes  []int  `json:"laneNumbers"`
}

// Lanes builds [1..total] from the totalLane field of /api/location.
func Lanes(total int) []int {
	total = max(1, min(total, 16))
	out := make([]int, total)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

// Chart queries one dashboard chart (last 60 minutes) for the given zones.
func (n *NeoVDS) Chart(ctx context.Context, chart string, zones []ZoneFilter) ([]byte, error) {
	in := map[string]any{"filters": zones}
	if n.Detail != "" {
		in["detail"] = n.Detail
	}
	body, _ := json.Marshal(in)
	return n.api(ctx, "POST", "/api/data/dashboard/"+chart, nil, body)
}
