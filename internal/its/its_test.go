package its

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestVectors(t *testing.T) {
	lat, lon := MercatorToWGS84(11876766.3440404, 1207559.93581674)
	if math.Abs(lat-10.783464) > 1e-5 || math.Abs(lon-106.690807) > 1e-5 {
		t.Fatalf("mercator: %f %f", lat, lon)
	}
	if got := SubscribeCommand(1006); got != "0301EE0300000100000000000001000000" {
		t.Fatalf("command 1006: %s", got)
	}
	if got := SubscribeCommand(7008); got != "0301601B00000100000000000001000000" {
		t.Fatalf("command 7008: %s", got)
	}
	from, to, arm, sub, ok := ParseMovement("  7003-  7008- 2- 1")
	if !ok || from != 7003 || to != 7008 || arm != 2 || sub != 1 {
		t.Fatalf("movement: %d %d %d %d %v", from, to, arm, sub, ok)
	}
	body := "601B0000" + "40" + "01" + "0103" + strings.Repeat("00", 62) + "540B0A0106000A01"
	f, err := DecodeSignalFrame("020A0C0776548A60000000001B010109040E", body)
	if err != nil {
		t.Fatal(err)
	}
	if f.ControllerID != 7008 || f.Time != "2027-01-01T09:04:14+07:00" || f.CycleLength != 84 || f.CycleCounter != 10 ||
		f.Mode != 6 || f.PlanID != 10 || f.Stage != 1 || len(f.SignalGroups) != 64 ||
		f.SignalGroups[0].Color != "GREEN" || f.SignalGroups[1].Color != "RED" {
		t.Fatalf("frame: %+v", f)
	}
	if _, err := DecodeSignalFrame("00", "00"); err == nil {
		t.Fatal("short frame must fail")
	}
}

func TestDecodeUTF16(t *testing.T) {
	if got := DecodeText([]byte{0xFF, 0xFE, 'a', 0, 0xE9, 0}); got != "aé" {
		t.Fatalf("%q", got)
	}
}

// Every write endpoint named in the specifications must be refused before it leaves.
func TestWritesAreBlocked(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	cases := []struct {
		rules  []Rule
		method string
		target string
	}{
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/TSDEditorHandler.ashx?action=destroygroupsdata&configurationId=1"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/TSDEditorHandler.ashx?action=getconfdata&action=createconfdata"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/AlarmsHandler.ashx?request=ack"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/NotificationSideBarHandler.ashx?request=SaveNote"},
		{omniaRules("/Omnia/WebDesktopApp"), "POST", "/Omnia/WebDesktopApp/UserCommandsPanel.aspx"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/GreenStreetCommandHandler.ashx"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/CorridorEditHandler.ashx?request=deleteCorridor&corridorID=1"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/StrategyManager/StrategyManager/Toggle?strategyId=1"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/x/..%2f..%2fRealTime.ashx"},
		{calendarRules("/CalendarEditor"), "GET", "/CalendarEditor/AspFiles/sendPatterns.asp"},
		{calendarRules("/CalendarEditor"), "GET", "/CalendarEditor/AspFiles/deleteSlot.asp?slot=1"},
		{calendarRules("/CalendarEditor"), "POST", "/CalendarEditor/AspFiles/vista5.asp?slot=1&pattern=602"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/CorridorSelectorHandler.ashx?request=deleteCorridor&corridorID=1"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/Omnia/WebDesktopApp/RealTime.ashx?action=ackalarm"},
		{omniaRules("/Omnia/WebDesktopApp"), "GET", "/StrategyManager/StrategyManager/Disable?strategyId=1"},
		{omniaRules("/Omnia/WebDesktopApp"), "POST", "/StrategyManager/StrategyManager/GetStrategyData?strategyId=1"},
		{neoRules("", "its2"), "POST", "/api/users"},
		{neoRules("", "its2"), "DELETE", "/api/groups/1"},
		{neoRules("", "its2"), "POST", "/api/importer/locations"},
		{neoRules("", "its2"), "PUT", "/api/devices"},
	}
	for _, c := range cases {
		g := &Guard{Scheme: "http", Host: u.Host, Rules: c.rules}
		_, err := send(context.Background(), newClient(g, nil), c.method, srv.URL+c.target, nil, nil)
		if err == nil {
			t.Errorf("%s %s was allowed", c.method, c.target)
		}
	}
	// another server, even with an allowed path
	g := &Guard{Scheme: "http", Host: "10.0.0.1", Rules: omniaRules("")}
	if _, err := newClient(g, nil).Get(srv.URL + "/RealTime.ashx?action=checkUserIsStillActive"); !errors.Is(err, ErrBlocked) {
		t.Errorf("other host: %v", err)
	}
	if hits != 0 {
		t.Fatalf("%d blocked requests reached the server", hits)
	}
}

func TestParseBase(t *testing.T) {
	for _, bad := range []string{"", "10.0.0.1/x", "ftp://a", "http://user:pw@host", "http://host/?a=1"} {
		if _, err := ParseBase(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
