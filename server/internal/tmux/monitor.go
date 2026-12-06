package tmux

import (
	"log"
	"os"
	"reflect"
	"sync"
	"time"
)

// Monitor polls tmux, tracks Claude status per session and reports changes.
type Monitor struct {
	mu       sync.Mutex // guards sessions only, so readers never wait on tmux
	sessions []Session

	// pollMu serializes polls (a poll that listed tmux earlier can't
	// overwrite a newer one) and guards status, grace and guess.
	pollMu sync.Mutex
	kick   chan struct{}
	status map[string]string
	grace  map[string]int // consecutive non-working polls while still reported as working
	guess  map[string]*guessed
	turns  map[string]*turn // per session name, in memory only

	// Hooks, when set, refines status with Claude Code hook events.
	Hooks *HookTracker

	// OnList is called whenever the session list (or a status) changes.
	OnList func([]Session)
	// OnTransition is called when a claude session changes status.
	OnTransition func(name, from, to string)
	// OnTick is called every minute with the number of working sessions.
	OnTick func(working int)
}

// turn is when a session's current turn started, when its last one ended,
// and whether the user has looked at it since. Kept in memory only: a
// restart forgets it.
type turn struct {
	busyAt, doneAt int64
	unread         bool
}

// guessed is the summary of a session without hooks, from the newest
// transcript in its project directory (looked up every ~10s).
type guessed struct {
	path, key string
	looked    time.Time
	sum       *Summary
}

func NewMonitor() *Monitor {
	return &Monitor{kick: make(chan struct{}, 1), status: map[string]string{}, grace: map[string]int{}, guess: map[string]*guessed{}, turns: map[string]*turn{}}
}

// guessSummary is called with m.pollMu held.
func (m *Monitor) guessSummary(s *Session) *Summary {
	g := m.guess[s.Name]
	if g == nil {
		g = &guessed{}
		m.guess[s.Name] = g
	}
	if time.Since(g.looked) > 10*time.Second {
		g.looked = time.Now()
		if p := LatestTranscript(ProjectsDir(), s.Path); p != g.path {
			g.path, g.key, g.sum = p, "", nil
		}
	}
	if g.path == "" {
		return nil
	}
	if fi, err := os.Stat(g.path); err == nil {
		if key := fi.ModTime().String() + "/" + itoa(fi.Size()); key != g.key {
			g.key = key
			_, sum := ReadTranscript(g.path)
			g.sum = keepTitle(sum, g.sum)
		}
	}
	return g.sum
}

// Sessions returns the latest snapshot.
func (m *Monitor) Sessions() []Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Session, len(m.sessions))
	copy(out, m.sessions)
	return out
}

// Poke refreshes immediately (after create/kill).
func (m *Monitor) Poke() { m.poll() }

// Nudge asks Run for a poll soon without waiting; nudges that arrive while
// one is pending collapse into it.
func (m *Monitor) Nudge() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Monitor) Run(interval time.Duration) {
	m.poll()
	t := time.NewTicker(interval)
	lastMinute := time.Now()
	for {
		select {
		case <-t.C:
		case <-m.kick:
			m.poll()
			continue
		}
		m.poll()
		if time.Since(lastMinute) >= time.Minute {
			lastMinute = time.Now()
			if m.OnTick != nil {
				n := 0
				for _, s := range m.Sessions() {
					if s.Status == "working" {
						n++
					}
				}
				m.OnTick(n)
			}
		}
	}
}

