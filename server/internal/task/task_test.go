package task

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"claudehub/internal/tmux"
)

// gitEnv isolates git from the user's configuration and gives it an identity.
func gitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newRepo makes a repository with one commit on main.
func newRepo(t *testing.T) string {
	t.Helper()
	gitEnv(t)
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)
	run(t, dir, "git", "add", ".")
	run(t, dir, "git", "commit", "-qm", "init")
	return dir
}

func TestScriptKeepsHostileTextOutOfTheCommand(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "pwned")
	got := filepath.Join(dir, "args")
	// a stand-in claude that records its arguments
	fake := filepath.Join(dir, "claude")
	os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\\n' \"$#\" > \""+got+"\"\nfor a; do printf '[%s]' \"$a\" >> \""+got+"\"; done\n"), 0o755)
	text := "it's \"quoted\" $(touch " + marker + ") `touch " + marker + "` ; touch " + marker + "\nsecond line $HOME \\ 'x'"
	file := filepath.Join(dir, "it's a dir", "t.txt") // a quote in the hub's own path too
	os.MkdirAll(filepath.Dir(file), 0o700)
	os.WriteFile(file, []byte(promptText(text)), 0o600)

	script := Script(fake, file, "fix-login", "haiku")
	if strings.Contains(script, "touch") || strings.Contains(script, "quoted") {
		t.Fatalf("requirement text leaked into the command: %s", script)
	}
	out, err := exec.Command("/bin/sh", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the requirement ran as shell code")
	}
	b, _ := os.ReadFile(got)
	want := "5\n[--worktree][fix-login][--model][haiku][" + text + "]"
	if string(b) != want {
		t.Fatalf("claude got\n%q\nwant\n%q", b, want)
	}
}

