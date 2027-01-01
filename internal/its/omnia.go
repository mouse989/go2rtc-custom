package its

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// ErrBadLogin means the server rejected the account (do not retry blindly: accounts lock).
var ErrBadLogin = errors.New("đăng nhập không thành công — kiểm tra tài khoản/mật khẩu")

// Omnia is a logged-in, read-only session on SWARCO/MIZAR OMNIA.
type Omnia struct {
	base     *url.URL
	c        *client
	user     string
	pass     string
	clientIP string

	// Landing is the page the server showed after login; LandingBlocked names a
	// redirect target outside the allowlist, if the server sent us to one.
	Landing        []byte
	LandingBlocked string
}

const loginPage = "/Frontend/2/Default.aspx"

func omniaRules(bp string) []Rule {
	q := func(kv ...any) map[string]*regexp.Regexp {
		m := map[string]*regexp.Regexp{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1].(*regexp.Regexp)
		}
		return m
	}
	layers := oneOf("controllers", "roadsideunits", "detectionunits", "cameras", "variablemessagesigns")
	return []Rule{
		// login
		{Method: "GET", Path: bp + loginPage, AnyParams: true},
		{Method: "POST", Path: bp + loginPage, AnyParams: true},
		{Method: "GET", Path: bp + "/Default.aspx", AnyParams: true},
		// status
		{Method: "GET", Path: bp + "/ServerTimeHandler.ashx", Params: q("client_ip", reAny)},
		{Method: "GET", Path: bp + "/RealTime.ashx", Params: q("action", oneOf("checkUserIsStillActive", "getactivealarms", "getactivesystemalarms", "getnewevents"),
			"page", reNum, "start", reNum, "limit", reNum), Required: []string{"action"}},
		{Method: "GET", Path: bp + "/MapViewHandler.ashx", Params: q("target", oneOf("layer"), "layerid", layers,
			"view", oneOf("1|1|1|1"), "refresh", oneOf("1"), "hashAllData", reAny), Required: []string{"target", "layerid"}},
		{Method: "GET", Path: bp + "/NotificationSideBarHandler.ashx", Params: q("request",
			oneOf("TrafficlightControllersAlarm", "DetectionUnitsAlarm", "CamerasAlarm", "VariableMessageSignsAlarm"),
			"notificationSessionStartDateTimeUtc", reAny), Required: []string{"request"}},
		// one controller
		{Method: "GET", Path: bp + "/GroupStatusPage.aspx", Params: q("controllerId", reNum), Required: []string{"controllerId"}},
		{Method: "POST", Path: bp + "/GroupStatusPage.aspx/GetControllerStatus"},
		{Method: "POST", Path: bp + "/IntersectionView.aspx/GetMovementList"},
		{Method: "POST", Path: bp + "/IntersectionView.aspx/GetSignalGroupList"},
		// green-wave corridors — the editor handler also writes, so only its two read actions
		{Method: "GET", Path: bp + "/TSDSelectorHandler.ashx", Params: q("objType", oneOf("data"), "start", reNum, "limit", reNum), Required: []string{"objType"}},
		{Method: "GET", Path: bp + "/TSDEditorHandler.ashx", Params: q("action", oneOf("getconfdata", "getgroupsdata"), "configurationId", reNum), Required: []string{"action"}},
		{Method: "GET", Path: bp + "/TSDViewerHandler.ashx", Params: q("action", oneOf("getIntersections", "getHistory"), "configurationId", reNum, "startDate", reAny), Required: []string{"action"}},
		// corridors — CorridorSelectorHandler can also delete, so only the list request
		{Method: "GET", Path: bp + "/CorridorSelectorHandler.ashx", Params: q("objType", oneOf("controller"), "currentPage", reNum, "rowsPerPage", reNum,
			"request", oneOf("getCorridors")), Required: []string{"request"}},
		{Method: "GET", Path: bp + "/CorridorEditHandler.ashx", Params: q("request", oneOf("getSections"), "corridorID", reNum), Required: []string{"request"}},
		// StrategyManager is a separate application at the server root
		{Method: "GET", Path: "/StrategyManager/StrategyManager/GetAllStrategies", Params: q("start", reNum, "limit", reNum)},
		{Method: "GET", Path: "/StrategyManager/StrategyManager/GetStrategyControlPoints", Params: q("strategyId", reNum, "start", reNum, "limit", reNum), Required: []string{"strategyId"}},
		{Method: "GET", Path: "/StrategyManager/StrategyManager/GetStrategyData", Params: q("strategyId", reNum), Required: []string{"strategyId"}},
	}
}

