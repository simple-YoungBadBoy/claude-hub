// Package limits keeps the subscription rate limits that Claude Code hands
// its status line command (`rate_limits` in the status line JSON): how much
// of the 5-hour and the weekly window is used and when each resets. The
// `claude-hub statusline` client forwards them; nothing else is a source.
package limits

import (
	"encoding/json"
	"fmt"
	"math"
	"sync"
	"time"
)

// Window is one rate-limit window.
type Window struct {
	Pct      float64 `json:"pct"`      // used, 0..100
	ResetsAt int64   `json:"resetsAt"` // unix seconds
}

// Report is what the status line client posts: the windows the payload had.
type Report struct {
	FiveHour *Window `json:"fiveHour,omitempty"`
	SevenDay *Window `json:"sevenDay,omitempty"`
}

// Empty reports whether the report carries no window.
func (r Report) Empty() bool { return r.FiveHour == nil && r.SevenDay == nil }

// State is what the page shows.
type State struct {
	FiveHour *Window `json:"fiveHour,omitempty"`
	SevenDay *Window `json:"sevenDay,omitempty"`
	At       int64   `json:"at,omitempty"` // unix seconds of the last report
}

// Parse reads the rate limits out of a status line payload. Windows that are
// malformed or whose reset time has passed are left out; ok=false when no
// window is left (no subscription, before the first reply, or garbage).
func Parse(payload []byte, now time.Time) (r Report, ok bool) {
	var in struct {
		RateLimits *struct {
			FiveHour json.RawMessage `json:"five_hour"`
			SevenDay json.RawMessage `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(payload, &in) != nil || in.RateLimits == nil {
		return Report{}, false
	}
	r.FiveHour = window(in.RateLimits.FiveHour, now)
	r.SevenDay = window(in.RateLimits.SevenDay, now)
	return r, !r.Empty()
}

func window(raw json.RawMessage, now time.Time) *Window {
	var w struct {
		Pct      *float64 `json:"used_percentage"`
		ResetsAt *float64 `json:"resets_at"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &w) != nil || w.Pct == nil || w.ResetsAt == nil {
		return nil
	}
	return valid(&Window{Pct: *w.Pct, ResetsAt: int64(*w.ResetsAt)}, now)
}

// valid clamps the percentage and drops a window that is nonsense or over.
func valid(w *Window, now time.Time) *Window {
	if w == nil || math.IsNaN(w.Pct) || math.IsInf(w.Pct, 0) || w.Pct < 0 || w.ResetsAt <= now.Unix() {
		return nil
	}
	// a reset more than eight days out is not a 5-hour or weekly window
	if w.ResetsAt > now.Add(8*24*time.Hour).Unix() {
		return nil
	}
	return &Window{Pct: math.Min(math.Round(w.Pct*10)/10, 100), ResetsAt: w.ResetsAt}
}

// Thresholds of the 5-hour window that are announced, once per window each.
var Thresholds = []float64{80, 95}

// Alert is a threshold the 5-hour window just crossed.
type Alert struct {
	Level    float64
	Pct      float64
	ResetsAt int64
}

// Text is the notification for the alert.
func (a Alert) Text(now time.Time) (title, body string) {
	title = fmt.Sprintf("⚠️ 5 小时额度已用 %.0f%%", a.Pct)
	body = ResetText(a.ResetsAt, now)
	if a.Level >= 95 {
		body = "快用完了，" + body
	}
	return title, body
}

// ResetText says when a window resets, relative to now: "2 小时 10 分后重置".
func ResetText(resetsAt int64, now time.Time) string {
	d := time.Unix(resetsAt, 0).Sub(now)
	if d < time.Minute {
		return "马上重置"
	}
	m := int(d.Round(time.Minute).Minutes())
	switch {
	case m < 60:
		return fmt.Sprintf("%d 分钟后重置", m)
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%d 小时后重置", m/60)
		}
		return fmt.Sprintf("%d 小时 %d 分后重置", m/60, m%60)
	}
	return fmt.Sprintf("%d 天 %d 小时后重置", m/(24*60), m%(24*60)/60)
}

// sameWindow: reset times read from different requests may differ a little;
// a new 5-hour window resets hours later.
func sameWindow(a, b int64) bool { return a != 0 && b != 0 && math.Abs(float64(a-b)) < 30*60 }

// Tracker holds the latest values.
type Tracker struct {
	Now func() time.Time
	// Heartbeat: a report that changes nothing is still announced when the
	// last announcement is older than this, so the page's "how old" stays true.
	Heartbeat time.Duration

	mu        sync.Mutex
	cur       State
	announced State
	alerted   map[float64]int64 // threshold → resetsAt of the window it fired for
}

func New() *Tracker {
	return &Tracker{Now: time.Now, Heartbeat: time.Minute, alerted: map[float64]int64{}}
}

// Update takes a report. changed says whether the state is worth announcing;
// alerts are the 5-hour thresholds crossed for the first time in this window.
// A window missing from the report is kept until its own reset passes.
func (t *Tracker) Update(r Report) (changed bool, alerts []Alert) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.Now()
	t.expire(now)
	r.FiveHour, r.SevenDay = valid(r.FiveHour, now), valid(r.SevenDay, now)
	if r.Empty() {
		return false, nil
	}
	if r.FiveHour != nil {
		t.cur.FiveHour = r.FiveHour
	}
	if r.SevenDay != nil {
		t.cur.SevenDay = r.SevenDay
	}
	t.cur.At = now.Unix()
	if w := t.cur.FiveHour; w != nil && r.FiveHour != nil {
		var top *Alert
		for _, lv := range Thresholds {
			if w.Pct >= lv && !sameWindow(t.alerted[lv], w.ResetsAt) {
				t.alerted[lv] = w.ResetsAt
				top = &Alert{Level: lv, Pct: w.Pct, ResetsAt: w.ResetsAt}
			}
		}
		if top != nil { // crossing 80 and 95 at once is one notification
			alerts = append(alerts, *top)
		}
	}
	if !sameState(t.cur, t.announced) || now.Sub(time.Unix(t.announced.At, 0)) >= t.Heartbeat {
		t.announced = t.cur
		changed = true
	}
	return changed, alerts
}

// Expire forgets windows whose reset time has passed; true if one was.
func (t *Tracker) Expire() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.expire(t.Now()) {
		t.announced = t.cur
		return true
	}
	return false
}

func (t *Tracker) expire(now time.Time) bool {
	gone := false
	if w := t.cur.FiveHour; w != nil && w.ResetsAt <= now.Unix() {
		t.cur.FiveHour, gone = nil, true
	}
	if w := t.cur.SevenDay; w != nil && w.ResetsAt <= now.Unix() {
		t.cur.SevenDay, gone = nil, true
	}
	return gone
}

// Get returns the current state without windows that are over.
func (t *Tracker) Get() State {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.expire(t.Now())
	return t.cur
}

func sameWin(a, b *Window) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameState(a, b State) bool {
	return sameWin(a.FiveHour, b.FiveHour) && sameWin(a.SevenDay, b.SevenDay)
}
