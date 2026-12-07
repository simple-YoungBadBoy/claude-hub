package tmux

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNudgeCoalesces(t *testing.T) {
	m := NewMonitor()
	for i := 0; i < 10; i++ {
		m.Nudge() // never blocks
	}
	if len(m.kick) != 1 {
		t.Fatalf("pending nudges = %d, want 1", len(m.kick))
	}
}

// resolve reads the transcript outside the tracker lock; the result must
// still land on the pane, and a pane that switched sessions meanwhile must
// not get the old session's context.
func TestResolveReadsContextOutsideLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	os.WriteFile(p, []byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"好"}],"usage":{"input_tokens":42}}}`+"\n"), 0o600)
	h := NewHookTracker()
	h.Apply(HookEvent{Pane: "%1", Event: "UserPromptSubmit", Session: "a", Transcript: p})
	done := make(chan struct{})
	go func() { // hook events keep flowing while polls resolve
		for i := 0; i < 200; i++ {
			h.Apply(HookEvent{Pane: "%1", Event: "PostToolUse"})
		}
		close(done)
	}()
	st, _, ctx, ok := h.resolve("%1", "working")
	<-done
	if !ok || st != "working" || ctx == nil || ctx.Tokens != 42 {
		t.Fatalf("resolve = %q %+v %v", st, ctx, ok)
	}
	if s := h.summary("%1"); s == nil || s.Last != "好" {
		t.Fatalf("summary %+v", s)
	}
	h.Apply(HookEvent{Pane: "%1", Event: "SessionStart", Session: "b", Transcript: p + ".new"})
	if _, _, ctx, _ := h.resolve("%1", "idle"); ctx != nil {
		t.Fatalf("new session kept the old context %+v", ctx)
	}
}

// A turn is unread from the moment it finishes until Seen; only working →
// idle and errors count, and a known history is needed (first sight isn't a
// finish).
func TestTurnUnread(t *testing.T) {
	m := NewMonitor()
	t0 := time.Unix(1_000_000, 0)
	get := func() Session {
		s := Session{Name: "a", Claude: true}
		m.stamp(&s)
		return s
	}
	m.track("a", "", false, "working", t0)
	if s := get(); s.Unread || s.DoneAt != 0 || s.BusyAt != 0 {
		t.Fatalf("first sight: %+v", s)
	}
	m.track("a", "working", true, "idle", t0.Add(time.Minute))
	if s := get(); !s.Unread || s.DoneAt != t0.Add(time.Minute).Unix() {
		t.Fatalf("after finish: %+v", s)
	}

	var published []Session
	m.OnList = func(l []Session) { published = l }
	m.sessions = []Session{{Name: "a", Claude: true, Unread: true}, {Name: "b", Claude: true}}
	old := m.sessions
	m.Seen("a")
	if published == nil || published[0].Unread || m.Sessions()[0].Unread || get().Unread {
		t.Fatalf("seen not applied: %+v", published)
	}
	if !old[0].Unread {
		t.Fatal("Seen changed the slice already handed out")
	}
	published = nil
	m.Seen("a") // already read: nothing to tell anyone
	m.Seen("nope")
	if published != nil {
		t.Fatal("Seen without a change published")
	}

	// a new turn: busyAt from the start, kept while it waits on a question
	m.track("a", "idle", true, "working", t0.Add(2*time.Minute))
	m.track("a", "working", true, "waiting", t0.Add(3*time.Minute))
	m.track("a", "waiting", true, "working", t0.Add(4*time.Minute))
	if s := get(); s.BusyAt != t0.Add(2*time.Minute).Unix() || s.Unread {
		t.Fatalf("busy: %+v", s)
	}
	// answering "no" ends the turn while the user is there: not unread
	m.track("a", "working", true, "waiting", t0.Add(5*time.Minute))
	m.track("a", "waiting", true, "idle", t0.Add(6*time.Minute))
	if s := get(); s.Unread {
		t.Fatalf("waiting → idle marked unread: %+v", s)
	}
	m.track("a", "idle", true, "error", t0.Add(7*time.Minute))
	if s := get(); !s.Unread || s.DoneAt != t0.Add(7*time.Minute).Unix() {
		t.Fatalf("error not unread: %+v", s)
	}

	m.status["a"] = "error"
	m.Renamed("a", "c")
	s := Session{Name: "c"}
	m.stamp(&s)
	if !s.Unread || m.status["c"] != "error" || m.turns["a"] != nil {
		t.Fatalf("rename lost the state: %+v", s)
	}
}

func TestAnswerOnlyOffersKeys(t *testing.T) {
	p := &Prompt{Question: "?", Options: []Option{{Key: "1", Label: "Yes"}, {Key: "2", Label: "No"}}}
	if err := Answer("x", nil, "1"); err == nil {
		t.Fatal("answered without a question")
	}
	for _, k := range []string{"3", "", "1\n", "q"} {
		if err := Answer("x", p, k); err == nil {
			t.Fatalf("key %q accepted", k)
		}
	}
}

// A session whose `claude-hub task wait` the hub is serving works, with
// the wait as its activity, for as long as the wait lasts (no ShellWait
// cut-off), then a little longer (WaitGrace), and finishes once.
func TestWaitTasksKeepsSessionWorking(t *testing.T) {
	privateServer(t)
	name, err := Create("dispatcher", t.TempDir(), "sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	m := NewMonitor()
	m.Hooks = NewHookTracker()
	clock := time.Now()
	m.now = func() time.Time { return clock }
	m.Hooks.now = func() time.Time { return clock }
	var trs []string
	m.OnTransition = func(n, from, to string) { trs = append(trs, from+">"+to) }
	get := func() Session {
		m.poll()
		for _, s := range m.Sessions() {
			if s.Name == name {
				return s
			}
		}
		t.Fatal("session not listed")
		return Session{}
	}
	s := get()
	if s.Status != "idle" {
		t.Fatalf("status %q, want idle", s.Status)
	}
	pane := s.PaneID
	// the turn ends with the wait running in the background
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "UserPromptSubmit", Session: "x"})
	release := m.WaitTasks(pane, "等任务：2 个在做")
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "Stop", BgShells: []string{"b1"}})
	if s := get(); s.Status != "working" || s.Activity != "等任务：2 个在做" {
		t.Fatalf("waiting: %q %q", s.Status, s.Activity)
	}
	clock = clock.Add(ShellWait + time.Hour) // far past the cut-off for background shells
	if s := get(); s.Status != "working" || s.Activity != "等任务：2 个在做" {
		t.Fatalf("an hour later: %q %q", s.Status, s.Activity)
	}
	release2 := m.WaitTasks(pane, "等任务：1 个在做，1 个待验收") // the client's next poll
	release()
	if s := get(); s.Activity != "等任务：1 个在做，1 个待验收" {
		t.Fatalf("text not updated: %q", s.Activity)
	}
	release2()
	release2() // harmless twice
	clock = clock.Add(WaitGrace / 2)
	if s := get(); s.Status != "working" {
		t.Fatalf("within the grace: %q", s.Status)
	}
	clock = clock.Add(WaitGrace)
	if s := get(); s.Status != "idle" || s.Unread != true {
		t.Fatalf("after the wait: %q unread=%v", s.Status, s.Unread)
	}
	if len(trs) != 2 || trs[0] != "idle>working" || trs[1] != "working>idle" {
		t.Fatalf("transitions %v, want one turn", trs)
	}
	if len(m.waits) != 0 {
		t.Fatalf("expired wait kept: %v", m.waits)
	}
}

// A main conversation that waits on its tasks is free: idle with the
// counts as its activity, and its turn ends as any reply does (unread, one
// working → idle). The hub's wait is not background work of its.
func TestLeadWaitingOnTasksIsIdle(t *testing.T) {
	privateServer(t)
	name, err := CreateLead("lead", t.TempDir(), "sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Create("plain", t.TempDir(), "sleep 60")
	if err != nil {
		t.Fatal(err)
	}
	m := NewMonitor()
	m.Hooks = NewHookTracker()
	clock := time.Now()
	m.now = func() time.Time { return clock }
	m.Hooks.now = func() time.Time { return clock }
	var trs []string
	m.OnTransition = func(n, from, to string) {
		if n == name {
			trs = append(trs, from+">"+to)
		}
	}
	get := func(n string) Session {
		m.poll()
		for _, s := range m.Sessions() {
			if s.Name == n {
				return s
			}
		}
		t.Fatal("session not listed")
		return Session{}
	}
	s := get(name)
	if !s.Lead || get(plain).Lead {
		t.Fatalf("lead flag: %+v", s)
	}
	pane := s.PaneID
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "UserPromptSubmit", Session: "x"})
	if s := get(name); s.Status != "working" {
		t.Fatalf("turn: %q", s.Status)
	}
	// it dispatched, started `task next` in the background and ended its turn
	release := m.WaitTasks(pane, "等任务：2 个任务在做")
	if s := get(name); s.Status != "working" || s.Activity == "2 个任务在做" {
		t.Fatalf("still in its turn: %q %q", s.Status, s.Activity)
	}
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "Stop", BgShells: []string{"b1"}})
	s = get(name)
	if s.Status != "idle" || s.Activity != "2 个任务在做" || !s.Unread || s.DoneAt == 0 {
		t.Fatalf("after the turn: %+v", s)
	}
	// between two polls of the client it stays so; hours later too
	release2 := m.WaitTasks(pane, "等任务：1 个任务在做，1 个待验收")
	release()
	clock = clock.Add(ShellWait + time.Hour)
	if s := get(name); s.Status != "idle" || s.Activity != "1 个任务在做，1 个待验收" {
		t.Fatalf("later: %q %q", s.Status, s.Activity)
	}
	if m.Waiters(pane) != 1 {
		t.Fatalf("waiters %d", m.Waiters(pane))
	}
	// a result: the answer ends the wait, Claude Code wakes the session
	m.EndWait(pane)
	release2()
	if m.Waiters(pane) != 0 {
		t.Fatal("an ended wait still counts as attached")
	}
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "UserPromptSubmit", Session: "x"})
	if s := get(name); s.Status != "working" {
		t.Fatalf("woken: %q", s.Status)
	}
	m.Hooks.Apply(HookEvent{Pane: pane, Event: "Stop"})
	get(name)
	// a gone pane's finished wait is dropped: tmux may hand its id out again
	m.WaitTasks("%9999", "等任务：1 个在做")()
	get(name)
	if m.Waiters("%9999") != 0 || m.waits["%9999"] != nil {
		t.Fatal("a vanished pane's wait kept")
	}
	want := []string{"idle>working", "working>idle", "idle>working", "working>idle"}
	if strings.Join(trs, ",") != strings.Join(want, ",") {
		t.Fatalf("transitions %v, want %v", trs, want)
	}
}