// NewOmnia prepares a session; call Login before anything else.
func NewOmnia(baseURL, user, pass, clientIP string, onStep func(Step)) (*Omnia, error) {
	base, err := ParseBase(baseURL)
	if err != nil {
		return nil, err
	}
	if clientIP == "" {
		clientIP = "127.0.0.1"
	}
	g := &Guard{Scheme: base.Scheme, Host: base.Host, Rules: omniaRules(base.Path), OnStep: onStep}
	return &Omnia{base: base, c: newSession(g, nil), user: user, pass: pass, clientIP: clientIP}, nil
}

func (o *Omnia) url(path string) string {
	return o.base.Scheme + "://" + o.base.Host + o.base.Path + path
}

var reInput = regexp.MustCompile(`(?is)<input\b[^>]*>`)
var reAttr = regexp.MustCompile(`(?is)\b([a-zA-Z_:-]+)\s*=\s*("([^"]*)"|'([^']*)')`)

func attrs(tag string) map[string]string {
	m := map[string]string{}
	for _, a := range reAttr.FindAllStringSubmatch(tag, -1) {
		m[strings.ToLower(a[1])] = html.UnescapeString(a[3] + a[4])
	}
	return m
}

func hiddenFields(page string) map[string]string {
	m := map[string]string{}
	for _, tag := range reInput.FindAllString(page, -1) {
		a := attrs(tag)
		name := a["name"]
		if name == "" {
			name = a["id"]
		}
		if name != "" {
			m[name] = a["value"]
		}
	}
	return m
}

// Login does the ASP.NET WebForms login. Success = both session and auth cookies are present.
func (o *Omnia) Login(ctx context.Context) error {
	if o.user == "" || o.pass == "" {
		return errors.New("chưa nhập tài khoản/mật khẩu Omnia")
	}
	page := o.url(loginPage)
	r, err := send(ctx, o.c.http, "GET", page, nil, nil)
	if err != nil {
		return err
	}
	if r.status != 200 {
		return fmt.Errorf("trang đăng nhập trả HTTP %d", r.status)
	}
	f := hiddenFields(string(r.body))
	if f["__VIEWSTATE"] == "" {
		return errors.New("không thấy __VIEWSTATE trên trang đăng nhập (địa chỉ có đúng không?)")
	}
	o.c.secret(f["__VIEWSTATE"], f["__EVENTVALIDATION"], o.pass)
	form := url.Values{
		"__EVENTTARGET": {""}, "__EVENTARGUMENT": {""}, "__LASTFOCUS": {""},
		"__VIEWSTATE": {f["__VIEWSTATE"]}, "__VIEWSTATEGENERATOR": {f["__VIEWSTATEGENERATOR"]},
		"__EVENTVALIDATION": {f["__EVENTVALIDATION"]}, "_languageList": {"en"},
		"txtUsername": {o.user}, "txtPassword": {o.pass}, "btnLogin": {"Login"},
	}
	r, err = send(ctx, o.c.http, "POST", page, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil {
		return err
	}
	at, _ := url.Parse(page)
	// Follow the whole chain, even once the cookies exist: the map layers and the
	// corridor list stay empty until the landing page has been opened.
	for hop := 0; hop < 10 && r.status >= 300 && r.status < 400; hop++ {
		next, err := at.Parse(r.location)
		if err != nil {
			break
		}
		at = next
		if r, err = send(ctx, o.c.http, "GET", at.String(), nil, nil); err != nil {
			if errors.Is(err, ErrBlocked) && o.loggedIn() {
				o.LandingBlocked = next.Path
				return nil
			}
			return err
		}
	}
	if !o.loggedIn() {
		return ErrBadLogin
	}
	if r.status == 200 {
		o.Landing = r.body
		for _, k := range []string{"__VIEWSTATE", "__EVENTVALIDATION"} {
			o.c.secret(hiddenFields(string(r.body))[k])
		}
	}
	return nil
}

func (o *Omnia) loggedIn() bool { return len(o.CookieNames()) >= 2 }

// CookieNames returns which of the two required cookies exist — names only, never values.
func (o *Omnia) CookieNames() []string {
	var names []string
	at, _ := url.Parse(o.url("/"))
	for _, ck := range o.c.http.Jar.Cookies(at) {
		if ck.Name == "ASP.NET_SessionId" || ck.Name == ".ASPXAUTH" {
			names = append(names, ck.Name)
			o.c.secret(ck.Value)
		}
	}
	return names
}

// Secrets lists every value that must never appear in saved output.
func (o *Omnia) Secrets() []string { return o.c.secrets }

func (o *Omnia) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	target := o.url(path)
	if strings.HasPrefix(path, "/StrategyManager/") {
		target = o.base.Scheme + "://" + o.base.Host + path
	}
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	r, err := send(ctx, o.c.http, "GET", target, nil, nil)
	if err != nil {
		return nil, err
	}
	return r.body, omniaStatus(r)
}

