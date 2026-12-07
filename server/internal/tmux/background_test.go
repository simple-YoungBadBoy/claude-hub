package tmux

import (
	"strings"
	"testing"
	"time"
)

// bgRig drives a HookTracker with a fake clock and polls it like the
// monitor does, counting status changes.
type bgRig struct {
	t      *testing.T
	h      *HookTracker
	clock  time.Time
	status string
	act    string
	done   int // working → idle changes: the "finished" sound
	trs    []string
	hub    int // background shells that are the hub's own waits
}

func newBgRig(t *testing.T) *bgRig {
	r := &bgRig{t: t, h: NewHookTracker(), clock: time.Unix(1_000_000, 0)}
	r.h.now = func() time.Time { return r.clock }
	return r
}

func (r *bgRig) apply(e HookEvent) {
	e.Pane = "%1"
	r.h.Apply(e)
}

// poll resolves n times, d apart, with the given screen.
func (r *bgRig) poll(screen string, n int, d time.Duration) {
	for i := 0; i < n; i++ {
		r.clock = r.clock.Add(d)
		st, act, _, ok := r.h.resolveWith("%1", screen, r.hub)
		if !ok {
			r.t.Fatal("hooked pane not resolved")
		}
		if r.status != "" && st != r.status {
			r.trs = append(r.trs, r.status+"→"+st)
			if r.status == "working" && st == "idle" {
				r.done++
			}
		}
		r.status, r.act = st, act
	}
}

func (r *bgRig) want(status, act string) {
	r.t.Helper()
	if r.status != status || !strings.Contains(r.act, act) {
		r.t.Fatalf("got %q %q, want %q %q (transitions %v)", r.status, r.act, status, act, r.trs)
	}
}

// The captured run: a turn starts a background shell and subagent and
// stops; the subagent works; Claude Code wakes the session twice. Exactly
// one finish, at the very end.
func TestBackgroundWorkFinishesOnce(t *testing.T) {
	r := newBgRig(t)
	both := HookEvent{Event: "Stop", BgAgents: 1, BgShells: []string{"b0"}}
	steps := []struct {
		ev     HookEvent
		screen string
	}{
		{HookEvent{Event: "UserPromptSubmit"}, "working"},
		{HookEvent{Event: "PreToolUse", Tool: "Bash"}, "working"},
		{HookEvent{Event: "PostToolUse", Tool: "Bash"}, "working"},
		{HookEvent{Event: "PreToolUse", Tool: "Agent"}, "working"},
		{HookEvent{Event: "PostToolUse", Tool: "Agent"}, "working"},
		{both, "idle"},
		{HookEvent{Event: "PreToolUse", Tool: "Bash", Agent: true}, "idle"},
		{HookEvent{Event: "PostToolUse", Tool: "Bash", Agent: true}, "idle"},
		{HookEvent{Event: "UserPromptSubmit"}, "working"}, // <task-notification>
		{HookEvent{Event: "Stop", BgShells: []string{"b0"}}, "idle"},
		{HookEvent{Event: "UserPromptSubmit"}, "working"},
		{HookEvent{Event: "Stop"}, "idle"},
	}
	for i, s := range steps {
		r.apply(s.ev)
		r.poll(s.screen, 5, 2*time.Second) // 10s: longer than the Esc correction
		if i < len(steps)-1 && r.status != "working" {
			t.Fatalf("step %d %s: %q, transitions %v", i, s.ev.Event, r.status, r.trs)
		}
		if i == 5 || i == 6 || i == 7 {
			r.want("working", "等后台任务：1 个子代理、1 个命令")
		}
		if i == 9 {
			r.want("working", "等后台任务：1 个命令")
		}
	}
	r.want("idle", "")
	if r.done != 1 || len(r.trs) != 1 {
		t.Fatalf("finished %d times, transitions %v", r.done, r.trs)
	}
}

// A background subagent asking for permission shows as waiting, and goes
// back to waiting on the work once answered or dismissed.
func TestBackgroundSubagentPermission(t *testing.T) {
	r := newBgRig(t)
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgAgents: 1})
	r.poll("idle", 3, 2*time.Second)
	r.want("working", "1 个子代理")

	r.apply(HookEvent{Event: "PermissionRequest", Tool: "Bash", Agent: true})
	r.poll("idle", 1, time.Second)
	r.want("waiting", "等你确认：Bash")
	r.apply(HookEvent{Event: "Notification", NType: "permission_prompt", Message: "Claude needs your permission"})
	r.poll("idle", 1, time.Second)
	r.want("waiting", "等你确认")
	r.apply(HookEvent{Event: "PostToolUse", Tool: "Bash", Agent: true}) // approved
	r.poll("idle", 5, 2*time.Second)
	r.want("working", "1 个子代理")

	// dismissed without a hook: back to the background work, not idle
	r.apply(HookEvent{Event: "PermissionRequest", Tool: "Bash", Agent: true})
	r.poll("idle", 5, 2*time.Second)
	r.want("working", "1 个子代理")
	if r.done != 0 {
		t.Fatalf("finished early: %v", r.trs)
	}

	// while the main conversation works, a subagent's request ends in working
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.apply(HookEvent{Event: "PermissionRequest", Tool: "Edit", Agent: true})
	r.poll("waiting", 1, time.Second)
	r.want("waiting", "Edit")
	r.apply(HookEvent{Event: "PostToolUse", Tool: "Edit", Agent: true})
	r.poll("working", 2, time.Second)
	r.want("working", "思考中")
	r.apply(HookEvent{Event: "Stop"})
	r.poll("idle", 1, time.Second)
	if r.done != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}

