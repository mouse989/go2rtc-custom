// Package its holds the READ-ONLY clients for the city's signal/sensor systems (Omnia,
// CalendarEditor, NeoosVDS). Every HTTP request goes through Guard, which only lets a fixed
// list of read calls reach the configured server — several of these systems use one handler
// for both reading and writing (or POST for reads), so "don't call write APIs" has to be
// enforced in code rather than left to each caller.
package its

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// ErrBlocked is returned when a request is not on the read-only list.
var ErrBlocked = errors.New("yêu cầu bị chặn: không nằm trong danh sách chỉ đọc")

// Step is one HTTP exchange, safe to show and to save (no headers, no bodies, no secrets).
type Step struct {
	Method string `json:"method"`
	Path   string `json:"path"`
	Status int    `json:"status"`
	Millis int64  `json:"ms"`
	Bytes  int    `json:"bytes"`
	Error  string `json:"error,omitempty"`
}

// Rule allows one method + path. Params lists the only query keys accepted and what their
// values may look like; AnyParams is for login pages whose parameters the server chooses.
type Rule struct {
	Method    string
	Path      string // exact path on the host (matched case-insensitively, as IIS does)
	Params    map[string]*regexp.Regexp
	Required  []string
	AnyParams bool // also hides the query from Step
}

// Guard is the http.RoundTripper that enforces the rules.
type Guard struct {
	Scheme, Host string
	Rules        []Rule
	Next         http.RoundTripper
	OnStep       func(Step)
}

func (g *Guard) match(req *http.Request) (*Rule, error) {
	u := req.URL
	if !strings.EqualFold(u.Scheme, g.Scheme) || !strings.EqualFold(u.Host, g.Host) {
		return nil, fmt.Errorf("%w: máy chủ khác (%s)", ErrBlocked, u.Host)
	}
	// An escaped or dotted path could resolve to something else on the server.
	if strings.Contains(u.Path, "..") || strings.Contains(u.Path, "\\") || strings.Contains(strings.ToLower(u.RawPath), "%2f") {
		return nil, fmt.Errorf("%w: đường dẫn không hợp lệ", ErrBlocked)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, fmt.Errorf("%w: tham số không hợp lệ", ErrBlocked)
	}
next:
	for i := range g.Rules {
		rule := &g.Rules[i]
		if rule.Method != req.Method || !strings.EqualFold(rule.Path, u.Path) {
			continue
		}
		if !rule.AnyParams {
			for k, v := range q {
				re, ok := rule.Params[k]
				if !ok || len(v) != 1 || !re.MatchString(v[0]) {
					continue next
				}
			}
			for _, k := range rule.Required {
				if q.Get(k) == "" {
					continue next
				}
			}
		}
		return rule, nil
	}
	return nil, fmt.Errorf("%w: %s %s", ErrBlocked, req.Method, u.Path)
}

// RoundTrip implements http.RoundTripper.
func (g *Guard) RoundTrip(req *http.Request) (*http.Response, error) {
	rule, err := g.match(req)
	if err != nil {
		g.step(Step{Method: req.Method, Path: req.URL.Path, Error: err.Error()})
		return nil, err
	}
	path := req.URL.Path
	if !rule.AnyParams && req.URL.RawQuery != "" {
		path += "?" + req.URL.RawQuery
	}
	start := time.Now()
	res, err := g.Next.RoundTrip(req)
	s := Step{Method: req.Method, Path: path, Millis: time.Since(start).Milliseconds()}
	if err != nil {
		s.Error = cleanNetError(err)
		g.step(s)
		return nil, err
	}
	// Read here so the step can report the size; 64 MB is far above any real reply.
	body, err := io.ReadAll(io.LimitReader(res.Body, 64<<20))
	_ = res.Body.Close()
	s.Status, s.Bytes, s.Millis = res.StatusCode, len(body), time.Since(start).Milliseconds()
	if err != nil {
		s.Error = cleanNetError(err)
		g.step(s)
		return nil, err
	}
	g.step(s)
	res.Body = io.NopCloser(bytes.NewReader(body))
	return res, nil
}

func (g *Guard) step(s Step) {
	if g.OnStep != nil {
		g.OnStep(s)
	}
}

// cleanNetError drops the URL that net/url puts in front of errors (it may carry a query).
func cleanNetError(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err.Error()
	}
	return err.Error()
}

// ParseBase validates a configured base URL.
func ParseBase(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" {
		return nil, fmt.Errorf("địa chỉ không hợp lệ: cần dạng http://máy-chủ/đường-dẫn")
	}
	return u, nil
}

// newClient builds a client that never follows redirects by itself (each hop is checked and
// followed by the caller) and never uses a proxy: these are LAN servers receiving passwords.
func newClient(g *Guard, tr *http.Transport) *http.Client {
	if tr == nil {
		tr = &http.Transport{}
	}
	tr.Proxy = nil
	tr.DialContext = (&net.Dialer{Timeout: 8 * time.Second}).DialContext
	tr.ResponseHeaderTimeout = 60 * time.Second
	g.Next = tr
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Transport:     g,
		Jar:           jar,
		Timeout:       90 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

type reply struct {
	status   int
	location string
	body     []byte
	header   http.Header
}

func send(ctx context.Context, c *http.Client, method, rawURL string, header map[string]string, body []byte) (reply, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		return reply{}, errors.New("không tạo được yêu cầu")
	}
	req.Header.Set("User-Agent", "utmc-readonly")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlocked) {
			return reply{}, fmt.Errorf("%w%s", ErrBlocked, strings.TrimPrefix(cleanNetError(err), ErrBlocked.Error()))
		}
		return reply{}, errors.New("lỗi kết nối: " + cleanNetError(err))
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return reply{}, errors.New("lỗi đọc phản hồi: " + err.Error())
	}
	return reply{status: res.StatusCode, location: res.Header.Get("Location"), body: b, header: res.Header}, nil
}

var (
	reNum  = regexp.MustCompile(`^\d{1,12}$`)
	reAny  = regexp.MustCompile(`^[^\r\n]{0,400}$`)
	reWord = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,60}$`)
)

func oneOf(values ...string) *regexp.Regexp {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = regexp.QuoteMeta(v)
	}
	return regexp.MustCompile(`^(?:` + strings.Join(quoted, "|") + `)$`)
}
