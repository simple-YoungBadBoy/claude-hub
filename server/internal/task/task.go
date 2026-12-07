// Package task keeps the hub's tasks: one requirement handed to its own
// Claude Code session, usually in its own git worktree (Claude Code's
// `--worktree`), from dispatch through review to cleanup. A worker is an
// ordinary session; the hub adds no prompt text of its own. Tasks persist in
// the data directory and outlive their sessions as history.
package task

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"claudehub/internal/store"
	"claudehub/internal/tmux"
)

// States of a task as the page shows it.
const (
	Starting = "starting" // no activity yet
	Working  = "working"
	Waiting  = "waiting" // waiting for the user (a question, an error)
	Review   = "review"  // finished a turn and idle: 待验收
	Ended    = "ended"
)

// Task is one requirement and the session working on it.
type Task struct {
	ID           string `json:"id"`
	Dir          string `json:"dir"` // the project: the main checkout, not the worktree
	Text         string `json:"text"`
	Title        string `json:"title"`
	Session      string `json:"session"`
	Parent       string `json:"parent,omitempty"`       // the session that dispatched it (resolved from its pane by the hub)
	Worktree     string `json:"worktree,omitempty"`     // name, as given to --worktree
	WorktreePath string `json:"worktreePath,omitempty"` // recorded at creation; the only path ever removed
	Branch       string `json:"branch,omitempty"`
	Model        string `json:"model,omitempty"`
	Created      int64  `json:"created"`
	Ended        int64  `json:"ended,omitempty"`
	Last         string `json:"last,omitempty"`   // the worker's last words
	Active       bool   `json:"active,omitempty"` // has shown activity (survives restarts)
	Removed      bool   `json:"removed,omitempty"`
	BranchGone   bool   `json:"branchGone,omitempty"`
	State        string `json:"state"`
	Git          *Facts `json:"git,omitempty"`
	// Rev counts the results a task had for its parent (each time it went
	// into Review, Waiting or Ended); Told is the last one `task next`
	// delivered. Rev > Told: a result the parent hasn't seen yet.
	Rev  int `json:"rev,omitempty"`
	Told int `json:"told,omitempty"`
}

const (
	MaxPerCall = 8
	maxText    = 32 << 10
	PerWorker  = 300 << 20 // roughly what one Claude process takes
	// a session missing from a listing this soon after it was started may
	// just not be in that listing yet
	startGrace = 5 * time.Second
)

// Manager holds the tasks. Start and Kill reach tmux; tests replace them.
type Manager struct {
	dir     string // data directory
	Command string // the claude command (the server's -cmd)
	// Start opens a session running argv in dir and returns its name.
	Start func(name, dir string, argv []string) (string, error)
	Kill  func(name string) error
	// Mem reports available and total memory (ok=false: unknown).
	Mem func() (avail, total int64, ok bool)
	// ConfigFile is Claude Code's ~/.claude.json, read to tell whether a
	// directory is trusted ("" skips the check).
	ConfigFile string
	// OnChange receives the list whenever a task changes.
	OnChange func([]Task)
	// Sessions, when set, is the latest session list (nil until the monitor
	// has polled); Run syncs with it too (a session that ended before the
	// monitor reported a change).
	Sessions func() []tmux.Session
	// PaneSession resolves a tmux pane id to its session ("" when unknown):
	// a dispatching session is named by its pane, never by the client.
	PaneSession func(pane string) string

	mu      sync.Mutex
	tasks   []*Task
	gitMu   sync.Mutex    // one git refresh at a time
	changeC chan struct{} // closed and replaced on every change
}

// Open loads the tasks saved in dataDir.
func Open(dataDir string) *Manager {
	m := &Manager{dir: dataDir, Start: tmux.CreateArgv, Kill: tmux.Kill, PaneSession: tmux.PaneSession, changeC: make(chan struct{})}
	var saved []*Task
	if err := store.Load(m.file(), &saved); err == nil {
		m.tasks = saved
	}
	return m
}

func (m *Manager) file() string              { return filepath.Join(m.dir, "tasks.json") }
func (m *Manager) textDir() string           { return filepath.Join(m.dir, "tasks") }
func (m *Manager) textFile(id string) string { return filepath.Join(m.textDir(), id+".txt") }

// List is a copy of every task, newest first.
func (m *Manager) List() []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.listLocked()
}

