package its

// Live signal states over Omnia's /WCM WebSocket. The only message ever sent is the
// "subscribe to live status" command built below.

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// SubscribeCommand is the 17-byte live subscription (signal groups only), as upper-case hex.
func SubscribeCommand(controllerID int) string {
	b := make([]byte, 17)
	b[0], b[1] = 0x03, 0x01 // live, start service
	binary.LittleEndian.PutUint32(b[2:6], uint32(controllerID))
	b[6] = 0x01  // polling
	b[13] = 0x01 // signal groups
	return strings.ToUpper(hex.EncodeToString(b))
}

var signalStates = map[int][2]string{
	0: {"No Info", "NO_INFO"}, 1: {"Green", "GREEN"}, 2: {"Amber", "AMBER"}, 3: {"Red", "RED"},
	4: {"Pre-Green", "AMBER"}, 5: {"Pre-Amber", "GREEN"}, 6: {"Amber-Flashing", "AMBER_FLASH"},
	7: {"Green-Flashing", "GREEN_FLASH"}, 8: {"Dark", "DARK"}, 10: {"Red-Amber", "RED_AMBER"},
	11: {"Minimum Green", "GREEN"}, 12: {"Rest Green", "GREEN"}, 13: {"Green Ext.", "GREEN"},
	14: {"Past-End-Green", "GREEN"}, 15: {"Red Clear. Min Red", "RED"}, 16: {"Rest Red", "RED"},
	17: {"Red with Req.", "RED"}, 18: {"Red with Pri.", "RED"}, 19: {"Red priv.", "RED"},
	20: {"Red (stopping)", "RED"}, 21: {"start/stop interval", "OTHER"}, 22: {"Special-1", "OTHER"},
	23: {"Special-2", "OTHER"}, 24: {"Disabled", "DARK"}, 25: {"Red Flashing", "RED_FLASH"},
	26: {"Startup 1", "OTHER"}, 27: {"Startup 2", "OTHER"}, 28: {"Startup 3", "OTHER"},
	29: {"Rest Red No Start", "RED"}, 30: {"Red Reservation", "RED"}, 31: {"Red Request No Start", "RED"},
	32: {"Max Minimum Green", "GREEN"}, 33: {"Green Ext Intergreen", "GREEN"},
	34: {"Var. Past End Green", "GREEN"}, 35: {"Variable Yellow", "AMBER"},
}

// SignalGroup is the state of one phase.
type SignalGroup struct {
	ID    int    `json:"id"`
	Code  int    `json:"stateCode"`
	State string `json:"stateName"`
	Color string `json:"color"`
}

// SignalFrame is one decoded group-status message.
type SignalFrame struct {
	ControllerID int           `json:"controllerId"`
	Time         string        `json:"timestamp"` // Omnia local time (UTC+7)
	Deciseconds  int           `json:"deciseconds"`
	HasExtended  bool          `json:"hasExtended"`
	CycleLength  int           `json:"cycleLength"`
	CycleBase    int           `json:"cycleBaseCounter"`
	CycleCounter int           `json:"cycleWorkingCounter"`
	Status       int           `json:"statusCode"`
	Mode         int           `json:"modeCode"`
	SubMode      int           `json:"subModeCode"`
	PlanID       int           `json:"planId"`
	Stage        int           `json:"stage"`
	SignalGroups []SignalGroup `json:"signalGroups"`
}