func TestPromptTextGuardsOptionsAndSubcommands(t *testing.T) {
	for in, want := range map[string]string{
		"- fix the login\n- and the logout": " - fix the login\n- and the logout",
		"update":                            " update",
		"修复登录页":                             " 修复登录页",
		"fix the login":                     "fix the login",
	} {
		if got := promptText(in); got != want {
			t.Errorf("promptText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidModel(t *testing.T) {
	for _, m := range []string{"", "opus", "haiku", "claude-opus-5-5", "sonnet-4.5"} {
		if !ValidModel(m) {
			t.Errorf("%q refused", m)
		}
	}
	for _, m := range []string{"opus; rm -rf /", "$(id)", "Opus", "-x", "a b", "x'y"} {
		if ValidModel(m) {
			t.Errorf("%q accepted", m)
		}
	}
}

func TestNames(t *testing.T) {
	if n := baseName("Fix the login page, then add OAuth 2 support for GitHub", "abcdef1234"); n != "fix-the-login-page-then-add" || !ValidName(n) {
		t.Errorf("ascii words: %q", n)
	}
	if n := baseName("修复登录页", "ABCDEF1234"); n != "task-abcdef" {
		t.Errorf("no ascii words: %q", n)
	}
	if n := baseName("修复 v2 的登录", "abcdef1234"); n != "task-abcdef" {
		t.Errorf("too short: %q", n)
	}
	taken := map[string]bool{"fix-login": true, "fix-login-2": true}
	if n := uniqueName("fix-login", func(s string) bool { return taken[s] }); n != "fix-login-3" {
		t.Errorf("unique: %q", n)
	}
	long := strings.Repeat("a", 41)
	if n := uniqueName(long, func(s string) bool { return s == long }); !ValidName(n) || n == long {
		t.Errorf("long unique: %q", n)
	}
	for _, bad := range []string{"", "-x", "a/b", "../x", "A", strings.Repeat("a", 42), "a b"} {
		if ValidName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}

	repo := newRepo(t)
	run(t, repo, "git", "branch", "worktree-taken")
	run(t, repo, "git", "branch", "plain")
	os.MkdirAll(filepath.Join(repo, ".claude", "worktrees", "folder"), 0o755)
	for _, n := range []string{"taken", "plain", "folder"} {
		if !nameTaken(repo, n) {
			t.Errorf("%q not seen as taken", n)
		}
	}
	if nameTaken(repo, "free") {
		t.Error("free name seen as taken")
	}
}

func TestMemCheck(t *testing.T) {
	const gb = int64(1 << 30)
	if err := MemCheck(4*gb, 8*gb, 2); err != nil {
		t.Errorf("plenty refused: %v", err)
	}
	// 8 GB total: floor 1.2 GB; 1.5 GB left minus 2×300 MB is under it
	if err := MemCheck(3*gb/2, 8*gb, 2); err == nil || !strings.Contains(err.Error(), "内存紧张") {
		t.Errorf("tight accepted: %v", err)
	}
	// small box: the 500 MB floor applies
	if err := MemCheck(700<<20, 2*gb, 1); err == nil {
		t.Error("700 MB with one more worker accepted")
	}
}

func TestTrusted(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, ".claude.json")
	if _, known := Trusted(cfg, "/x"); known {
		t.Error("missing config is known")
	}
	os.WriteFile(cfg, []byte(`{"projects":{"/x":{"hasTrustDialogAccepted":true},"/y":{}}}`), 0o600)
	if ok, known := Trusted(cfg, "/x"); !ok || !known {
		t.Error("/x not trusted")
	}
	if ok, known := Trusted(cfg, "/y"); ok || !known {
		t.Error("/y trusted")
	}
	if ok, known := Trusted(cfg, "/z"); ok || !known {
		t.Error("/z trusted")
	}
	os.WriteFile(cfg, []byte(`{"other":1}`), 0o600)
	if _, known := Trusted(cfg, "/x"); known {
		t.Error("config without projects is known")
	}
}

func TestIgnoreWorktreesOnce(t *testing.T) {
	repo := newRepo(t)
	os.MkdirAll(filepath.Join(repo, ".claude", "worktrees", "x"), 0o755)
	os.WriteFile(filepath.Join(repo, ".claude", "worktrees", "x", "f"), []byte("x"), 0o644)
	if s := run(t, repo, "git", "status", "--porcelain"); !strings.Contains(s, ".claude/") {
		t.Fatalf("expected untracked .claude/: %q", s)
	}
	for i := 0; i < 2; i++ {
		if err := ignoreWorktrees(repo); err != nil {
			t.Fatal(err)
		}
	}
	if s := run(t, repo, "git", "status", "--porcelain"); s != "" {
		t.Errorf("status not clean: %q", s)
	}
	b, _ := os.ReadFile(filepath.Join(repo, ".git", "info", "exclude"))
	if strings.Count(string(b), "/.claude/worktrees/") != 1 {
		t.Errorf("exclude:\n%s", b)
	}
}

// fakeManager starts no sessions; it records what would have run.
func fakeManager(t *testing.T) (*Manager, *[][]string) {
	t.Helper()
	m := Open(t.TempDir())
	m.Command = "claude"
	var started [][]string
	m.Start = func(name, dir string, argv []string) (string, error) {
		started = append(started, append([]string{name, dir}, argv...))
		return "cc-" + name, nil
	}
	m.Kill = func(string) error { return nil }
	m.PaneSession = func(pane string) string { // never the real tmux
		return map[string]string{"%3": "cc-main"}[pane]
	}
	return m, &started
}

// The dispatching session comes from the pane the request names, resolved
// by the hub; an unknown or malformed pane means no parent.
func TestParentFromPane(t *testing.T) {
	repo := newRepo(t)
	m, _ := fakeManager(t)
	asked := []string{}
	resolve := m.PaneSession
	m.PaneSession = func(p string) string { asked = append(asked, p); return resolve(p) }
	for _, c := range []struct{ pane, want string }{{"%3", "cc-main"}, {"%99", ""}, {"", ""}, {"cc-main", ""}, {"%3;x", ""}} {
		made, err := m.Create(Request{Dir: repo, Texts: []string{"Parent check " + c.pane}, Worktree: new(bool), Pane: c.pane})
		if err != nil {
			t.Fatal(err)
		}
		if made[0].Parent != c.want {
			t.Errorf("pane %q: parent %q, want %q", c.pane, made[0].Parent, c.want)
		}
	}
	if strings.Join(asked, ",") != "%3,%99" {
		t.Errorf("only valid pane ids reach tmux: %q", asked)
	}
	// the parent follows a rename
	m.Renamed("cc-main", "cc-lead")
	if got := m.List(); got[len(got)-1].Parent != "cc-lead" {
		t.Errorf("after rename: %q", got[len(got)-1].Parent)
	}
}

func TestWaitDone(t *testing.T) {
	cases := []struct {
		states []string
		any    bool
		want   bool
	}{
		{[]string{Review, Ended}, false, true},
		{[]string{Review, Working}, false, false},
		{[]string{Review, Working}, true, true},
		{[]string{Waiting, Starting}, true, false},
		{[]string{Waiting}, false, false}, // waiting on its user is not done
		{nil, false, true},
	}
	for _, c := range cases {
		if got := WaitDone(c.states, c.any); got != c.want {
			t.Errorf("WaitDone(%v, %v) = %v", c.states, c.any, got)
		}
	}
}

func TestChangesWakesWaiters(t *testing.T) {
	m, _ := fakeManager(t)
	repo := newRepo(t)
	ch := m.Changes()
	select {
	case <-ch:
		t.Fatal("closed before any change")
	default:
	}
	if _, err := m.Create(Request{Dir: repo, Texts: []string{"wake up"}, Worktree: new(bool)}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	default:
		t.Fatal("a change did not close the channel")
	}
	if m.Changes() == ch {
		t.Fatal("no fresh channel after a change")
	}
}

func TestCreateAndPersist(t *testing.T) {
	repo := newRepo(t)
	m, started := fakeManager(t)
	sub := filepath.Join(repo, "sub")
	os.MkdirAll(sub, 0o755)
	made, err := m.Create(Request{Dir: sub, Texts: []string{"Fix login\nmore detail", "  ", "修复登录页"}, Model: "haiku"})
	if err != nil {
		t.Fatal(err)
	}
	if len(made) != 2 || len(*started) != 2 {
		t.Fatalf("made %d tasks, started %d", len(made), len(*started))
	}
	a := made[0]
	if a.Dir != repo || a.Title != "Fix login" || a.Worktree != "fix-login" || a.Branch != "worktree-fix-login" ||
		a.WorktreePath != filepath.Join(repo, ".claude", "worktrees", "fix-login") || a.Session != "cc-fix-login" || a.Model != "haiku" || a.State != Starting {
		t.Errorf("task: %+v", a)
	}
	if made[1].Worktree != "task-"+made[1].ID[:6] {
		t.Errorf("second name: %q", made[1].Worktree)
	}
	argv := (*started)[0]
	if argv[1] != repo || argv[2] != "/bin/sh" || argv[3] != "-c" || !strings.Contains(argv[4], "--worktree fix-login --model haiku") || strings.Contains(argv[4], "Fix login") {
		t.Errorf("argv: %q", argv)
	}
	st, err := os.Stat(m.textFile(a.ID))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("text file: %v %v", st, err)
	}
	// a second dispatch with the same title gets another name
	again, err := m.Create(Request{Dir: repo, Texts: []string{"Fix login"}})
	if err != nil || again[0].Worktree != "fix-login-2" {
		t.Errorf("again: %+v %v", again, err)
	}

	// reload: everything is still there
	re := Open(m.dir)
	if got := re.List(); len(got) != 3 || got[2].ID != a.ID || got[2].Text != "Fix login\nmore detail" || got[2].WorktreePath != a.WorktreePath {
		t.Errorf("after reload: %+v", got)
	}
}

func TestCreateRefusals(t *testing.T) {
	repo := newRepo(t)
	m, started := fakeManager(t)
	plain := t.TempDir()
	yes := true
	cases := []struct {
		req  Request
		want string
	}{
		{Request{Dir: repo, Texts: []string{" ", ""}}, "先写需求"},
		{Request{Dir: repo, Texts: make9()}, "最多"},
		{Request{Dir: repo, Texts: []string{"x y"}, Model: "opus; id"}, "模型"},
		{Request{Dir: "relative", Texts: []string{"x y"}}, "完整路径"},
		{Request{Dir: plain, Texts: []string{"x y"}, Worktree: &yes}, "不是"},
	}
	for _, c := range cases {
		if _, err := m.Create(c.req); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.req, err, c.want)
		}
	}
	m.Mem = func() (int64, int64, bool) { return 600 << 20, 4 << 30, true }
	if _, err := m.Create(Request{Dir: repo, Texts: []string{"x y"}}); err == nil || !strings.Contains(err.Error(), "内存紧张") {
		t.Errorf("memory: %v", err)
	}
	m.Mem = nil
	cfg := filepath.Join(t.TempDir(), ".claude.json")
	os.WriteFile(cfg, []byte(`{"projects":{}}`), 0o600)
	m.ConfigFile = cfg
	if _, err := m.Create(Request{Dir: repo, Texts: []string{"x y"}}); err == nil || !strings.Contains(err.Error(), "信任") {
		t.Errorf("trust: %v", err)
	}
	// without a worktree the trust dialog shows in the session: allowed
	no := false
	if _, err := m.Create(Request{Dir: plain, Texts: []string{"x y"}, Worktree: &no}); err != nil {
		t.Errorf("plain dir: %v", err)
	}
	if len(*started) != 1 {
		t.Errorf("started %d sessions", len(*started))
	}
}

