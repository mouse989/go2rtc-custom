package itslab

// Stand-ins for the three city systems, built from the ingestion specifications.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/gorilla/websocket"
)

const (
	mockUser      = "nguoi.thu"
	mockPass      = "M@t-khau-that-9"
	mockSession   = "sess-abcdef123456"
	mockAuth      = "AUTHCOOKIE0123456789ABCDEF"
	mockViewState = "/wEPDwUKMTIzNDU2Nzg5MGRk"
	mockAccess    = "eyJhbGciOiJSUzI1NiJ9.eyJyZWFsbV9hY2Nlc3MiOnsicm9sZXMiOlsiVklFV0VSIl19fQ.c2lnbmF0dXJl"
	mockRefresh   = "refresh-token-very-secret"
)

const omniaBase = "/Omnia/WebDesktopApp"

// mockEmptyLayers makes every map layer empty.
var mockEmptyLayers bool

func mockOmnia() http.Handler {
	mux := http.NewServeMux()
	login := omniaBase + "/Frontend/2/Default.aspx"
	authed := func(r *http.Request) bool {
		c, err := r.Cookie(".ASPXAUTH")
		return err == nil && c.Value == mockAuth
	}
	mux.HandleFunc(login, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.SetCookie(w, &http.Cookie{Name: "ASP.NET_SessionId", Value: mockSession, Path: "/"})
			fmt.Fprintf(w, `<form><input type="hidden" name="__VIEWSTATE" id="__VIEWSTATE" value="%s" />
<input value="AB12" name="__VIEWSTATEGENERATOR" type="hidden"/><input type="hidden" name="__EVENTVALIDATION" value="%s"/></form>`, mockViewState, mockViewState)
			return
		}
		_ = r.ParseForm()
		if r.Form.Get("txtUsername") != mockUser || r.Form.Get("txtPassword") != mockPass || r.Form.Get("__VIEWSTATE") != mockViewState {
			fmt.Fprint(w, "<html>Wrong password</html>")
			return
		}
		http.SetCookie(w, &http.Cookie{Name: ".ASPXAUTH", Value: mockAuth, Path: "/"})
		http.Redirect(w, r, omniaBase+"/Default.aspx", http.StatusFound)
	})
	// Like the real server: the session is only usable after the landing page.
	var landed sync.Map
	handle := func(path string, h http.HandlerFunc) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if !authed(r) {
				http.Redirect(w, r, login, http.StatusFound)
				return
			}
			h(w, r)
		})
	}
	handle(omniaBase+"/Default.aspx", func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie(".ASPXAUTH")
		landed.Store(c.Value, true)
		fmt.Fprint(w, `<html>ban do</html>`)
	})
	handle(omniaBase+"/ServerTimeHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("client_ip") == "" {
			http.Error(w, "Object reference not set", 500)
			return
		}
		fmt.Fprint(w, time.Now().In(vnTime).Format("2006-01-02T15:04:05"))
	})
	handle(omniaBase+"/RealTime.ashx", func(w http.ResponseWriter, r *http.Request) {})
	handle(omniaBase+"/MapViewHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		hash := r.URL.Query().Get("hashAllData")
		if _, ok := landed.Load(mockAuth); !ok || mockEmptyLayers {
			fmt.Fprint(w, `{"type":"FeatureCollection","features":[],"hashAllData":"E","changed":"true"}`)
			return
		}
		if r.URL.Query().Get("layerid") == "detectionunits" {
			du := func(code, desc, status string, x float64) map[string]any {
				return map[string]any{"geometry": map[string]any{"coordinates": []float64{x, 1207559.93}},
					"properties": map[string]any{"code": code, "description": desc, "status": status}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"changed": "true", "hashAllData": "D1", "features": []any{
				du("103907", "DU VDS 10.39.7", "Up", 11876766.34),      // matches
				du("013499", "DU VDS 1.34.18", "No info", 11876766.34), // wrong code
				du("200801", "DU VDS 20.8.1", "Up", 11876766.34),       // not in NeoosVDS
			}})
			return
		}
		changed, features := "true", []any{}
		if hash == "H1" {
			changed = "false"
		} else {
			for i, id := range []int{1006, 7008, 7009} {
				features = append(features, map[string]any{
					"geometry": map[string]any{"coordinates": []float64{11876766.34 + float64(i*200), 1207559.93}},
					"properties": map[string]any{"controllerid": id, "roadsideunitid": id, "intersectionid": id + i, "controllerexternalcode": "  " + fmt.Sprint(id),
						"title": "Nút " + fmt.Sprint(id), "controllerstatus": "On", "controllerstatusid": 1, "roadsideunitstatus": "Up",
						"controlleroperationmode": "Centralized", "controlleroperationmodeid": 6, "controllerplan": "66 ", "servicerequestnotes": "Liên hệ ông A 0909"},
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"changed": changed, "hashAllData": "H1", "features": features})
	})
	handle(omniaBase+"/GroupStatusPage.aspx", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<html><input name="__VIEWSTATE" value="%s"/>Xin chao %s
<script>
var _serverWSport = 80;
var _vElements = [{controller:1006,type:'SG',id:1,description:'A1 &#272;i th&#7859;ng'},{controller:1006,type:'SG',id:2,description:'B1'},{controller:1006,type:'DT',id:1,description:'DT1'}];
</script></html>`, mockViewState, mockUser)
	})
	handle(omniaBase+"/GroupStatusPage.aspx/GetControllerStatus", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"d":["UP","CONTR. CENTR.","10 - ","84s"]}`)
	})
	handle(omniaBase+"/IntersectionView.aspx/GetMovementList", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"d":[[700821,"  7009-  7008- 2- 1"],[700822,"   127-  7008- 4- 1"]]}`)
	})
	handle(omniaBase+"/IntersectionView.aspx/GetSignalGroupList", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"d":[[1,"A1"]]}`)
	})
	handle(omniaBase+"/NotificationSideBarHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"GUID":"g1","Severity":3,"Description":"=cmd()","StartTime":"2027-01-01T01:00:00Z","DeviceCode":" 1006"}]`)
	})
	handle(omniaBase+"/TSDSelectorHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"total":1,"list":[{"ConfigurationID":123,"Description":"Tuyến A","DefaultSpeed":40,"NumOfGroups":5,"TotalDistance":1800,"userName":"someone"}]}`)
	})
	data := func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[1,2,3]}`) }
	handle(omniaBase+"/CorridorSelectorHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"Count":1,"list":[{"CorridorID":2,"Description":"C01"}]}`)
	})
	handle(omniaBase+"/CorridorEditHandler.ashx", data)
	handle("/StrategyManager/StrategyManager/GetStrategyControlPoints", data)
	handle("/StrategyManager/StrategyManager/GetStrategyData", data)
	handle(omniaBase+"/TSDEditorHandler.ashx", data)
	handle(omniaBase+"/TSDViewerHandler.ashx", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("action") == "getIntersections" {
			fmt.Fprint(w, `{"list":[{"ControllerID":9011,"SignalGroupID":1,"AbsoluteDistance":0},{"ControllerID":7008,"SignalGroupID":1,"AbsoluteDistance":695}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[1,2,3]}`)
	})
	handle("/StrategyManager/StrategyManager/GetAllStrategies", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"total":1,"list":[{"strategyId":14,"description":"Dien Bien Phu","priority":1}]}`)
	})

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	mux.HandleFunc("/WCM", func(w http.ResponseWriter, r *http.Request) {
		if !authed(r) || r.Header.Get("Sec-WebSocket-Extensions") != "" {
			http.Error(w, "no", 401)
			return
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		_, cmd, err := c.ReadMessage()
		if err != nil || len(cmd) != 34 || !strings.HasPrefix(string(cmd), "0301") {
			return
		}
		_ = c.WriteJSON(map[string]any{"MessageId": 1, "Header": "00"})
		for i := range 3 {
			id := make([]byte, 4)
			binary.LittleEndian.PutUint32(id, 1006)
			body := fmt.Sprintf("%X4001%02X03%s540B%02X0106000A01", id, 1+i%2*2, strings.Repeat("00", 62), 10+i)
			_ = c.WriteJSON(map[string]any{"MessageId": 2, "Header": "020A0C0776548A60000000001B010109040E", "Body": body})
		}
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	})
	return mux
}

func utf16le(s string) []byte {
	out := []byte{0xFF, 0xFE}
	for _, u := range utf16.Encode([]rune(s)) {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return out
}

func mockCalendar() http.Handler {
	var lock sync.Mutex
	last := map[string]string{} // session → last page
	n := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/CalendarEditor/", func(w http.ResponseWriter, r *http.Request) {
		page := strings.TrimPrefix(r.URL.Path, "/CalendarEditor/")
		lock.Lock()
		defer lock.Unlock()
		sid := ""
		if c, err := r.Cookie("ASPSESSIONID"); err == nil {
			sid = c.Value
		}
		if page == "" {
			n++
			http.SetCookie(w, &http.Cookie{Name: "ASPSESSIONID", Value: fmt.Sprintf("cal%d", n), Path: "/"})
			fmt.Fprint(w, "<html></html>")
			return
		}
		if sid == "" {
			w.WriteHeader(500)
			return
		}
		prev := last[sid]
		last[sid] = page
		out := ""
		switch page {
		case "AspFiles/vista1.asp":
			out = `<select id="elencoMicro"><option value="1006">1006 Nút A</option><option value="7008">7008 Nút B</option></select>`
		case "AspFiles/vista2.asp":
			out = `<table><tr id="r602"><td>GreenZone20</td><td>46</td></tr><tr id="r603"><td>GreenZone18</td><td>59</td></tr></table>`
		case "AspFiles/vista3.asp":
			out = `<div onclick="onDettaglioIntervallo(11)">05:30</div><div onclick="onDettaglioIntervallo(12)">07:10</div>`
		case "AspFiles/vista5.asp":
			if prev != "AspFiles/vista3.asp" {
				w.WriteHeader(500)
				return
			}
			out = `<input type="hidden" name="sh" value="05"><input type="hidden" name="sm" value="30"><input type="hidden" name="eh" value="07"><input type="hidden" name="em" value="10">
