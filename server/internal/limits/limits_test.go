package limits

import (
	"fmt"
	"testing"
	"time"
)

var now = time.Unix(1_800_000_000, 0)

func payload(rateLimits string) []byte {
	return []byte(fmt.Sprintf(`{"session_id":"abc","model":{"id":"claude-opus-5-5","display_name":"Opus"},
"context_window":{"total_input_tokens":1200,"context_window_size":200000,"used_percentage":0.6},
"cost":{"total_cost_usd":0.01}%s}`, rateLimits))
}

func TestParse(t *testing.T) {
	soon, later := now.Unix()+2*3600, now.Unix()+5*24*3600
	for _, c := range []struct {
		name  string
		in    []byte
		ok    bool
		five  *Window
		seven *Window
	}{
		{"both", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":42.04,"resets_at":%d},"seven_day":{"used_percentage":12,"resets_at":%d}}`, soon, later)),
			true, &Window{42, soon}, &Window{12, later}},
		{"five hour only", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":80,"resets_at":%d}}`, soon)),
			true, &Window{80, soon}, nil},
		{"seven day only", payload(fmt.Sprintf(`,"rate_limits":{"seven_day":{"used_percentage":3.5,"resets_at":%d}}`, later)),
			true, nil, &Window{3.5, later}},
		{"none (api key or before the first reply)", payload(""), false, nil, nil},
		{"empty object", payload(`,"rate_limits":{}`), false, nil, nil},
		{"past reset dropped", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":99,"resets_at":%d},"seven_day":{"used_percentage":50,"resets_at":%d}}`, now.Unix()-1, later)),
			true, nil, &Window{50, later}},
		{"only a past window", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":99,"resets_at":%d}}`, now.Unix())), false, nil, nil},
		{"missing fields", payload(`,"rate_limits":{"five_hour":{"used_percentage":10}}`), false, nil, nil},
		{"wrong types", payload(`,"rate_limits":{"five_hour":{"used_percentage":"10","resets_at":"soon"}}`), false, nil, nil},
		{"negative", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":-5,"resets_at":%d}}`, soon)), false, nil, nil},
		{"over 100 clamped", payload(fmt.Sprintf(`,"rate_limits":{"five_hour":{"used_percentage":104,"resets_at":%d}}`, soon)), true, &Window{100, soon}, nil},
		{"garbage", []byte("not json {"), false, nil, nil},
		{"rate_limits not an object", payload(`,"rate_limits":7`), false, nil, nil},
	} {
		r, ok := Parse(c.in, now)
		if ok != c.ok || !sameWin(r.FiveHour, c.five) || !sameWin(r.SevenDay, c.seven) {
			t.Errorf("%s: got %v %+v %+v", c.name, ok, r.FiveHour, r.SevenDay)
		}
	}
}

func TestTrackerKeepsForgetsAndAnnouncesChanges(t *testing.T) {
	clock := now
	tr := New()
	tr.Now = func() time.Time { return clock }
	five := &Window{40, now.Unix() + 3600}
	seven := &Window{10, now.Unix() + 3*24*3600}
	if ch, _ := tr.Update(Report{FiveHour: five, SevenDay: seven}); !ch {
		t.Fatal("first report not announced")
	}
	clock = clock.Add(5 * time.Second)
	if ch, _ := tr.Update(Report{FiveHour: five, SevenDay: seven}); ch {
		t.Fatal("unchanged report announced")
	}
	// a report without the weekly window keeps the one we have
	if ch, _ := tr.Update(Report{FiveHour: &Window{41, five.ResetsAt}}); !ch {
		t.Fatal("changed report not announced")
	}
	if s := tr.Get(); s.SevenDay == nil || s.FiveHour.Pct != 41 || s.At != clock.Unix() {
		t.Fatalf("state %+v", s)
	}
	// nothing new for a while: the heartbeat still refreshes "how old"
	clock = clock.Add(2 * time.Minute)
	if ch, _ := tr.Update(Report{FiveHour: &Window{41, five.ResetsAt}}); !ch {
		t.Fatal("heartbeat not announced")
	}
	// the 5-hour window is over: forgotten, the weekly stays
	clock = time.Unix(five.ResetsAt, 0)
	if !tr.Expire() {
		t.Fatal("expired window not reported")
	}
	if s := tr.Get(); s.FiveHour != nil || s.SevenDay == nil {
		t.Fatalf("after reset %+v", s)
	}
	if tr.Expire() {
		t.Fatal("expired twice")
	}
	// a report of a window that is already over is ignored
	if ch, _ := tr.Update(Report{FiveHour: &Window{90, clock.Unix() - 10}}); ch || tr.Get().FiveHour != nil {
		t.Fatal("past window taken")
	}
}

func TestAlertsOncePerWindow(t *testing.T) {
	clock := now
	tr := New()
	tr.Now = func() time.Time { return clock }
	reset := now.Unix() + 4*3600
	step := func(pct float64, resets int64) []Alert {
		clock = clock.Add(time.Second)
		_, a := tr.Update(Report{FiveHour: &Window{pct, resets}})
		return a
	}
	if a := step(70, reset); len(a) != 0 {
		t.Fatalf("70%%: %v", a)
	}
	if a := step(81, reset); len(a) != 1 || a[0].Level != 80 {
		t.Fatalf("80%%: %v", a)
	}
	if a := step(85, reset+20); len(a) != 0 { // same window, reset read a little later
		t.Fatalf("80%% again: %v", a)
	}
	if a := step(79, reset); len(a) != 0 {
		t.Fatalf("dip: %v", a)
	}
	if a := step(82, reset); len(a) != 0 {
		t.Fatalf("80%% after a dip: %v", a)
	}
	if a := step(96, reset); len(a) != 1 || a[0].Level != 95 {
		t.Fatalf("95%%: %v", a)
	}
	if a := step(99, reset); len(a) != 0 {
		t.Fatalf("95%% again: %v", a)
	}
	// the weekly window never alerts
	if _, a := tr.Update(Report{SevenDay: &Window{99, now.Unix() + 3*24*3600}}); len(a) != 0 {
		t.Fatalf("weekly: %v", a)
	}
	// next window: both thresholds re-armed; jumping past both is one alert
	clock = time.Unix(reset+60, 0)
	next := reset + 5*3600
	if a := step(97, next); len(a) != 1 || a[0].Level != 95 {
		t.Fatalf("new window: %v", a)
	}
	if a := step(98, next); len(a) != 0 {
		t.Fatalf("new window again: %v", a)
	}
	title, body := Alert{Level: 95, Pct: 96, ResetsAt: clock.Unix() + 130*60}.Text(clock)
	if title != "⚠️ 5 小时额度已用 96%" || body != "快用完了，2 小时 10 分后重置" {
		t.Fatalf("text %q %q", title, body)
	}
}

func TestResetText(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{20 * time.Second, "马上重置"},
		{42 * time.Minute, "42 分钟后重置"},
		{3 * time.Hour, "3 小时后重置"},
		{2*time.Hour + 10*time.Minute, "2 小时 10 分后重置"},
		{50 * time.Hour, "2 天 2 小时后重置"},
	} {
		if got := ResetText(now.Add(c.d).Unix(), now); got != c.want {
			t.Errorf("%v: %q", c.d, got)
		}
	}
}
