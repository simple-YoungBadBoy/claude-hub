package tmux

import (
	"os"
	"path/filepath"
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
