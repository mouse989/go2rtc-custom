package its

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Calendar reads the Classic-ASP CalendarEditor. It has its own session cookie and several
// pages answer in UTF-16. Only the vista*.asp read pages are reachable (sendPatterns.asp,
// deleteSlot.asp and every POST are not on the list).
type Calendar struct {
	base *url.URL
	c    *client
}

func calendarRules(bp string) []Rule {
	page := func(n string, params ...string) Rule {
		m := map[string]*regexp.Regexp{}
		for _, p := range params {
			m[p] = reNum
		}
		return Rule{Method: "GET", Path: bp + "/AspFiles/vista" + n + ".asp", Params: m, Required: params}
	}
	v4 := page("4", "micro", "day", "month", "year")
	v4.Params["weather"], v4.Params["school"] = oneOf("S", "R", "N"), oneOf("S", "R", "N")
	return []Rule{
		{Method: "GET", Path: bp + "/"}, {Method: "GET", Path: bp}, {Method: "GET", Path: bp + "/default.asp"},
		page("1"), page("2"), page("3", "pattern"), v4, page("5", "slot", "pattern"),
		page("6", "action", "slot", "pattern"), page("7"), page("8"), page("9", "pattern"),
	}
}

// NewCalendar prepares a session.
func NewCalendar(baseURL string, onStep func(Step)) (*Calendar, error) {
	base, err := ParseBase(baseURL)
	if err != nil {
		return nil, err
	}
	g := &Guard{Scheme: base.Scheme, Host: base.Host, Rules: calendarRules(base.Path), OnStep: onStep}
	return &Calendar{base: base, c: newSession(g, nil)}, nil
}

// Start opens the server session (required before any vista page).
func (c *Calendar) Start(ctx context.Context) error {
	at, _ := url.Parse(c.base.String() + "/")
	for hop := 0; hop < 6; hop++ {
		r, err := send(ctx, c.c.http, "GET", at.String(), nil, nil)
		if err != nil {
			// The session cookie comes with the first reply; a redirect to a page we do
			// not know is not followed and does not matter.
			if hop > 0 && strings.Contains(err.Error(), ErrBlocked.Error()) {
				return nil
			}
			return err
		}
		if r.status >= 300 && r.status < 400 {
			if at, err = at.Parse(r.location); err != nil {
				return errors.New("chuyển hướng không hợp lệ")
			}
			continue
		}
		if r.status == 401 {
			return errors.New("CalendarEditor yêu cầu đăng nhập (401) — tài liệu không mô tả bước này, cần bổ sung")
		}
		if r.status != 200 {
			return fmt.Errorf("HTTP %d", r.status)
		}
		return nil
	}
	return errors.New("chuyển hướng quá nhiều lần")
}

// Page returns one vista page converted to UTF-8.
func (c *Calendar) Page(ctx context.Context, n int, q url.Values) (string, error) {
	target := fmt.Sprintf("%s/AspFiles/vista%d.asp", c.base.String(), n)
	if len(q) > 0 {
		target += "?" + q.Encode()
	}
	r, err := send(ctx, c.c.http, "GET", target, nil, nil)
	if err != nil {
		return "", err
	}
	if r.status != 200 {
		return "", fmt.Errorf("vista%d: HTTP %d", n, r.status)
	}
	return DecodeText(r.body), nil
}

// DecodeText handles UTF-16 (with BOM), UTF-8 and single-byte pages.
func DecodeText(b []byte) string {
	var order binary.ByteOrder
	switch {
	case len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE:
		order = binary.LittleEndian
	case len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF:
		order = binary.BigEndian
	case utf8.Valid(b):
		return strings.TrimPrefix(string(b), "\uFEFF")
	default:
		r := make([]rune, len(b))
		for i, x := range b {
			r[i] = rune(x)
		}
		return string(r)
	}
	u := make([]uint16, (len(b)-2)/2)
	for i := range u {
		u[i] = order.Uint16(b[2+2*i:])
	}
	return string(utf16.Decode(u))
}

var (
	reTag   = regexp.MustCompile(`(?s)<[^>]*>`)
	reTR    = regexp.MustCompile(`(?is)<tr\b([^>]*)>(.*?)</tr>`)
	reTD    = regexp.MustCompile(`(?is)<t[dh]\b[^>]*>(.*?)</t[dh]>`)
	reSlot  = regexp.MustCompile(`onDettaglioIntervallo\(\s*(?:\{\s*(?:slotId\s*:\s*)?)?['"]?(\d+)`)
	reRowID = regexp.MustCompile(`(?i)\bid\s*=\s*["']?r(\d+)`)
)

func plain(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(html.UnescapeString(reTag.ReplaceAllString(s, " ")), "\u00a0", " ")), " ")
}

// Option is one <option> of a drop-down.
type Option struct {
	Value    string `json:"value"`
	Text     string `json:"text"`
	Selected bool   `json:"selected,omitempty"`
}

var reSelect = regexp.MustCompile(`(?is)<select\b([^>]*)>(.*?)</select>`)

// SelectOptions returns the options of the <select> with the given id or name.
func SelectOptions(page, id string) []Option {
	for _, s := range reSelect.FindAllStringSubmatch(page, -1) {
		a := attrs("<x " + s[1] + ">")
		if id != "" && a["id"] != id && a["name"] != id {
			continue
		}
		var out []Option
		parts := regexp.MustCompile(`(?i)<option\b`).Split(s[2], -1)
		for _, p := range parts[1:] {
			tag, text, _ := strings.Cut(p, ">")
			a := attrs("<x " + tag + ">")
			v, has := a["value"]
			t := plain(strings.Split(text, "</")[0])
			if !has {
				v = t
			}
			out = append(out, Option{v, t, regexp.MustCompile(`(?i)\bselected\b`).MatchString(tag)})
		}
		return out
	}
	return nil
}

// Row is a table row as plain text cells.
type Row struct {
	ID    string   `json:"id,omitempty"`
	Cells []string `json:"cells"`
}

// TableRows extracts every table row (used where the exact layout is not documented).
func TableRows(page string) []Row {
	var out []Row
	for _, tr := range reTR.FindAllStringSubmatch(page, -1) {
		row := Row{}
		if m := reRowID.FindStringSubmatch(tr[1]); m != nil {
			row.ID = m[1]
		}
		for _, td := range reTD.FindAllStringSubmatch(tr[2], -1) {
			row.Cells = append(row.Cells, plain(td[1]))
		}
		if len(row.Cells) > 0 {
			out = append(out, row)
		}
	}
	return out
}

// SlotIDs lists the time slots of a pattern page (vista3).
func SlotIDs(page string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range reSlot.FindAllStringSubmatch(page, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// Inputs returns name → value of the inputs on a page.
func Inputs(page string) map[string]string { return hiddenFields(page) }
