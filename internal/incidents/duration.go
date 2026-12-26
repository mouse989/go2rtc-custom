package incidents

// duration.go — how long an incident lasted, from Time (when it was reported) to EndTime (when a
// person pressed "✓ kết thúc"), and the per-point statistics built on it.
//
// Not every closed incident has a usable duration:
//   - open incidents (EndTime == nil) have not ended yet → only the time elapsed so far;
//   - incidents closed by the one-off legacy backfill (EndedBy == migratedEndedBy) were given
//     EndTime = Time because their real end was never recorded → "ended, duration unknown";
//   - an EndTime before Time (the start was edited afterwards) is ignored.
// Those are counted but never averaged, so they cannot drag the statistics towards zero.

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Status values of an incident.
const (
	StatusOpen         = "open"          // still going on
	StatusEnded        = "ended"         // ended, duration known
	StatusEndedUnknown = "ended_unknown" // ended, but the real end time was never recorded
)

// Status classifies the incident (see the package comment above).
func (in *Incident) Status() string {
	if in.EndTime == nil {
		return StatusOpen
	}
	if in.EndedBy == migratedEndedBy || in.EndTime.Before(in.Time) {
		return StatusEndedUnknown
	}
	return StatusEnded
}

// Duration is Time → EndTime for an ended incident with a recorded end.
func (in *Incident) Duration() (time.Duration, bool) {
	if in.Status() != StatusEnded {
		return 0, false
	}
	return in.EndTime.Sub(in.Time), true
}

// decorate fills the derived, never-stored fields (DurationMin / OpenMin).
func (in *Incident) decorate(now time.Time) {
	in.DurationMin, in.OpenMin = nil, nil
	switch in.Status() {
	case StatusEnded:
		d, _ := in.Duration()
		m := roundMin(d)
		in.DurationMin = &m
	case StatusOpen:
		if e := now.Sub(in.Time); e >= 0 {
			m := roundMin(e)
			in.OpenMin = &m
		}
	}
}

func roundMin(d time.Duration) float64 { return math.Round(d.Minutes()*10) / 10 }

// FormatDuration renders minutes the way people read them: "45 phút", "2 giờ 5 phút", "1 ngày 3 giờ".
func FormatDuration(min float64) string {
	m := int(math.Round(min))
	switch {
	case m < 1:
		return "< 1 phút"
	case m < 60:
		return fmt.Sprintf("%d phút", m)
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%d giờ", m/60)
		}
		return fmt.Sprintf("%d giờ %d phút", m/60, m%60)
	}
	d, h := m/(24*60), m/60%24
	if h == 0 {
		return fmt.Sprintf("%d ngày", d)
	}
	return fmt.Sprintf("%d ngày %d giờ", d, h)
}

// ── statistics ─────────────────────────────────────────────────────────

// DurStat aggregates a group of incidents (one location, one category, or everything).
type DurStat struct {
	Key       string  `json:"key"`
	Label     string  `json:"label"`
	Lat       float64 `json:"lat,omitempty"` // first coordinate seen in the group
	Lng       float64 `json:"lng,omitempty"`
	Count     int     `json:"count"`     // all incidents
	Ended     int     `json:"ended"`     // ended with a known duration (these feed the averages)
	Open      int     `json:"open"`      // still going on
	Unknown   int     `json:"unknown"`   // ended, real end never recorded
	TotalMin  float64 `json:"totalMin"`  // sum of the known durations
	AvgMin    float64 `json:"avgMin"`    // over Ended
	MedianMin float64 `json:"medianMin"` // over Ended
	MaxMin    float64 `json:"maxMin"`    // longest known duration
	LastTime  string  `json:"lastTime,omitempty"`
	durs      []float64
	last      time.Time
}

// DurationReport is the answer of /api/incidents/duration-stats.
type DurationReport struct {
	Overall    DurStat   `json:"overall"`
	ByLocation []DurStat `json:"byLocation"` // longest total first
	ByCategory []DurStat `json:"byCategory"`
}

func (s *DurStat) add(in *Incident) {
	s.Count++
	if in.Time.After(s.last) {
		s.last = in.Time
	}
	if s.Lat == 0 && s.Lng == 0 && (in.Lat != 0 || in.Lng != 0) {
		s.Lat, s.Lng = in.Lat, in.Lng
	}
	switch in.Status() {
	case StatusOpen:
		s.Open++
	case StatusEndedUnknown:
		s.Unknown++
	default:
		d, _ := in.Duration()
		m := d.Minutes()
		s.Ended++
		s.TotalMin += m
		s.MaxMin = math.Max(s.MaxMin, m)
		s.durs = append(s.durs, m)
	}
}

func (s *DurStat) finish() {
	s.TotalMin = math.Round(s.TotalMin*10) / 10
	s.MaxMin = math.Round(s.MaxMin*10) / 10
	if s.Ended > 0 {
		s.AvgMin = math.Round(s.TotalMin/float64(s.Ended)*10) / 10
		sort.Float64s(s.durs)
		n := len(s.durs)
		if n%2 == 1 {
			s.MedianMin = s.durs[n/2]
		} else {
			s.MedianMin = (s.durs[n/2-1] + s.durs[n/2]) / 2
		}
		s.MedianMin = math.Round(s.MedianMin*10) / 10
	}
	if !s.last.IsZero() {
		s.LastTime = s.last.In(vnLocation).Format(time.RFC3339)
	}
	s.durs = nil
}

// locationKey: incidents at the same place are grouped by their typed location (case/space-insensitive);
// without one, by the coordinate rounded to ~11 m; otherwise they share an "unknown" bucket.
func locationKey(in *Incident) (key, label string) {
	if loc := strings.TrimSpace(in.Location); loc != "" {
		return strings.ToLower(strings.Join(strings.Fields(loc), " ")), strings.Join(strings.Fields(loc), " ")
	}
	if in.Lat != 0 || in.Lng != 0 {
		l := fmt.Sprintf("(%.4f, %.4f)", in.Lat, in.Lng)
		return l, l
	}
	return "", "(Không rõ vị trí)"
}

// ComputeDurationStats groups list by location and by category.
func ComputeDurationStats(list []*Incident) *DurationReport {
	rep := &DurationReport{Overall: DurStat{Key: "all", Label: "Tất cả"}, ByLocation: []DurStat{}, ByCategory: []DurStat{}}
	loc, cat := map[string]*DurStat{}, map[string]*DurStat{}
	for _, in := range list {
		rep.Overall.add(in)
		k, l := locationKey(in)
		if loc[k] == nil {
			loc[k] = &DurStat{Key: k, Label: l}
		}
		loc[k].add(in)
		c := strings.TrimSpace(in.Category)
		if c == "" {
			c = "(Không rõ thể loại)"
		}
		if cat[c] == nil {
			cat[c] = &DurStat{Key: c, Label: c}
		}
		cat[c].add(in)
	}
	rep.Overall.finish()
	collect := func(m map[string]*DurStat) []DurStat {
		out := make([]DurStat, 0, len(m))
		for _, s := range m {
			s.finish()
			out = append(out, *s)
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].TotalMin != out[j].TotalMin {
				return out[i].TotalMin > out[j].TotalMin
			}
			if out[i].Count != out[j].Count {
				return out[i].Count > out[j].Count
			}
			return out[i].Label < out[j].Label
		})
		return out
	}
	rep.ByLocation, rep.ByCategory = collect(loc), collect(cat)
	return rep
}