func make9() []string {
	var l []string
	for i := 0; i < 9; i++ {
		l = append(l, "task text")
	}
	return l
}

func TestStateAndSync(t *testing.T) {
	m, _ := fakeManager(t)
	now := time.Now()
	add := func(id, sess string, created time.Time) {
		m.tasks = append(m.tasks, &Task{ID: id, Session: sess, Created: created.Unix(), State: Starting})
	}
	add("new", "cc-new", now)
	add("gone", "cc-gone", now.Add(-time.Minute))
	add("work", "cc-work", now.Add(-time.Minute))
	add("ask", "cc-ask", now.Add(-time.Minute))
	add("idle", "cc-idle", now.Add(-time.Minute))
	var pushed int
	m.OnChange = func([]Task) { pushed++ }
	sum := &tmux.Summary{Last: "做完了"}
	m.SyncAt([]tmux.Session{
		{Name: "cc-work", Status: "working"},
		{Name: "cc-ask", Status: "waiting"},
		{Name: "cc-idle", Status: "idle"},
	}, now)
	want := map[string]string{"new": Starting, "gone": Ended, "work": Working, "ask": Waiting, "idle": Starting}
	for _, x := range m.List() {
		if x.State != want[x.ID] {
			t.Errorf("%s: %s, want %s", x.ID, x.State, want[x.ID])
		}
	}
	if pushed != 1 {
		t.Errorf("pushed %d times", pushed)
	}
	if g := m.find("gone"); g.Ended == 0 || !strings.Contains(g.Last, "很快就结束") {
		t.Errorf("gone: %+v", g)
	}
	// a finished turn: to review, with the last words (only from its own transcript)
	m.SyncAt([]tmux.Session{{Name: "cc-work", Status: "idle", DoneAt: now.Unix(), Summary: sum, Exact: true}, {Name: "cc-idle", Status: "idle", Summary: sum}, {Name: "cc-new"}, {Name: "cc-ask", Status: "waiting"}}, now)
	if w := m.find("work"); w.State != Review || w.Last != "做完了" || !w.Active {
		t.Errorf("work: %+v", w)
	}
	if i := m.find("idle"); i.State != Starting || i.Last != "" {
		t.Errorf("a guessed summary counted: %+v", i)
	}
	// review survives a restart (no doneAt in a fresh monitor)
	re := Open(m.dir)
	re.SyncAt([]tmux.Session{{Name: "cc-work", Status: "idle"}}, now)
	if w := re.find("work"); w.State != Review {
		t.Errorf("after restart: %+v", w)
	}
	// session gone: history keeps the last words
	re.SyncAt(nil, now.Add(time.Minute))
	if w := re.find("work"); w.State != Ended || w.Last != "做完了" {
		t.Errorf("ended: %+v", w)
	}
	// a rename keeps the task on its session
	m.Renamed("cc-new", "renamed")
	if n := m.find("new"); n.Session != "renamed" {
		t.Errorf("rename: %+v", n)
	}
}