func (m *Monitor) poll() {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	started := time.Now()
	list, panes, err := listAll()
	if err != nil {
		log.Printf("tmux list: %v", err)
		return
	}
	type tr struct{ name, from, to string }
	var trs []tr
	seen := map[string]bool{}
	for i := range list {
		s := &list[i]
		if !s.Claude {
			continue
		}
		seen[s.Name] = true
		scr, err := Capture(s.Name)
		if err != nil {
			continue
		}
		screen := Status(scr)
		s.Status = screen
		prev, ok := m.status[s.Name]
		if m.Hooks != nil {
			if st, act, ctx, hooked := m.Hooks.resolve(s.PaneID, screen); hooked {
				s.Status, s.Activity, s.Context, s.Hooked = st, act, ctx, true
			}
		}
		if s.Hooked {
			s.Summary = m.Hooks.summary(s.PaneID)
		} else {
			s.Summary = m.guessSummary(s)
		}
		// The spinner can vanish for a moment between tool calls; only leave
		// "working" after it has been gone for two polls in a row.
		if !s.Hooked && ok && prev == "working" && s.Status == "idle" && m.grace[s.Name] < 1 {
			m.grace[s.Name]++
			s.Status = "working"
		} else {
			m.grace[s.Name] = 0
		}
		if screen == "waiting" {
			s.Prompt = ParsePrompt(scr)
			// a choice on screen wins over hooks that still say "working":
			// not every dialog fires a hook (e.g. a question to the user)
			if s.Prompt != nil && s.Hooked && s.Status == "working" {
				s.Status = "waiting"
			}
		} else if s.Status == "waiting" {
			s.Prompt = ParsePrompt(scr)
		}
		m.track(s.Name, prev, ok, s.Status, time.Now())
		m.stamp(s)
		if ok && prev != s.Status {
			trs = append(trs, tr{s.Name, prev, s.Status})
		}
		m.status[s.Name] = s.Status
	}
	for n := range m.status {
		if !seen[n] {
			delete(m.status, n)
			delete(m.grace, n)
			delete(m.guess, n)
			delete(m.turns, n)
		}
	}
	if m.Hooks != nil {
		// every pane counts, not just the active one: a Claude pane in
		// another window or split keeps its hook state
		m.Hooks.prune(panes, started)
	}
	m.mu.Lock()
	changed := !reflect.DeepEqual(list, m.sessions)
	m.sessions = list
	m.mu.Unlock()

	if changed && m.OnList != nil {
		m.OnList(list)
	}
	if m.OnTransition != nil {
		for _, t := range trs {
			m.OnTransition(t.name, t.from, t.to)
		}
	}
}

// track records a status change of a claude session (known=false: first
// seen, its history is unknown). A turn starts when the session starts
// working (not when it resumes after a question); it finishes, unread, when
// it goes from working to idle or stops with an error. Called with pollMu held.
func (m *Monitor) track(name, from string, known bool, to string, now time.Time) {
	t := m.turns[name]
	if t == nil {
		t = &turn{}
		m.turns[name] = t
	}
	if !known || from == to {
		return
	}
	switch {
	case to == "working" && from != "waiting":
		t.busyAt = now.Unix()
	case to == "idle" && from == "working", to == "error":
		t.doneAt, t.unread = now.Unix(), true
	}
}

// stamp copies the turn state onto a session. Called with pollMu held.
func (m *Monitor) stamp(s *Session) {
	if t := m.turns[s.Name]; t != nil {
		s.BusyAt, s.DoneAt, s.Unread = t.busyAt, t.doneAt, t.unread
	}
}

// Seen marks a session as read (its terminal is in front of the user) and
// publishes the list at once. Unknown or already read sessions: no-op.
func (m *Monitor) Seen(name string) {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	t := m.turns[name]
	if t == nil || !t.unread {
		return
	}
	t.unread = false
	m.mu.Lock()
	// a fresh slice: the previous one may still be in use by a broadcast
	list := make([]Session, len(m.sessions))
	copy(list, m.sessions)
	for i := range list {
		if list[i].Name == name {
			list[i].Unread = false
		}
	}
	m.sessions = list
	m.mu.Unlock()
	if m.OnList != nil {
		m.OnList(list)
	}
}

// Renamed carries a session's state over to its new name.
func (m *Monitor) Renamed(old, name string) {
	m.pollMu.Lock()
	defer m.pollMu.Unlock()
	if old == name {
		return
	}
	if v, ok := m.status[old]; ok {
		m.status[name] = v
		delete(m.status, old)
	}
	if t, ok := m.turns[old]; ok {
		m.turns[name] = t
		delete(m.turns, old)
	}
}

// Prompt is the open choice of a session, if it is waiting on one.
func (m *Monitor) Prompt(name string) *Prompt {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.Name == name && s.Status == "waiting" {
			return s.Prompt
		}
	}
	return nil
}

// Locate returns a session's working directory and transcript path (from
// hooks when they report one, else the newest transcript of that directory).
func (m *Monitor) Locate(name string) (cwd, transcript string, ok bool) {
	m.mu.Lock()
	var s *Session
	for i := range m.sessions {
		if m.sessions[i].Name == name {
			s = &m.sessions[i]
		}
	}
	if s == nil {
		m.mu.Unlock()
		return "", "", false
	}
	cwd, pane := s.Path, s.PaneID
	m.mu.Unlock()
	if m.Hooks != nil {
		transcript = m.Hooks.transcript(pane)
	}
	if transcript == "" {
		transcript = LatestTranscript(ProjectsDir(), cwd)
	}
	return cwd, transcript, true
}