func (o *Omnia) postJSON(ctx context.Context, path string, in any) ([]byte, error) {
	b, _ := json.Marshal(in)
	r, err := send(ctx, o.c.http, "POST", o.url(path),
		map[string]string{"Content-Type": "application/json; charset=UTF-8", "X-Requested-With": "XMLHttpRequest"}, b)
	if err != nil {
		return nil, err
	}
	return r.body, omniaStatus(r)
}

func omniaStatus(r reply) error {
	loc := strings.ToLower(r.location)
	switch {
	case strings.Contains(loc, "notallowedpage"):
		code := ""
		if u, err := url.Parse(r.location); err == nil {
			code = u.Query().Get("functionCode")
		}
		return fmt.Errorf("tài khoản không có quyền %s (hoặc phiên hết hạn)", code)
	case r.status == 401 || (r.status >= 300 && r.status < 400):
		return errors.New("phiên đăng nhập hết hạn hoặc bị chuyển hướng")
	case r.status != 200:
		return fmt.Errorf("HTTP %d: %s", r.status, Snippet(r.body, 200))
	}
	return nil
}

// Snippet shortens a body for an error message.
func Snippet(b []byte, n int) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}

// ServerTime returns the Omnia clock (also marks the user active, as the desktop app does).
func (o *Omnia) ServerTime(ctx context.Context) (string, error) {
	b, err := o.get(ctx, "/ServerTimeHandler.ashx", url.Values{"client_ip": {o.clientIP}})
	return strings.TrimSpace(string(b)), err
}

// StillActive calls the session check.
func (o *Omnia) StillActive(ctx context.Context) error {
	_, err := o.get(ctx, "/RealTime.ashx", url.Values{"action": {"checkUserIsStillActive"}})
	return err
}

// Layer is one MapViewHandler GeoJSON layer.
type Layer struct {
	Changed     any       `json:"changed"`
	HashAllData string    `json:"hashAllData"`
	Features    []Feature `json:"features"`
	Raw         []byte    `json:"-"`
}

// Feature is one object on the map; Properties keeps every field the server sent.
type Feature struct {
	Geometry struct {
		Coordinates json.RawMessage `json:"coordinates"`
	} `json:"geometry"`
	Properties map[string]any `json:"properties"`
}

// IsChanged handles "true"/"false" sent as strings.
func (l *Layer) IsChanged() bool { return strings.EqualFold(fmt.Sprint(l.Changed), "true") }

// LatLon converts a Web Mercator point; ok is false for non-point geometry.
func (f *Feature) LatLon() (lat, lon float64, ok bool) {
	var xy []float64
	if json.Unmarshal(f.Geometry.Coordinates, &xy) != nil || len(xy) < 2 {
		return 0, 0, false
	}
	lat, lon = MercatorToWGS84(xy[0], xy[1])
	return lat, lon, true
}