// worktreeTask makes the worktree Claude Code would make, locked by a Claude
// process that has exited, and a task recording it.
func worktreeTask(t *testing.T, m *Manager, repo, name string) *Task {
	t.Helper()
	wt := filepath.Join(repo, ".claude", "worktrees", name)
	run(t, repo, "git", "worktree", "add", "-q", "-b", "worktree-"+name, wt, "HEAD")
	run(t, repo, "git", "worktree", "lock", "--reason", "claude session "+name+" (pid 999999 start 1)", wt)
	tk := &Task{ID: name, Dir: repo, Session: "cc-" + name, Worktree: name, Branch: "worktree-" + name, WorktreePath: wt, Created: time.Now().Unix(), Title: name}
	m.tasks = append(m.tasks, tk)
	return tk
}

func TestFinishAndClean(t *testing.T) {
	repo := newRepo(t)
	m, _ := fakeManager(t)
	var killed []string
	m.Kill = func(n string) error { killed = append(killed, n); return nil }

	// clean worktree, nothing ahead: removed, branch deleted
	worktreeTask(t, m, repo, "clean")
	m.RefreshGit(true)
	if f := m.find("clean").Git; f == nil || !f.Exists || f.Branch != "worktree-clean" || f.Base != "main" || f.Dirty != 0 || f.Ahead != 0 || !f.Clean {
		t.Fatalf("facts: %+v", f)
	}
	got, notes, err := m.Finish("clean", true)
	if err != nil || len(notes) != 0 || !got.Removed || !got.BranchGone || got.State != Ended || len(killed) != 1 {
		t.Fatalf("clean: %+v %v %v killed=%v", got, notes, err, killed)
	}
	if _, err := os.Stat(got.WorktreePath); err == nil {
		t.Error("worktree still there")
	}
	if out, _ := git(repo, "branch", "--list", "worktree-clean"); strings.TrimSpace(out) != "" {
		t.Error("branch still there")
	}

	// uncommitted changes: refused before anything is closed
	d := worktreeTask(t, m, repo, "dirty")
	os.WriteFile(filepath.Join(d.WorktreePath, "new.txt"), []byte("x"), 0o644)
	m.RefreshGit(true)
	if f := m.find("dirty").Git; f.Dirty != 1 || f.Clean {
		t.Errorf("dirty facts: %+v", f)
	}
	if _, _, err := m.Finish("dirty", true); err == nil || !strings.Contains(err.Error(), "没提交") {
		t.Errorf("dirty: %v", err)
	}
	if m.find("dirty").Ended != 0 || len(killed) != 1 {
		t.Error("a refused clean closed the session")
	}

	// committed but not merged: refused; after a merge: cleaned
	a := worktreeTask(t, m, repo, "ahead")
	os.WriteFile(filepath.Join(a.WorktreePath, "b.txt"), []byte("b\n"), 0o644)
	run(t, a.WorktreePath, "git", "add", ".")
	run(t, a.WorktreePath, "git", "commit", "-qm", "work")
	m.RefreshGit(true)
	if f := m.find("ahead").Git; f.Ahead != 1 || f.Dirty != 0 || f.Clean {
		t.Errorf("ahead facts: %+v", f)
	}
	if _, _, err := m.Finish("ahead", true); err == nil || !strings.Contains(err.Error(), "没合并") {
		t.Errorf("ahead: %v", err)
	}
	// closing while keeping the worktree is always possible
	kept, _, err := m.Finish("ahead", false)
	if err != nil || kept.State != Ended || kept.Removed {
		t.Errorf("keep: %+v %v", kept, err)
	}
	if _, err := os.Stat(a.WorktreePath); err != nil {
		t.Error("kept worktree removed")
	}
	run(t, repo, "git", "merge", "-q", "--no-edit", "worktree-ahead")
	m.RefreshGit(true)
	if f := m.find("ahead").Git; !f.Clean {
		t.Errorf("merged facts: %+v", f)
	}
	done, notes, err := m.Finish("ahead", true) // from history
	if err != nil || len(notes) != 0 || !done.Removed || !done.BranchGone {
		t.Errorf("after merge: %+v %v %v", done, notes, err)
	}

	// deleting an ended task's record; a live one can't be
	if err := m.Delete("ahead"); err != nil || m.find("ahead") != nil {
		t.Errorf("delete: %v", err)
	}
	if err := m.Delete("dirty"); err == nil {
		t.Error("deleted a live task")
	}
}