// Subagents nothing is heard from for BgQuiet are taken as finished.
func TestBackgroundSubagentGoesQuiet(t *testing.T) {
	r := newBgRig(t)
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgAgents: 2})
	r.poll("idle", 1, BgQuiet-time.Minute)
	r.want("working", "2 个子代理")
	r.apply(HookEvent{Event: "PostToolUse", Agent: true}) // still alive
	r.poll("idle", 1, BgQuiet-time.Minute)
	r.want("working", "2 个子代理")
	r.poll("idle", 1, 2*time.Minute)
	r.want("idle", "")
	if r.done != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}

// A background shell is waited for ShellWait after it was first reported:
// a dev server left running delays one finish, later turns finish at once.
func TestBackgroundShellWaitsOnlyAWhile(t *testing.T) {
	r := newBgRig(t)
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"dev"}})
	r.poll("idle", 1, ShellWait-time.Minute)
	r.want("working", "等后台任务：1 个命令")
	r.poll("idle", 1, 2*time.Minute)
	r.want("idle", "")
	if r.done != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}

	// the next turn: the server still runs, but it is old news
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"dev"}})
	r.poll("idle", 1, time.Second)
	r.want("idle", "")
	if r.done != 2 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}

	// a new build is waited for; it ends within ShellWait and wakes the session
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"dev", "build"}})
	r.poll("idle", 3, time.Minute)
	r.want("working", "1 个命令")
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"dev"}})
	r.poll("idle", 1, time.Second)
	r.want("idle", "")
	if r.done != 3 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}

// Older Claude Code sends no background_tasks: Stop finishes the turn, and
// an Esc interrupt (no Stop) still falls back to the screen.
func TestStopWithoutBackgroundTasks(t *testing.T) {
	r := newBgRig(t)
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop"})
	r.poll("idle", 1, time.Second)
	r.want("idle", "")

	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.apply(HookEvent{Event: "PreToolUse", Tool: "Bash"})
	r.poll("working", 1, time.Second)
	r.poll("idle", 2, 2*time.Second) // Esc: still trusted for a moment
	r.want("working", "运行 Bash")
	r.poll("idle", 2, 2*time.Second)
	r.want("idle", "")
	if r.done != 2 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}

// After a hub restart the hook state is gone: the pane looks idle, and the
// background subagent's events make it working (background), not flap.
func TestBackgroundAfterRestart(t *testing.T) {
	r := newBgRig(t)
	for i := 0; i < 4; i++ {
		r.apply(HookEvent{Event: "PreToolUse", Tool: "Bash", Agent: true})
		r.poll("idle", 3, 2*time.Second)
		r.want("working", "等后台任务：1 个子代理")
		r.apply(HookEvent{Event: "PostToolUse", Tool: "Bash", Agent: true})
		r.poll("idle", 3, 2*time.Second)
		r.want("working", "1 个子代理")
	}
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop"})
	r.poll("idle", 1, time.Second)
	if r.done != 1 || len(r.trs) != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}

// A main conversation's turn ends with the hub's own `task next` in the
// background: no work to wait for, so it is idle at once (one finish);
// another background command of its still counts, and so do subagents.
func TestHubWaitIsNoBackgroundWork(t *testing.T) {
	r := newBgRig(t)
	r.hub = 1
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"next"}})
	r.poll("idle", 1, time.Second)
	r.want("idle", "")
	if r.done != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}

	// woken by a result; this time it also starts a dev server
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"next", "server"}})
	r.poll("idle", 3, 2*time.Second)
	r.want("working", "等后台任务：1 个命令")
	r.poll("idle", 1, ShellWait)
	r.want("idle", "")

	// a subagent still counts
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgAgents: 1, BgShells: []string{"next"}})
	r.poll("idle", 3, 2*time.Second)
	r.want("working", "等后台任务：1 个子代理")

	// the wait the hub reported Stop before it attached: idle once it is
	r = newBgRig(t)
	r.apply(HookEvent{Event: "UserPromptSubmit"})
	r.poll("working", 1, time.Second)
	r.apply(HookEvent{Event: "Stop", BgShells: []string{"next"}})
	r.poll("idle", 1, time.Second)
	r.want("working", "1 个命令")
	r.hub = 1
	r.poll("idle", 1, time.Second)
	r.want("idle", "")
	if r.done != 1 {
		t.Fatalf("finished %d times: %v", r.done, r.trs)
	}
}