func (m *Manager) listLocked() []Task {
	out := make([]Task, 0, len(m.tasks))
	for i := len(m.tasks) - 1; i >= 0; i-- { // newest first, also within a second
		t := m.tasks[i]
		c := *t
		if t.Git != nil {
			g := *t.Git
			c.Git = &g
		}
		out = append(out, c)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created > out[j].Created })
	return out
}

// Changes is closed at the next change of any task (a fresh channel each
// time): a waiter takes it, reads the list, and waits on it.
func (m *Manager) Changes() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changeC == nil {
		m.changeC = make(chan struct{})
	}
	return m.changeC
}

// changed saves and announces the list. Called with mu held.
func (m *Manager) changed() {
	if m.changeC != nil {
		close(m.changeC)
	}
	m.changeC = make(chan struct{})
	if err := store.Save(m.file(), m.tasks); err != nil {
		fmt.Fprintln(os.Stderr, "tasks.json:", err)
	}
	if m.OnChange != nil {
		m.OnChange(m.listLocked())
	}
}

func (m *Manager) find(id string) *Task {
	for _, t := range m.tasks {
		if t.ID == id {
			return t
		}
	}
	return nil
}

// ---- dispatch ----

// Request is one dispatch: one task per text.
type Request struct {
	Dir      string   `json:"dir"`
	Texts    []string `json:"texts"`
	Worktree *bool    `json:"worktree"` // nil: yes when the directory is a git repository
	Model    string   `json:"model"`
	// Pane is the tmux pane the request came from (`claude-hub task new`
	// sends $TMUX_PANE); the hub resolves it to the dispatching session.
	Pane string `json:"pane"`
}

var paneRe = regexp.MustCompile(`^%[0-9]{1,9}$`)

// ValidPane reports whether p looks like a tmux pane id ("%12").
func ValidPane(p string) bool { return paneRe.MatchString(p) }

var modelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

// ValidModel reports whether a model name may go on the command line.
func ValidModel(m string) bool { return m == "" || modelRe.MatchString(m) }

// Title is a requirement's first non-empty line, clipped.
func Title(text string) string {
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return clip(l, 60)
		}
	}
	return ""
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// MemCheck refuses to start n more workers when that would leave memory
// tight: the same line the new-session dialog warns at (15% of the total or
// 500 MB, whichever is more), after ~300 MB for each new Claude.
func MemCheck(avail, total int64, n int) error {
	floor := max(total*15/100, int64(500<<20))
	need := int64(n) * PerWorker
	if avail-need < floor {
		return fmt.Errorf("内存紧张：服务器还剩 %s，再开 %d 个 Claude 大约要 %s。先关掉一些不用的会话再派", fmtBytes(avail), n, fmtBytes(need))
	}
	return nil
}

func fmtBytes(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%d MB", n>>20)
}