// DecodeSignalFrame decodes the Header and Body hex strings of a MessageId 2 packet.
func DecodeSignalFrame(headerHex, bodyHex string) (*SignalFrame, error) {
	h, err := hex.DecodeString(headerHex)
	if err != nil || len(h) < 18 {
		return nil, errors.New("Header không đúng dạng")
	}
	b, err := hex.DecodeString(bodyHex)
	if err != nil || len(b) < 6 {
		return nil, errors.New("Body không đúng dạng")
	}
	f := &SignalFrame{
		ControllerID: int(binary.LittleEndian.Uint32(b[0:4])),
		Time:         fmt.Sprintf("%04d-%02d-%02dT%02d:%02d:%02d+07:00", 2000+int(h[12]), h[13], h[14], h[15], h[16], h[17]),
		Deciseconds:  int(h[8]),
	}
	n, first := int(b[4]), int(b[5])
	if len(b) < 6+n {
		return nil, errors.New("Body ngắn hơn số nhóm đèn khai báo")
	}
	for i, code := range b[6 : 6+n] {
		st, ok := signalStates[int(code)]
		if !ok {
			st = [2]string{"Code " + strconv.Itoa(int(code)), "OTHER"}
		}
		f.SignalGroups = append(f.SignalGroups, SignalGroup{first + i, int(code), st[0], st[1]})
	}
	if ext := b[6+n:]; len(ext) >= 8 {
		f.HasExtended = true
		f.CycleLength, f.CycleBase, f.CycleCounter, f.Status = int(ext[0]), int(ext[1]), int(ext[2]), int(ext[3])
		f.Mode, f.SubMode, f.PlanID, f.Stage = int(ext[4]), int(ext[5]), int(ext[6]), int(ext[7])
	}
	return f, nil
}

// LiveResult is what a recording session saw.
type LiveResult struct {
	Frames     []*SignalFrame
	Messages   map[int]int // count per MessageId
	RawSamples []string    // first few raw messages, for building decoders from real data
}

// Record subscribes to one controller for the given time. Call after Login.
func (o *Omnia) Record(ctx context.Context, controllerID, wsPort int, duration time.Duration) (*LiveResult, error) {
	host := o.base.Hostname()
	port := o.base.Port()
	scheme, origin := "ws", o.base.Scheme+"://"+o.base.Host
	if o.base.Scheme == "https" {
		scheme = "wss"
	}
	if wsPort > 0 && wsPort != 80 && wsPort != 443 {
		port = strconv.Itoa(wsPort)
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	at, _ := url.Parse(o.url("/"))
	var cookies []string
	for _, ck := range o.c.http.Jar.Cookies(at) {
		cookies = append(cookies, ck.Name+"="+ck.Value)
	}
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: nil, EnableCompression: false}
	target := scheme + "://" + host + "/WCM"
	conn, res, err := d.DialContext(ctx, target, http.Header{"Origin": {origin}, "Cookie": {strings.Join(cookies, "; ")}})
	status := 0
	if res != nil {
		status = res.StatusCode
	}
	if o.c.guard.OnStep != nil {
		s := Step{Method: "WS", Path: "/WCM", Status: status}
		if err != nil {
			s.Error = err.Error()
		}
		o.c.guard.OnStep(s)
	}
	if err != nil {
		return nil, fmt.Errorf("không mở được WebSocket /WCM (HTTP %d): %w", status, err)
	}
	defer conn.Close()
	conn.SetReadLimit(1 << 20)

	out := &LiveResult{Messages: map[int]int{}}
	cmd := []byte(SubscribeCommand(controllerID))
	if err := conn.WriteMessage(websocket.TextMessage, cmd); err != nil {
		return nil, err
	}

	type msg struct {
		data []byte
		err  error
	}
	in := make(chan msg, 16)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			_, b, err := conn.ReadMessage()
			select {
			case in <- msg{b, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	end := time.After(duration)
	retry := time.After(3 * time.Second)
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-end:
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
			return out, nil
		case <-retry:
			if out.Messages[2] == 0 {
				_ = conn.WriteMessage(websocket.TextMessage, cmd)
			}
		case <-ping.C:
			_ = conn.WriteMessage(websocket.TextMessage, cmd)
		case m := <-in:
			if m.err != nil {
				return out, fmt.Errorf("WebSocket đóng sớm: %w", m.err)
			}
			if len(out.RawSamples) < 12 {
				out.RawSamples = append(out.RawSamples, string(m.data))
			}
			var p struct {
				MessageID int    `json:"MessageId"`
				Header    string `json:"Header"`
				Body      string `json:"Body"`
			}
			if json.Unmarshal(m.data, &p) != nil {
				out.Messages[-1]++
				continue
			}
			out.Messages[p.MessageID]++
			if p.MessageID == 2 && len(out.Frames) < 5000 {
				if f, err := DecodeSignalFrame(p.Header, p.Body); err == nil {
					out.Frames = append(out.Frames, f)
				}
			}
		}
	}
}
