package tmux

import (
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HookEvent is what `claude-hub hook` forwards for one Claude Code hook call.
// Only these fields are sent: never prompts, tool inputs or outputs.
type HookEvent struct {
	Pane       string `json:"pane"`       // $TMUX_PANE, e.g. "%3"
	Event      string `json:"event"`      // hook_event_name
	Session    string `json:"session"`    // Claude session id
	Transcript string `json:"transcript"` // transcript_path
	Tool       string `json:"tool,omitempty"`
	NType      string `json:"ntype,omitempty"`   // notification_type
	Message    string `json:"message,omitempty"` // notification message, clipped
	// Agent: the event came from a subagent (the payload has agent_id).
	Agent bool `json:"agent,omitempty"`
	// What Stop reports as still running in the background: the number of
	// subagents and the ids of shell commands. Absent (older Claude Code,
	// or nothing running) means nothing to wait for.
	BgAgents int      `json:"bgAgents,omitempty"`
	BgShells []string `json:"bgShells,omitempty"`
}

// A turn that ends with background work still running isn't finished:
// Claude Code wakes the session again when the work is done.
const (
	// BgQuiet: a session waiting on background subagents that nothing is
	// heard from for this long is taken as finished.
	BgQuiet = 30 * time.Minute
	// ShellWait: a background shell command is waited for only this long
	// after it was first reported (it may be a server that never exits).
	ShellWait = 5 * time.Minute
)

// Context is how full a session's context window is.
type Context struct {
	Tokens int     `json:"tokens"`
	Limit  int     `json:"limit"`
	Pct    float64 `json:"pct"` // 0..100
	Model  string  `json:"model,omitempty"`
	// Large: every request re-reads this much, whatever the window size
	Large bool `json:"large,omitempty"`
}

// LargeContext is the context size, in tokens, from which a session is
// pointed at /compact: each request re-reads all of it (and is billed for
// it), even when a 1M window shows it as a small percentage.
const LargeContext = 200_000

// paneState is what hooks told us about one pane.
type paneState struct {
	state    string // working | tool | waiting | idle | error | background
	detail   string // tool name / permission message
	session  string
	transcr  string
	at       time.Time
	stale    int // polls where the screen disagrees with "working"
	ctx      *Context
	sum      *Summary
	ctxKey   string // transcript size+mtime the context was read at
	sawHooks bool

	// paused: the main conversation stopped while background work runs
	// (state "background", or "waiting" when a subagent asks meanwhile).
	paused   bool
	bgAgents int
	bgShells []string
	shellAt  map[string]time.Time // when each shell was first reported
	// hubShells: how many of the background shells are waits the hub
	// itself is answering (`claude-hub task next`/`wait` of a main
	// conversation), set by the monitor on every poll. They are no work to
	// wait for: the hub wakes the session when a task has a result.
	hubShells int
}

// HookTracker keeps per-pane state from hook events.
type HookTracker struct {
	mu    sync.Mutex
	panes map[string]*paneState
	last  time.Time
	now   func() time.Time // the clock; tests replace it
}

func NewHookTracker() *HookTracker {
	return &HookTracker{panes: map[string]*paneState{}, now: time.Now}
}

// LastEvent is when any hook event arrived (zero if never).
func (h *HookTracker) LastEvent() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.last
}

