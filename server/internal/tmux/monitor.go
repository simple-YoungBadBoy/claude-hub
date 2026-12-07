package tmux

import (
	"log"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
)

// Monitor polls tmux, tracks Claude status per session and reports changes.
type Monitor struct {
	mu       sync.Mutex // guards sessions only, so readers never wait on tmux
	sessions []Session

	// pollMu serializes polls (a poll that listed tmux earlier can't
	// overwrite a newer one) and guards status, grace, reads and procs.
	pollMu sync.Mutex
	kick   chan struct{}
	status map[string]string
	grace  map[string]int // consecutive non-working polls while still reported as working
	reads  map[string]*reading
	turns  map[string]*turn // per session name, in memory only
	procs  *procRecords

	// Hooks, when set, refines status with Claude Code hook events.
	Hooks *HookTracker

	// OnList is called whenever the session list (or a status) changes.
	OnList func([]Session)
	// OnTransition is called when a claude session changes status.
	OnTransition func(name, from, to string)
	// OnTick is called every minute with the number of working sessions.
	OnTick func(working int)

	waitMu sync.Mutex
	waits  map[string]*taskWait // by pane id
	now    func() time.Time     // the clock of waits; tests replace it
}

// taskWait is a `claude-hub task wait` the hub is serving for a pane.
type taskWait struct {
	n     int       // requests being served
	text  string    // e.g. "等任务：2 个在做"
	until time.Time // after the last request: still waiting until then
	// final: the last answer ended the wait (the client exits rather than
	// asking again), so the grace no longer counts as a waiter attached
	final bool
}

// WaitGrace keeps a session waiting on tasks a little after its last wait
// request: the client polls again at once, and when the wait is over Claude
// Code takes a moment to wake the session.
const WaitGrace = 15 * time.Second

// turn is when a session's current turn started, when its last one ended,
// and whether the user has looked at it since. Kept in memory only: a
// restart forgets it.
type turn struct {
	busyAt, doneAt int64
	unread         bool
}

// reading is the transcript a session's summary is read from, re-read only
// when it changes, plus the newest transcript of its directory (the guess,
// looked up every ~10s).
type reading struct {
	newest string
	looked time.Time
	path   string
	key    string // size+mtime the summary was read at
	sum    *Summary
	ctx    *Context
}

func NewMonitor() *Monitor {
	return &Monitor{kick: make(chan struct{}, 1), status: map[string]string{}, grace: map[string]int{}, reads: map[string]*reading{}, turns: map[string]*turn{}, procs: newProcRecords(), waits: map[string]*taskWait{}, now: time.Now}
}

// WaitTasks marks a pane as waiting on tasks with text while the returned
// release is not called (and WaitGrace after). A session in that pane shows
// as working with the text, however long the wait: its background command
// is no dev server, the hub itself is answering it.
func (m *Monitor) WaitTasks(pane, text string) (release func()) {
	m.waitMu.Lock()
	w := m.waits[pane]
	if w == nil {
		w = &taskWait{}
		m.waits[pane] = w
	}
	changed := w.n == 0 && !m.now().Before(w.until) || w.text != text
	w.n++
	w.text = text
	w.final = false
	m.waitMu.Unlock()
	if changed {
		m.Nudge()
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			m.waitMu.Lock()
			defer m.waitMu.Unlock()
			w.n--
			w.until = m.now().Add(WaitGrace)
		})
	}
}

// EndWait marks a pane's wait as over: the answer being sent ends it, and
// its client exits instead of asking again.
func (m *Monitor) EndWait(pane string) {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	if w := m.waits[pane]; w != nil {
		w.final = true
	}
}

// Waiters is how many task waits are attached to a pane: requests being
// served, or one between two requests of a client that will ask again.
func (m *Monitor) Waiters(pane string) int {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	w := m.waits[pane]
	switch {
	case w == nil:
		return 0
	case w.n > 0:
		return w.n
	case !w.final && m.now().Before(w.until):
		return 1
	}
	return 0
}

// pruneWaits drops finished waits of panes that are gone: tmux numbers
// panes afresh once its server has exited, and a new pane must not inherit
// an old one's wait.
func (m *Monitor) pruneWaits(alive map[string]bool) {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	for id, w := range m.waits {
		if !alive[id] && w.n <= 0 {
			delete(m.waits, id)
		}
	}
}

// LeadText is how a main conversation that waits on its tasks reads next to
// its status: the wait text without the "等任务：" prefix.
func LeadText(wait string) string { return strings.TrimPrefix(wait, "等任务：") }

// waitText is what a pane waits on ("" if nothing); expired waits are dropped.
func (m *Monitor) waitText(pane string) string {
	m.waitMu.Lock()
	defer m.waitMu.Unlock()
	w := m.waits[pane]
	if w == nil {
		return ""
	}
	if w.n <= 0 && !m.now().Before(w.until) {
		delete(m.waits, pane)
		return ""
	}
	return w.text
}