<select name="action"><option value="68">Đêm</option><option value="69" selected>Thấp điểm</option></select>`
		case "AspFiles/vista6.asp":
			if prev != "AspFiles/vista5.asp" {
				w.WriteHeader(500)
				return
			}
			out = `<table><tr><td>7008</td><td>69</td></tr></table>`
		case "AspFiles/vista9.asp":
			out = `<select id="elencoMicro"><option value="7008" selected>7008</option><option value="1006">1006</option></select>`
		case "AspFiles/vista4.asp":
			out = `<table><tr><td>Thứ Sáu</td><td>69</td></tr></table>`
		case "AspFiles/vista7.asp", "AspFiles/vista8.asp":
			out = `<table><tr><td>01/01</td></tr></table>`
		default:
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write(utf16le("<html>" + out + "</html>"))
	})
	return mux
}

func mockVDS() http.Handler {
	var lock sync.Mutex
	challenge := ""
	mux := http.NewServeMux()
	kc := "/auth/realms/its2"
	mux.HandleFunc("/assets/appconfig.json", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"keycloak":{"realm":"its2","clientId":"neoos-vds"}}`)
	})
	mux.HandleFunc(kc+"/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"issuer":"x"}`) })
	mux.HandleFunc(kc+"/protocol/openid-connect/auth", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		lock.Lock()
		challenge = q.Get("code_challenge")
		lock.Unlock()
		fmt.Fprintf(w, `<form action="%s/login-actions/authenticate?session_code=abc&amp;state=%s&amp;redirect_uri=%s" method="post" id="kc-form-login"></form>`,
			kc, q.Get("state"), q.Get("redirect_uri"))
	})
	mux.HandleFunc(kc+"/login-actions/authenticate", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("username") != mockUser || r.PostForm.Get("password") != mockPass {
			fmt.Fprint(w, `<form id="kc-form-login" action="x">Invalid</form>`)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("%s?state=%s&code=CODE-123456", r.URL.Query().Get("redirect_uri"), r.URL.Query().Get("state")), http.StatusFound)
	})
	mux.HandleFunc(kc+"/protocol/openid-connect/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") == "authorization_code" {
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			lock.Lock()
			ok := base64.RawURLEncoding.EncodeToString(sum[:]) == challenge && r.PostForm.Get("code") == "CODE-123456"
			lock.Unlock()
			if !ok {
				http.Error(w, `{"error":"invalid_grant"}`, 400)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": mockAccess, "refresh_token": mockRefresh, "expires_in": 300, "refresh_expires_in": 1800})
	})
	api := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+mockAccess {
				http.Error(w, "unauthorized", 401)
				return
			}
			fmt.Fprint(w, body)
		})
	}
	api("/api/users/me", `{"username":"`+mockUser+`","email":"someone@example.com","fullName":"Nguyen Van B","chartPermissions":["vehicle"]}`)
	api("/api/location", `[{"id":"r1","name":"Tuyến 1","children":[{"id":"VDS_10.39.7","fullName":"Điểm A","totalLane":4},{"id":"VDS_1.34.18","fullName":"Điểm B","totalLane":2}]}]`)
	api("/api/devices", `{"locations":[{"children":[{"id":"VDS_10.39.7","lat":10.78,"lng":106.69,"isActive":true,"responsible":"Ông C"}]}]}`)
	api("/api/devices/status", `{"generated_at":"2027-01-01T11:00:00+07:00","summary":{"running":2},"devices":[{"camera_id":"VDS_10.39.7","last_active_at":"2027-01-01T03:59:00Z","status":"running"},{"camera_id":"VDS_1.34.18","last_active_at":"2027-01-01T03:00:00Z","status":"running"}]}`)
	for _, chart := range []string{"vehicle-chart", "speed-chart", "density-chart", "occupancy-chart"} {
		mux.HandleFunc("/api/data/dashboard/"+chart, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				Filters []struct {
					ZoneID string `json:"zoneId"`
				} `json:"filters"`
				Detail string `json:"detail"` // a boolean is refused, as on the real server
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Filters) == 0 || r.Header.Get("Authorization") != "Bearer "+mockAccess {
				http.Error(w, "bad", 400)
				return
			}
			ts := []string{"11:00", "11:01"}
			if chart == "vehicle-chart" {
				var data []any
				for _, f := range in.Filters {
					for _, v := range vehicleNames {
						data = append(data, map[string]any{"id": f.ZoneID, "name": v, "value": []float64{10, 20}})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ts": ts, "data": data})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ts": ts, "data": []float64{30, 32}})
		})
	}
	return mux
}

type mocks struct{ omnia, calendar, vds *httptest.Server }

func startMocks() mocks {
	return mocks{httptest.NewServer(mockOmnia()), httptest.NewServer(mockCalendar()), httptest.NewTLSServer(mockVDS())}
}

func (m mocks) close() { m.omnia.Close(); m.calendar.Close(); m.vds.Close() }