// Apply records a hook event.
func (h *HookTracker) Apply(e HookEvent) {
	if e.Pane == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	h.last = now
	p := h.panes[e.Pane]
	if p == nil {
		p = &paneState{state: "idle"}
		h.panes[e.Pane] = p
	}
	p.sawHooks = true
	p.at = now
	if e.Session != "" && e.Session != p.session {
		p.session, p.ctx, p.sum, p.ctxKey = e.Session, nil, nil, ""
		p.paused, p.bgAgents, p.bgShells, p.shellAt = false, 0, nil, nil
	}
	if e.Transcript != "" {
		p.transcr = e.Transcript
	}
	if e.Agent && h.background(p, e) {
		return
	}
	switch e.Event {
	case "SessionStart":
		p.state, p.detail, p.paused = "idle", "", false
	case "UserPromptSubmit", "PostToolUse", "PermissionDenied":
		p.state, p.detail, p.paused = "working", "", false
	case "PreCompact":
		p.state, p.detail, p.paused = "working", "压缩上下文", false
	case "PreToolUse":
		p.state, p.detail, p.paused = "tool", e.Tool, false
	case "PermissionRequest":
		p.state, p.detail = "waiting", e.Tool
	case "Notification":
		// permission prompts and questions need the user; idle reminders don't
		if e.NType == "" || strings.Contains(e.NType, "permission") || strings.Contains(e.NType, "elicitation") {
			if e.NType != "idle_prompt" {
				p.state, p.detail = "waiting", e.Message
			}
		}
	case "PostToolUseFailure":
		p.state, p.detail, p.paused = "working", "工具出错："+e.Tool, false
	case "StopFailure":
		p.state, p.detail, p.paused = "error", e.Message, false
	case "Stop":
		p.bgAgents, p.bgShells = e.BgAgents, e.BgShells
		seen := map[string]time.Time{}
		for _, id := range e.BgShells {
			if t, ok := p.shellAt[id]; ok {
				seen[id] = t
			} else {
				seen[id] = now
			}
		}
		p.shellAt = seen
		p.paused = true
		h.unpause(p, now) // idle unless background work is left
		p.stale = 0
	case "SessionEnd":
		delete(h.panes, e.Pane)
	}
}

// background applies a subagent's event while the main conversation is not
// running (stopped with background work, or idle as far as we know, e.g.
// after a hub restart): it shows the work is alive, not a new turn. Returns
// false when the event should be applied as usual.
func (h *HookTracker) background(p *paneState, e HookEvent) bool {
	switch e.Event {
	case "PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionDenied", "PermissionRequest", "Notification":
	default:
		return false
	}
	if !p.paused && p.state != "idle" && p.state != "error" {
		return false // the main conversation is running: as usual
	}
	if p.bgAgents == 0 {
		p.bgAgents = 1 // a subagent is evidently alive; we missed its Stop
	}
	p.paused = true
	switch e.Event {
	case "PermissionRequest":
		p.state, p.detail = "waiting", e.Tool
	case "Notification":
		if e.NType != "idle_prompt" && (e.NType == "" || strings.Contains(e.NType, "permission") || strings.Contains(e.NType, "elicitation")) {
			p.state, p.detail = "waiting", e.Message
		}
	default:
		h.unpause(p, p.at)
	}
	return true
}

// unpause puts a paused pane back to waiting on its background work, or
// idle when there is none left.
func (h *HookTracker) unpause(p *paneState, now time.Time) {
	if w := h.waitsFor(p, now); w != "" {
		p.state, p.detail = "background", w
	} else {
		p.state, p.detail, p.paused = "idle", "", false
	}
}

// waitsFor describes the background work a paused pane still waits for, or
// "" if there is none: subagents until nothing was heard for BgQuiet, shell
// commands for ShellWait after they were first reported.
func (h *HookTracker) waitsFor(p *paneState, now time.Time) string {
	agents := p.bgAgents
	if now.Sub(p.at) > BgQuiet {
		agents = 0
	}
	shells := 0
	for _, id := range p.bgShells {
		if t, ok := p.shellAt[id]; ok && now.Sub(t) < ShellWait {
			shells++
		}
	}
	// Stop reports only ids, not which is the hub's wait: of all reported
	// shells, those beyond the hub's are other work (still counted only
	// within ShellWait)
	shells = min(shells, max(len(p.bgShells)-p.hubShells, 0))
	var parts []string
	if agents > 0 {
		parts = append(parts, strconv.Itoa(agents)+" 个子代理")
	}
	if shells > 0 {
		parts = append(parts, strconv.Itoa(shells)+" 个命令")
	}
	if len(parts) == 0 {
		return ""
	}
	return "等后台任务：" + strings.Join(parts, "、")
}

// prune forgets panes that no longer exist (killed without SessionEnd).
// Panes heard from after listedAt may be newer than the listing: kept.
func (h *HookTracker) prune(alive map[string]bool, listedAt time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, p := range h.panes {
		if !alive[id] && p.at.Before(listedAt) {
			delete(h.panes, id)
		}
	}
}