// summarize finds each claude session's own transcript and reads its
// summary. Most trusted first: the transcript hooks reported for the pane,
// then the record Claude Code keeps per process, then the newest transcript
// of the directory, but only if that guess can't be someone else's: one
// session without better information in that directory, and the transcript
// not known to belong to another process. Otherwise no summary: a wrong one
// is worse. Called with m.pollMu held.
func (m *Monitor) summarize(list []Session, now time.Time) {
	m.procs.refresh(now)
	known := map[string]bool{}
	m.procs.known(known)
	open := map[string][]*Session{} // directory → sessions left to guess
	for i := range list {
		s := &list[i]
		if !s.Claude {
			continue
		}
		s.Summary, s.Transcript, s.Exact = nil, "", false
		if m.Hooks != nil && s.Hooked {
			if t := m.Hooks.transcript(s.PaneID); t != "" {
				s.Summary, s.Transcript, s.Exact = m.Hooks.summary(s.PaneID), t, true
				known[t] = true
				continue
			}
		}
		if t, ok := m.procs.transcript(s.PanePID, s.Path); ok {
			s.Transcript, s.Exact = t, true
			known[t] = true
			sum, ctx := m.read(s.Name, t)
			s.Summary = sum
			if s.Context == nil {
				s.Context = ctx
			}
			continue
		}
		open[s.Path] = append(open[s.Path], s)
	}
	for dir, ss := range open {
		s := ss[0]
		if len(ss) > 1 || dir == "" {
			for _, s := range ss {
				m.forget(s.Name)
			}
			continue
		}
		r := m.reading(s.Name)
		if now.Sub(r.looked) > 10*time.Second {
			r.looked = now
			r.newest = LatestTranscript(ProjectsDir(), dir)
		}
		if r.newest == "" || known[r.newest] {
			m.forget(s.Name)
			continue
		}
		s.Transcript = r.newest
		s.Summary, _ = m.read(s.Name, r.newest)
	}
}

func (m *Monitor) reading(name string) *reading {
	r := m.reads[name]
	if r == nil {
		r = &reading{}
		m.reads[name] = r
	}
	return r
}

// forget drops what was read for a session, keeping when to guess next.
func (m *Monitor) forget(name string) {
	if r := m.reads[name]; r != nil {
		r.path, r.key, r.sum, r.ctx = "", "", nil, nil
	}
}

// read returns the summary and context of a session's transcript, parsing
// it again only when its size or mtime changed.
func (m *Monitor) read(name, path string) (*Summary, *Context) {
	r := m.reading(name)
	if path != r.path {
		r.path, r.key, r.sum, r.ctx = path, "", nil, nil
	}
	if fi, err := os.Stat(path); err == nil {
		if key := fi.ModTime().String() + "/" + itoa(fi.Size()); key != r.key {
			r.key = key
			ctx, sum := ReadTranscript(path)
			r.sum, r.ctx = keepTitle(sum, r.sum), ctx
		}
	} else {
		r.key, r.sum, r.ctx = "", nil, nil
	}
	return r.sum, r.ctx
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
		// a main conversation waiting on its tasks is free: the hub's own
		// wait is no background work of its
		hubShells := 0
		if s.Lead {
			hubShells = m.Waiters(s.PaneID)
		}
		if m.Hooks != nil {
			if st, act, ctx, hooked := m.Hooks.resolveWith(s.PaneID, screen, hubShells); hooked {
				s.Status, s.Activity, s.Context, s.Hooked = st, act, ctx, true
			}
		}
		// The spinner can vanish for a moment between tool calls; only leave
		// "working" after it has been gone for two polls in a row.
		if !s.Hooked && ok && prev == "working" && s.Status == "idle" && m.grace[s.Name] < 1 {
			m.grace[s.Name]++
			s.Status = "working"
		} else {
			m.grace[s.Name] = 0
		}
		// waiting on tasks dispatched with `claude-hub task`: a turn in
		// progress, unless it needs the user meanwhile
		if w := m.waitText(s.PaneID); w != "" && s.Lead {
			if s.Status == "idle" {
				s.Activity = LeadText(w)
			}
		} else if w != "" && s.Status != "waiting" && s.Status != "error" && screen != "waiting" {
			s.Status, s.Activity = "working", w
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
	m.summarize(list, time.Now())
	for n := range m.status {
		if !seen[n] {
			delete(m.status, n)
			delete(m.grace, n)
			delete(m.reads, n)
			delete(m.turns, n)
		}
	}
	m.pruneWaits(panes)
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

// Locate returns a session's working directory and transcript path: the
// one hooks report, else the one the last poll found (see summarize; "" if
// it isn't known which conversation the session is in).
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
	cwd, pane, transcript := s.Path, s.PaneID, s.Transcript
	m.mu.Unlock()
	if m.Hooks != nil {
		if t := m.Hooks.transcript(pane); t != "" {
			transcript = t
		}
	}
	return cwd, transcript, true
}