// Str returns a property as trimmed text (Omnia pads some codes with spaces).
func (f *Feature) Str(key string) string {
	switch v := f.Properties[key].(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

const halfWorld = 20037508.34

// MercatorToWGS84 converts EPSG:3857 metres to latitude/longitude.
func MercatorToWGS84(x, y float64) (lat, lon float64) {
	lon = x * 180 / halfWorld
	lat = math.Atan(math.Sinh(y*math.Pi/halfWorld)) * 180 / math.Pi
	return lat, lon
}

// Layer fetches a map layer; pass "noHash" for a full reply.
func (o *Omnia) Layer(ctx context.Context, layer, hash string) (*Layer, error) {
	b, err := o.get(ctx, "/MapViewHandler.ashx", url.Values{"target": {"layer"}, "layerid": {layer},
		"view": {"1|1|1|1"}, "refresh": {"1"}, "hashAllData": {hash}})
	if err != nil {
		return nil, err
	}
	l := &Layer{Raw: b}
	if err := json.Unmarshal(b, l); err != nil {
		return nil, fmt.Errorf("lớp %s không phải JSON: %s", layer, Snippet(b, 160))
	}
	return l, nil
}

// Alarms returns the raw alarm list of one device type.
func (o *Omnia) Alarms(ctx context.Context, kind, sessionStartUTC string) ([]byte, error) {
	return o.get(ctx, "/NotificationSideBarHandler.ashx", url.Values{"request": {kind}, "notificationSessionStartDateTimeUtc": {sessionStartUTC}})
}

// Element is a signal group, detector or I/O channel of a controller.
type Element struct {
	Controller  int    `json:"controller"`
	Type        string `json:"type"`
	ID          int    `json:"id"`
	Description string `json:"description"`
}

var reElement = regexp.MustCompile(`\{\s*controller\s*:\s*(\d+)\s*,\s*type\s*:\s*'(\w+)'\s*,\s*id\s*:\s*(\d+)\s*,\s*description\s*:\s*'((?:[^'\\]|\\.)*)'`)
var reWSPort = regexp.MustCompile(`(?i)_?serverWSport\s*=\s*(\d+)`)

// GroupStatus reads a controller's configuration page.
func (o *Omnia) GroupStatus(ctx context.Context, controllerID int) (elements []Element, wsPort int, scripts string, err error) {
	b, err := o.get(ctx, "/GroupStatusPage.aspx", url.Values{"controllerId": {strconv.Itoa(controllerID)}})
	if err != nil {
		return nil, 0, "", err
	}
	page := string(b)
	for _, m := range reElement.FindAllStringSubmatch(page, -1) {
		c, _ := strconv.Atoi(m[1])
		id, _ := strconv.Atoi(m[3])
		elements = append(elements, Element{c, m[2], id, html.UnescapeString(strings.ReplaceAll(m[4], `\'`, `'`))})
	}
	if m := reWSPort.FindStringSubmatch(page); m != nil {
		wsPort, _ = strconv.Atoi(m[1])
	}
	// Only the configuration lines are kept as a sample: the full page carries session data.
	var keep []string
	for _, line := range strings.Split(page, "\n") {
		if strings.Contains(line, "_vElements") || strings.Contains(line, "List =") || reWSPort.MatchString(line) {
			keep = append(keep, strings.TrimSpace(line))
		}
	}
	return elements, wsPort, strings.Join(keep, "\n"), nil
}

// ControllerStatus returns the four-item summary of one controller.
func (o *Omnia) ControllerStatus(ctx context.Context, controllerID int) ([]string, error) {
	b, err := o.postJSON(ctx, "/GroupStatusPage.aspx/GetControllerStatus", map[string]int{"controllerID": controllerID})
	if err != nil {
		return nil, err
	}
	var v struct{ D []string }
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("phản hồi không đúng dạng: %s", Snippet(b, 160))
	}
	return v.D, nil
}

// Movement is one approach of an intersection in the UTOPIA graph.
type Movement struct {
	ID    int    `json:"movementId"`
	Label string `json:"label"`
	From  int    `json:"from"`
	To    int    `json:"to"`
	Arm   int    `json:"arm"`
	Sub   int    `json:"subIndex"`
}

var reMovement = regexp.MustCompile(`^\s*(\d+)\s*-\s*(\d+)\s*-\s*(\d+)\s*-\s*(\d+)\s*$`)

// ParseMovement decodes a label like "  7009-  7008- 8- 1".
func ParseMovement(label string) (from, to, arm, sub int, ok bool) {
	m := reMovement.FindStringSubmatch(label)
	if m == nil {
		return 0, 0, 0, 0, false
	}
	from, _ = strconv.Atoi(m[1])
	to, _ = strconv.Atoi(m[2])
	arm, _ = strconv.Atoi(m[3])
	sub, _ = strconv.Atoi(m[4])
	return from, to, arm, sub, true
}

// Movements queries by properties.intersectionid (NOT the roadside unit id).
func (o *Omnia) Movements(ctx context.Context, intersectionID int) ([]Movement, int, error) {
	b, err := o.postJSON(ctx, "/IntersectionView.aspx/GetMovementList", map[string]int{"intersection_id": intersectionID})
	if err != nil {
		return nil, 0, err
	}
	var v struct{ D [][]any }
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, 0, fmt.Errorf("phản hồi không đúng dạng: %s", Snippet(b, 160))
	}
	var out []Movement
	bad := 0
	for _, row := range v.D {
		if len(row) < 2 {
			bad++
			continue
		}
		id, _ := row[0].(float64)
		label, _ := row[1].(string)
		from, to, arm, sub, ok := ParseMovement(label)
		if !ok {
			bad++
			continue
		}
		out = append(out, Movement{int(id), label, from, to, arm, sub})
	}
	return out, bad, nil
}