func TestCleanRefusesAPathItDidNotRecord(t *testing.T) {
	repo := newRepo(t)
	m, _ := fakeManager(t)
	other := filepath.Join(repo, "precious")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, "keep.txt"), []byte("x"), 0o644)
	for _, tk := range []*Task{
		{ID: "a", Dir: repo, Worktree: "x", Branch: "worktree-x", WorktreePath: other},
		{ID: "b", Dir: repo, Worktree: "../precious", Branch: "worktree-x", WorktreePath: filepath.Join(repo, ".claude", "worktrees", "../precious")},
		{ID: "c", Dir: repo, Worktree: "x", Branch: "main", WorktreePath: filepath.Join(repo, ".claude", "worktrees", "x")},
	} {
		tk.Ended = 1
		m.tasks = append(m.tasks, tk)
		if _, _, err := m.Finish(tk.ID, true); err == nil || !strings.Contains(err.Error(), "路径不对") {
			t.Errorf("%s: %v", tk.ID, err)
		}
	}
	if _, err := os.Stat(filepath.Join(other, "keep.txt")); err != nil {
		t.Error("an unrecorded path was touched")
	}
	if out, _ := git(repo, "branch", "--list", "main"); strings.TrimSpace(out) == "" {
		t.Error("main deleted")
	}
}