// Trusted reports whether Claude Code's config marks dir as trusted;
// known=false when the config can't be read or has no project list (then
// nothing can be said). `claude --worktree` refuses an untrusted directory
// and exits at once.
func Trusted(configFile, dir string) (trusted, known bool) {
	f, err := os.Open(configFile)
	if err != nil {
		return false, false
	}
	defer f.Close()
	var cfg struct {
		Projects map[string]struct {
			HasTrustDialogAccepted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 64<<20)).Decode(&cfg); err != nil || cfg.Projects == nil {
		return false, false
	}
	return cfg.Projects[dir].HasTrustDialogAccepted, true
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Script is the shell line a worker's pane runs: the requirement is read
// from a file the hub wrote, so no user text is ever part of the command.
// worktree and model must have passed ValidName / ValidModel.
func Script(claude, textFile, worktree, model string) string {
	var b strings.Builder
	b.WriteString("exec ")
	b.WriteString(claude)
	if worktree != "" {
		b.WriteString(" --worktree " + worktree)
	}
	if model != "" {
		b.WriteString(" --model " + model)
	}
	b.WriteString(` "$(cat -- ` + shellQuote(textFile) + `)"`)
	return b.String()
}

// promptText is what goes into the file. Claude Code's argument parser
// would read a text starting with "-" as an option, and a single word as a
// subcommand ("update", "doctor"): a leading space keeps both a prompt.
func promptText(text string) string {
	if strings.HasPrefix(text, "-") || !strings.ContainsFunc(text, unicode.IsSpace) {
		return " " + text
	}
	return text
}

func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// Create starts one task per text. Tasks already started stay when a later
// one fails; the error says what happened.
func (m *Manager) Create(req Request) ([]Task, error) {
	var texts []string
	for _, t := range req.Texts {
		t = strings.TrimSpace(strings.ReplaceAll(t, "\r\n", "\n"))
		if t == "" {
			continue
		}
		if len(t) > maxText {
			return nil, errors.New("需求太长了（每个最多 32 KB）")
		}
		if strings.ContainsRune(t, 0) {
			return nil, errors.New("需求里有不能用的字符")
		}
		texts = append(texts, t)
	}
	if len(texts) == 0 {
		return nil, errors.New("先写需求")
	}
	if len(texts) > MaxPerCall {
		return nil, fmt.Errorf("一次最多派 %d 个任务", MaxPerCall)
	}
	model := strings.TrimSpace(req.Model)
	if !ValidModel(model) {
		return nil, errors.New("模型名不对")
	}
	dir := filepath.Clean(req.Dir)
	if !filepath.IsAbs(dir) {
		return nil, errors.New("项目目录要写完整路径")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("目录不存在: %s", dir)
	}
	proj := Inspect(dir)
	useWT := proj.Repo
	if req.Worktree != nil {
		useWT = *req.Worktree
	}
	if useWT && !proj.Repo {
		return nil, errors.New("这个目录不是有提交的 git 仓库，不能用独立 worktree：关掉它再派")
	}
	if m.Mem != nil {
		if avail, total, ok := m.Mem(); ok {
			if err := MemCheck(avail, total, len(texts)); err != nil {
				return nil, err
			}
		}
	}
	if useWT && m.ConfigFile != "" {
		if ok, known := Trusted(m.ConfigFile, proj.Dir); known && !ok {
			return nil, fmt.Errorf("Claude 还没信任过 %s，用 worktree 会直接退出：先在这个目录里开一次普通对话，选「Yes, I trust this folder」，再派任务", proj.Dir)
		}
	}
	if useWT {
		if err := ignoreWorktrees(proj.Dir); err != nil {
			fmt.Fprintln(os.Stderr, "info/exclude:", err)
		}
	}
	if err := os.MkdirAll(m.textDir(), 0o700); err != nil {
		return nil, err
	}
	parent := ""
	if ValidPane(req.Pane) && m.PaneSession != nil {
		parent = m.PaneSession(req.Pane)
	}

	m.mu.Lock()
	used := map[string]bool{}
	for _, t := range m.tasks {
		if t.Dir == proj.Dir && t.Worktree != "" && !t.Removed {
			used[t.Worktree] = true
		}
	}
	m.mu.Unlock()

	var made []Task
	for _, text := range texts {
		t := &Task{ID: newID(), Dir: proj.Dir, Text: text, Title: Title(text), Model: model, Parent: parent, Created: time.Now().Unix(), State: Starting}
		name := "task-" + t.ID[:6]
		if useWT {
			wt := uniqueName(baseName(t.Title, t.ID), func(n string) bool { return used[n] || nameTaken(proj.Dir, n) })
			if !ValidName(wt) {
				return made, errors.New("没能给 worktree 起名字")
			}
			used[wt] = true
			t.Worktree, t.Branch = wt, "worktree-"+wt
			t.WorktreePath = filepath.Join(proj.Dir, ".claude", "worktrees", wt)
			name = wt
		}
		file := m.textFile(t.ID)
		if err := os.WriteFile(file, []byte(promptText(text)), 0o600); err != nil {
			return made, err
		}
		script := Script(m.Command, file, t.Worktree, model)
		sess, err := m.Start(name, proj.Dir, []string{"/bin/sh", "-c", script})
		if err != nil {
			os.Remove(file)
			return made, err
		}
		t.Session = sess
		m.mu.Lock()
		m.tasks = append(m.tasks, t)
		m.changed()
		m.mu.Unlock()
		made = append(made, *t)
	}
	return made, nil
}

// ---- following the sessions ----

// state derives a live task's state from its session (nil: not listed).
func state(t *Task, s *tmux.Session) string {
	switch {
	case t.Ended != 0:
		return Ended
	case s == nil:
		return Starting
	case s.Status == "working":
		return Working
	case s.Status == "waiting" || s.Status == "error":
		return Waiting
	case t.Active:
		return Review
	}
	return Starting
}

// Sync follows the session list: activity, last words, and tasks whose
// session is gone (closed, or Claude exited) move to history.
func (m *Manager) Sync(list []tmux.Session) {
	m.SyncAt(list, time.Now())
}

func (m *Manager) SyncAt(list []tmux.Session, now time.Time) {
	by := map[string]*tmux.Session{}
	for i := range list {
		by[list[i].Name] = &list[i]
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	dirty := false
	for _, t := range m.tasks {
		if t.Ended != 0 {
			continue
		}
		before := *t
		s := by[t.Session]
		if s == nil {
			if now.Sub(time.Unix(t.Created, 0)) < startGrace {
				continue
			}
			t.Ended = now.Unix()
			if !t.Active && t.Last == "" && now.Sub(time.Unix(t.Created, 0)) < 2*time.Minute {
				t.Last = "会话启动后很快就结束了，没有开始工作（可以看服务器日志，或在这个目录里直接运行 claude 试试）"
			}
		} else {
			last := ""
			if s.Summary != nil && s.Exact {
				last = s.Summary.Last
			}
			if s.Status == "working" || s.Status == "waiting" || s.Status == "error" || s.DoneAt > 0 || last != "" {
				t.Active = true
			}
			if last != "" {
				t.Last = last
			}
		}
		t.State = state(t, s)
		if t.State != before.State && Result(t.State) {
			t.Rev++
		}
		if before.State != t.State || before.Last != t.Last || before.Active != t.Active || before.Ended != t.Ended {
			dirty = true
		}
	}
	if dirty {
		m.changed()
	}
}

// Renamed follows a session's new name, as a worker's and as a parent's.
func (m *Manager) Renamed(old, name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	dirty := false
	for _, t := range m.tasks {
		if t.Ended == 0 && t.Session == old {
			t.Session = name
			dirty = true
		}
		if t.Parent == old {
			t.Parent = name
			dirty = true
		}
	}
	if dirty {
		m.changed()
	}
}

// Result reports whether a task in this state has something to tell its
// parent: it finished a turn, asks something, or ended.
func Result(state string) bool { return state == Review || state == Waiting || state == Ended }

// Pending reports whether a task has a result its parent hasn't been told.
func (t *Task) Pending() bool { return t.Parent != "" && t.Rev > t.Told && Result(t.State) }

// Live reports whether a parent still has something to wait for from a
// task: it is working, has an untold result, or asks something (answered,
// it works on and reports again).
func (t *Task) Live() bool {
	return t.State == Starting || t.State == Working || t.State == Waiting || t.Pending()
}

// Inbox is what a parent session's `task next` gets: its tasks with untold
// results, oldest first, and how many others are still live.
func (m *Manager) Inbox(parent string) (pending []Task, live int) {
	if parent == "" {
		return nil, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tasks {
		if t.Parent != parent {
			continue
		}
		switch {
		case t.Pending():
			c := *t
			if t.Git != nil {
				g := *t.Git
				c.Git = &g
			}
			pending = append(pending, c)
		case t.Live():
			live++
		}
	}
	return pending, live
}

// Ack is a delivered result: one task and the Rev it was delivered at.
type Ack struct {
	ID  string `json:"id"`
	Rev int    `json:"rev"`
}

// Told records results delivered to parent (only its own tasks, only
// forward, never past what happened). It returns how many it took.
func (m *Manager) Told(parent string, acks []Ack) int {
	if parent == "" {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, a := range acks {
		t := m.find(a.ID)
		if t == nil || t.Parent != parent || a.Rev <= t.Told || a.Rev > t.Rev {
			continue
		}
		t.Told = a.Rev
		n++
	}
	if n > 0 {
		m.changed()
	}
	return n
}

// Finished reports whether a task is done for a waiter: it finished a turn
// and is to review, or it ended. A worker waiting on its user is not.
func Finished(state string) bool { return state == Review || state == Ended }

// WaitDone reports whether a wait on tasks in these states is over: all of
// them finished, or with any, one of them.
func WaitDone(states []string, any bool) bool {
	if len(states) == 0 {
		return true
	}
	n := 0
	for _, s := range states {
		if Finished(s) {
			n++
		}
	}
	if any {
		return n > 0
	}
	return n == len(states)
}

// ---- git facts ----

// RefreshGit re-reads the git facts of tasks with a worktree: live ones
// every call, ended ones (history, for "clean up") when older than a minute.
func (m *Manager) RefreshGit(force bool) {
	m.gitMu.Lock()
	defer m.gitMu.Unlock()
	type job struct{ id, repo, wt, branch string }
	var jobs []job
	now := time.Now().Unix()
	m.mu.Lock()
	for _, t := range m.tasks {
		if t.WorktreePath == "" || t.Removed {
			continue
		}
		if t.Ended != 0 && !force && t.Git != nil && now-t.Git.At < 60 {
			continue
		}
		jobs = append(jobs, job{t.ID, t.Dir, t.WorktreePath, t.Branch})
	}
	m.mu.Unlock()
	if len(jobs) > 40 {
		jobs = jobs[:40]
	}
	got := map[string]Facts{}
	noBranch := map[string]bool{}
	for _, j := range jobs {
		f := readFacts(j.repo, j.wt)
		got[j.id] = f
		if !f.Exists && branchRe.MatchString(j.branch) {
			// Claude Code removes an unchanged worktree and its branch on exit
			if _, err := git(j.repo, "rev-parse", "--verify", "-q", "refs/heads/"+j.branch); err != nil {
				noBranch[j.id] = true
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	changed := false
	for id, f := range got {
		t := m.find(id)
		if t == nil {
			continue
		}
		old := t.Git
		t.Git = &f
		if old == nil || old.Exists != f.Exists || old.Branch != f.Branch || old.Base != f.Base || old.Dirty != f.Dirty || old.Ahead != f.Ahead {
			changed = true
		}
		if !f.Exists && t.Ended != 0 {
			t.Removed = true // removed outside the hub (or by Claude Code on exit)
			t.BranchGone = t.BranchGone || noBranch[id]
			changed = true
		}
	}
	if changed {
		m.changed()
	}
}

// syncLatest syncs with Sessions, but never with a list the monitor hasn't
// made yet (nil before its first successful poll): that would end every task.
func (m *Manager) syncLatest() {
	if m.Sessions == nil {
		return
	}
	if l := m.Sessions(); l != nil {
		m.Sync(l)
	}
}

// Run refreshes git facts every interval until stop is closed.
func (m *Manager) Run(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		m.syncLatest()
		m.RefreshGit(false)
		select {
		case <-t.C:
		case <-stop:
			return
		}
	}
}

// ---- finishing ----

// Finish ends a task: its session is closed and, with clean, its worktree
// removed and its branch deleted, with plain `git worktree remove` and
// `git branch -d` (no force). Cleaning is refused up front, before anything
// is closed, while the worktree has uncommitted changes or commits not
// merged into the main checkout. What git still refused afterwards is
// reported in notes; the worktree or branch then stays. Works for ended
// tasks too (cleaning up from history).
func (m *Manager) Finish(id string, clean bool) (*Task, []string, error) {
	m.mu.Lock()
	t := m.find(id)
	if t == nil {
		m.mu.Unlock()
		return nil, nil, errors.New("没有这个任务")
	}
	c := *t
	m.mu.Unlock()
	if clean && c.WorktreePath != "" && !c.Removed {
		if err := c.checkPaths(); err != nil {
			return nil, nil, err
		}
		if err := mergedCheck(&c); err != nil {
			return nil, nil, err
		}
	}
	if c.Ended == 0 {
		if m.Kill != nil {
			if err := m.Kill(c.Session); err != nil && !strings.Contains(err.Error(), "can't find") {
				fmt.Fprintln(os.Stderr, "task kill:", err)
			}
		}
		m.mu.Lock()
		if t := m.find(id); t != nil && t.Ended == 0 {
			t.Ended, t.State = time.Now().Unix(), Ended
			m.changed()
		}
		m.mu.Unlock()
	}
	var notes []string
	if clean && c.WorktreePath != "" && !c.Removed {
		removed, branchGone, n := removeWorktree(&c)
		notes = n
		m.mu.Lock()
		if t := m.find(id); t != nil {
			t.Removed = t.Removed || removed
			t.BranchGone = t.BranchGone || branchGone
			if removed {
				t.Git = &Facts{At: time.Now().Unix()}
			}
			m.changed()
		}
		m.mu.Unlock()
	} else if clean && c.Removed && !c.BranchGone && c.Branch != "" {
		gone, n := deleteBranch(&c)
		notes = n
		m.mu.Lock()
		if t := m.find(id); t != nil && gone {
			t.BranchGone = true
			m.changed()
		}
		m.mu.Unlock()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if t := m.find(id); t != nil {
		out := *t
		return &out, notes, nil
	}
	return nil, notes, nil
}

// checkPaths makes sure the recorded worktree is one the hub could have
// created: <project>/.claude/worktrees/<valid name>, branch worktree-<name>.
func (t *Task) checkPaths() error {
	if !ValidName(t.Worktree) || !filepath.IsAbs(t.Dir) ||
		t.WorktreePath != filepath.Join(t.Dir, ".claude", "worktrees", t.Worktree) ||
		(t.Branch != "" && !branchRe.MatchString(t.Branch)) {
		return errors.New("这个任务记录的 worktree 路径不对，不动它")
	}
	return nil
}

// mergedCheck refuses cleaning while something would be lost.
func mergedCheck(t *Task) error {
	f := readFacts(t.Dir, t.WorktreePath)
	if !f.Exists {
		return nil
	}
	if f.Dirty > 0 {
		return fmt.Errorf("worktree 里还有 %d 个文件没提交，先让它提交（或自己处理）再清理", f.Dirty)
	}
	if f.Ahead > 0 {
		return fmt.Errorf("分支 %s 还有 %d 个提交没合并进 %s，合并后再清理", f.Branch, f.Ahead, f.Base)
	}
	return nil
}

// lockWait is how many tenths of a second to wait for a closed worker to exit.
var lockWait = 50

// removeWorktree removes the recorded worktree and then its branch. The
// lock Claude Code leaves on a worktree it ran in is released only when
// that Claude process has exited.
func removeWorktree(t *Task) (removed, branchGone bool, notes []string) {
	if err := t.checkPaths(); err != nil {
		return false, false, []string{err.Error()}
	}
	list, err := listWorktrees(t.Dir)
	if err != nil {
		return false, false, []string{"读不到 worktree 列表：" + err.Error()}
	}
	var e *worktreeEntry
	for i := range list {
		if samePath(list[i].path, t.WorktreePath) {
			e = &list[i]
		}
	}
	if e == nil {
		if _, err := os.Stat(t.WorktreePath); err == nil {
			return false, false, []string{"这个目录已经不是仓库登记的 worktree 了，没有动它：" + t.WorktreePath}
		}
		removed = true // already gone
	} else {
		if e.locked {
			alive, ours := lockHolderAlive(e.lock)
			for i := 0; alive && i < lockWait; i++ { // the session was just closed: Claude may take a moment
				time.Sleep(100 * time.Millisecond)
				alive, _ = lockHolderAlive(e.lock)
			}
			switch {
			case !ours:
				return false, false, []string{fmt.Sprintf("worktree 被锁定了（%s），保留了", strings.TrimSpace(e.lock))}
			case alive:
				return false, false, []string{"worktree 里的 Claude 还在运行，保留了"}
			}
			if _, err := git(t.Dir, "worktree", "unlock", t.WorktreePath); err != nil {
				return false, false, []string{"解锁 worktree 失败：" + err.Error()}
			}
		}
		if _, err := git(t.Dir, "worktree", "remove", t.WorktreePath); err != nil {
			msg := err.Error()
			if strings.Contains(msg, "modified or untracked") {
				msg = "里面还有没提交的改动或新文件"
			}
			return false, false, []string{"worktree 保留了：" + msg}
		}
		removed = true
	}
	gone, n := deleteBranch(t)
	return removed, gone, n
}

// deleteBranch deletes the task's branch with `git branch -d`.
func deleteBranch(t *Task) (bool, []string) {
	if t.Branch == "" || !branchRe.MatchString(t.Branch) {
		return false, nil
	}
	if _, err := git(t.Dir, "rev-parse", "--verify", "-q", "refs/heads/"+t.Branch); err != nil {
		return true, nil // gone already
	}
	if _, err := git(t.Dir, "branch", "-d", t.Branch); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "not fully merged") {
			msg = "还有没合并的提交"
		}
		return false, []string{fmt.Sprintf("分支 %s 保留了：%s", t.Branch, msg)}
	}
	return true, nil
}

// Delete forgets an ended task (its worktree, if any, is left alone).
func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, t := range m.tasks {
		if t.ID != id {
			continue
		}
		if t.Ended == 0 {
			return errors.New("任务还在进行，先结束它")
		}
		m.tasks = append(m.tasks[:i], m.tasks[i+1:]...)
		os.Remove(m.textFile(id))
		m.changed()
		return nil
	}
	return errors.New("没有这个任务")
}