// SignalGroups lists the phases of an intersection (raw rows).
func (o *Omnia) SignalGroups(ctx context.Context, intersectionID int) ([]byte, error) {
	return o.postJSON(ctx, "/IntersectionView.aspx/GetSignalGroupList", map[string]int{"intersection_id": intersectionID})
}

// TSD calls one of the corridor handlers.
func (o *Omnia) TSD(ctx context.Context, handler string, q url.Values) ([]byte, error) {
	return o.get(ctx, "/"+handler, q)
}

// Strategies lists StrategyManager strategies.
func (o *Omnia) Strategies(ctx context.Context) ([]byte, error) {
	return o.get(ctx, "/StrategyManager/StrategyManager/GetAllStrategies", url.Values{"start": {"0"}, "limit": {"100"}})
}

// RealTime returns one of the live alarm/event lists.
func (o *Omnia) RealTime(ctx context.Context, action string) ([]byte, error) {
	return o.get(ctx, "/RealTime.ashx", url.Values{"action": {action}, "page": {"1"}, "start": {"0"}, "limit": {"100"}})
}

// Corridors lists the corridors.
func (o *Omnia) Corridors(ctx context.Context) ([]byte, error) {
	return o.get(ctx, "/CorridorSelectorHandler.ashx", url.Values{"objType": {"controller"}, "currentPage": {"1"}, "rowsPerPage": {"100"}, "request": {"getCorridors"}})
}

// CorridorSections lists the sections of one corridor.
func (o *Omnia) CorridorSections(ctx context.Context, id int) ([]byte, error) {
	return o.get(ctx, "/CorridorEditHandler.ashx", url.Values{"request": {"getSections"}, "corridorID": {strconv.Itoa(id)}})
}

// StrategyDetail reads the inputs ("GetStrategyControlPoints") or actions ("GetStrategyData") of a strategy.
func (o *Omnia) StrategyDetail(ctx context.Context, what string, id int) ([]byte, error) {
	q := url.Values{"strategyId": {strconv.Itoa(id)}}
	if what == "GetStrategyControlPoints" {
		q.Set("start", "0")
		q.Set("limit", "50")
	}
	return o.get(ctx, "/StrategyManager/StrategyManager/"+what, q)
}