func TestLockOfARunningClaudeIsKept(t *testing.T) {
	repo := newRepo(t)
	m, _ := fakeManager(t)
	tk := worktreeTask(t, m, repo, "busy")
	// a lock naming this very process (alive, right start time)
	stat, _ := os.ReadFile("/proc/self/stat")
	f := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	run(t, repo, "git", "worktree", "unlock", tk.WorktreePath)
	run(t, repo, "git", "worktree", "lock", "--reason", "claude session busy (pid "+strconv.Itoa(os.Getpid())+" start "+f[19]+")", tk.WorktreePath)
	tk.Ended = 1
	lockWait = 1
	defer func() { lockWait = 50 }()
	_, notes, err := m.Finish("busy", true)
	if err != nil || len(notes) != 1 || !strings.Contains(notes[0], "还在运行") {
		t.Errorf("notes %v err %v", notes, err)
	}
	if _, err := os.Stat(tk.WorktreePath); err != nil {
		t.Error("worktree of a running Claude removed")
	}
}

func TestWorktreeRemovedByClaudeOnExit(t *testing.T) {
	repo := newRepo(t)
	m, _ := fakeManager(t)
	tk := worktreeTask(t, m, repo, "gone")
	tk.Ended = 1
	// what Claude Code does on /exit when nothing changed
	run(t, repo, "git", "worktree", "unlock", tk.WorktreePath)
	run(t, repo, "git", "worktree", "remove", tk.WorktreePath)
	run(t, repo, "git", "branch", "-d", tk.Branch)
	m.RefreshGit(true)
	if g := m.find("gone"); !g.Removed || !g.BranchGone || g.Git.Exists {
		t.Errorf("%+v %+v", g, g.Git)
	}
}

func TestNoSyncBeforeTheFirstPoll(t *testing.T) {
	m, _ := fakeManager(t)
	m.tasks = []*Task{{ID: "a", Session: "cc-a", Created: time.Now().Add(-time.Hour).Unix(), Active: true, State: Review}}
	m.Sessions = func() []tmux.Session { return nil } // the monitor hasn't listed tmux yet
	m.syncLatest()
	if a := m.find("a"); a.Ended != 0 {
		t.Fatalf("ended before the monitor polled: %+v", a)
	}
	m.Sessions = func() []tmux.Session { return []tmux.Session{} } // polled: no sessions
	m.syncLatest()
	if a := m.find("a"); a.Ended == 0 {
		t.Fatal("not ended once its session is known to be gone")
	}
}