// resolve combines hook state with what the screen shows. ok=false means no
// hook information for this pane: fall back to the screen alone.
func (h *HookTracker) resolve(pane, screen string) (status, detail string, ctx *Context, ok bool) {
	return h.resolveWith(pane, screen, 0)
}

// resolveWith is resolve where hubShells of the pane's background shells
// are the hub's own waits (see paneState.hubShells).
func (h *HookTracker) resolveWith(pane, screen string, hubShells int) (status, detail string, ctx *Context, ok bool) {
	h.mu.Lock()
	p := h.panes[pane]
	if p == nil || !p.sawHooks {
		h.mu.Unlock()
		return "", "", nil, false
	}
	p.hubShells = hubShells
	st := p.state
	now := h.now()
	switch {
	case st == "background":
		// stopped with background work: it stays a turn in progress until
		// Claude Code wakes the session, or there is nothing left to wait for
		p.stale = 0
		h.unpause(p, now)
		st = p.state
	case (st == "working" || st == "tool") && screen != "working" && screen != "waiting":
		// Esc interrupts don't fire Stop: trust the screen after ~6s
		p.stale++
		if p.stale >= 3 && now.Sub(p.at) > 5*time.Second {
			p.state, p.detail, p.stale = "idle", "", 0
			st = "idle"
		}
	case st == "waiting" && screen == "working" && now.Sub(p.at) > 3*time.Second:
		p.state, p.detail = "working", ""
		if p.paused {
			h.unpause(p, now)
		}
		st = p.state
	case st == "waiting" && screen == "idle":
		// the dialog is gone without a hook saying so (dismissed with Esc,
		// or the notification arrived after a quick approval)
		p.stale++
		if p.stale >= 3 && now.Sub(p.at) > 5*time.Second {
			p.state, p.detail, p.stale = "idle", "", 0
			if p.paused { // a subagent asked: back to waiting on the work
				h.unpause(p, now)
			}
			st = p.state
		}
	case (st == "idle" || st == "error") && screen == "working":
		st = "working" // a turn started before hooks were installed
	default:
		p.stale = 0
	}
	status, detail = st, describe(st, p.detail)
	if st == "tool" || st == "background" {
		status = "working"
	}
	transcr, ctxKey := p.transcr, p.ctxKey
	h.mu.Unlock()

	// Read context only when the transcript changed, and without the lock:
	// parsing can take a while and hook events must not wait for it.
	if transcr != "" {
		if fi, err := os.Stat(transcr); err == nil {
			if key := fi.ModTime().String() + "/" + itoa(fi.Size()); key != ctxKey {
				c, sum := ReadTranscript(transcr)
				h.mu.Lock()
				// skip if the pane moved on (new session or transcript) meanwhile
				if h.panes[pane] == p && p.transcr == transcr {
					p.ctxKey = key
					if c != nil {
						p.ctx = c
					}
					p.sum = keepTitle(sum, p.sum)
				}
				h.mu.Unlock()
			}
		}
	}
	h.mu.Lock()
	ctx = p.ctx
	h.mu.Unlock()
	return status, detail, ctx, true
}

// summary is the latest transcript summary of a hooked pane.
func (h *HookTracker) summary(pane string) *Summary {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.panes[pane]; p != nil {
		return p.sum
	}
	return nil
}

// keepTitle keeps the previous title when the tail no longer contains one
// (the AI title is written early; long turns push it out of the tail).
func keepTitle(now, prev *Summary) *Summary {
	if now == nil {
		return prev
	}
	if now.Title == "" && prev != nil {
		now.Title = prev.Title
	}
	return now
}

func describe(state, detail string) string {
	switch state {
	case "tool":
		if detail != "" {
			return "运行 " + detail
		}
		return "运行工具"
	case "working", "background":
		if detail != "" {
			return detail
		}
		return "思考中"
	case "waiting":
		if detail != "" {
			return "等你确认：" + detail
		}
		return "等你确认"
	case "error":
		if detail != "" {
			return "出错：" + detail
		}
		return "出错了"
	}
	return ""
}

func itoa(n int64) string {
	b := []byte{}
	if n == 0 {
		return "0"
	}
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// transcript is the transcript path hooks reported for a pane.
func (h *HookTracker) transcript(pane string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.panes[pane]; p != nil {
		return p.transcr
	}
	return ""
}
