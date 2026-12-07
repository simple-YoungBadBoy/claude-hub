package taskcli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"claudehub/internal/task"
)

// fakeHub answers the API the CLI uses, from a task list a test controls.
type fakeHub struct {
	mu      sync.Mutex
	tasks   []task.Task
	created map[string]any    // the last POST /api/tasks body
	sent    map[string]string // session → text
	asks    map[string]string
	waits   []string // query of each wait request
	onWait  func(n int)
	down    int // answer this many requests with 502 first
	srv     *httptest.Server
	caller  map[string]bool   // what /api/tasks/caller and replies say
	prompts map[string]any    // task id → open choice
	answers map[string]string // task id → key answered
	told    []string          // id:rev of each ack
}

func newHub(t *testing.T, tasks ...task.Task) *fakeHub {
	h := &fakeHub{tasks: tasks, sent: map[string]string{}, asks: map[string]string{}, caller: map[string]bool{}, prompts: map[string]any{}, answers: map[string]string{}}
	h.srv = httptest.NewServer(http.HandlerFunc(h.serve))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *fakeHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Hub") != "1" {
		http.Error(w, `{"error":"unauthorized"}`, 401)
		return
	}
	if h.down > 0 {
		h.down--
		http.Error(w, "bad gateway", 502)
		return
	}
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	fail := func(msg string) {
		w.WriteHeader(400)
		reply(map[string]string{"error": msg})
	}
	switch p := r.URL.Path; {
	case r.Method == "GET" && p == "/api/tasks":
		reply(map[string]any{"tasks": h.tasks})
	case r.Method == "GET" && p == "/api/tasks/wait":
		q := r.URL.Query()
		h.waits = append(h.waits, q.Encode())
		if h.onWait != nil {
			h.onWait(len(h.waits))
		}
		var list []task.Task
		var states []string
		for _, id := range strings.Split(q.Get("ids"), ",") {
			for _, t := range h.tasks {
				if t.ID == id {
					list = append(list, t)
					states = append(states, t.State)
				}
			}
		}
		reply(map[string]any{"done": task.WaitDone(states, q.Get("any") == "1"), "tasks": list, "asks": h.asks})
	case r.Method == "GET" && p == "/api/tasks/next":
		q := r.URL.Query()
		h.waits = append(h.waits, q.Encode())
		if h.onWait != nil {
			h.onWait(len(h.waits))
		}
		pending, live := []task.Task{}, 0
		for i := range h.tasks {
			t := &h.tasks[i]
			switch {
			case t.Pending():
				pending = append(pending, *t)
			case t.Live():
				live++
			}
		}
		reply(map[string]any{"done": len(pending) > 0 || live == 0, "tasks": pending, "asks": h.asks, "prompts": h.prompts, "live": live})
	case r.Method == "POST" && p == "/api/tasks/told":
		var b struct {
			Pane string
			Acks []task.Ack
		}
		json.NewDecoder(r.Body).Decode(&b)
		for _, a := range b.Acks {
			h.told = append(h.told, a.ID+":"+strconv.Itoa(a.Rev))
			for i := range h.tasks {
				if h.tasks[i].ID == a.ID && a.Rev > h.tasks[i].Told && a.Rev <= h.tasks[i].Rev {
					h.tasks[i].Told = a.Rev
				}
			}
		}
		reply(map[string]int{"told": len(b.Acks)})
	case r.Method == "GET" && p == "/api/tasks/caller":
		reply(h.caller)
	case r.Method == "POST" && strings.HasSuffix(p, "/answer"):
		var b struct{ Key, Pane string }
		json.NewDecoder(r.Body).Decode(&b)
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/api/tasks/"), "/answer")
		if h.prompts[id] == nil {
			fail("任务 " + id + " 的 worker 现在没有在等选择题（工作中）")
			return
		}
		h.answers[id] = b.Key
		reply(map[string]any{"label": "Yes", "caller": h.caller})
	case r.Method == "POST" && p == "/api/tasks":
		h.created = nil
		json.NewDecoder(r.Body).Decode(&h.created)
		texts := h.created["texts"].([]any)
		var made []task.Task
		for i, x := range texts {
			made = append(made, task.Task{ID: "new000000" + string(rune('a'+i)), Dir: h.created["dir"].(string), Title: task.Title(x.(string)), Session: "cc-w" + string(rune('a'+i)), Branch: "worktree-w", Parent: "cc-main", State: task.Starting})
		}
		reply(map[string]any{"tasks": made, "caller": h.caller})
	case r.Method == "POST" && strings.HasPrefix(p, "/api/sessions/") && strings.HasSuffix(p, "/send"):
		var b struct{ Text string }
		json.NewDecoder(r.Body).Decode(&b)
		h.sent[strings.TrimSuffix(strings.TrimPrefix(p, "/api/sessions/"), "/send")] = b.Text
		reply(map[string]bool{"ok": true})
	case r.Method == "POST" && strings.HasSuffix(p, "/finish"):
		var b struct{ Clean bool }
		json.NewDecoder(r.Body).Decode(&b)
		if strings.Contains(p, "unmerged") {
			fail("分支 worktree-x 还有 1 个提交没合并进 main，合并后再清理")
			return
		}
		notes := []string{}
		if b.Clean && strings.Contains(p, "locked") {
			notes = append(notes, "worktree 被锁定了（someone），保留了")
		}
		reply(map[string]any{"task": nil, "notes": notes, "clean": b.Clean})
	default:
		fail("no route " + r.Method + " " + p)
	}
}

func (h *fakeHub) set(id, state, last string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.tasks {
		if h.tasks[i].ID == id {
			h.tasks[i].State, h.tasks[i].Last = state, last
		}
	}
}

// run runs the CLI against h with a fake clock that advances by Hold on
// every wait request and by the duration on every sleep.
func run(t *testing.T, h *fakeHub, stdin string, args ...string) (code int, out, errOut string, c *CLI) {
	t.Helper()
	var o, e bytes.Buffer
	clock := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	c = &CLI{URL: "http://127.0.0.1:1", Token: "tok", Pane: "%5", Cwd: t.TempDir(), Exe: "/opt/hub/bin/claude-hub",
		In: strings.NewReader(stdin), Out: &o, Err: &e,
		Now:   func() time.Time { mu.Lock(); defer mu.Unlock(); return clock },
		Sleep: func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() },
		Hold:  25 * time.Second,
	}
	if h != nil {
		c.URL = h.srv.URL
		prev := h.onWait
		h.onWait = func(n int) {
			mu.Lock()
			clock = clock.Add(25 * time.Second) // the hub held the request
			mu.Unlock()
			if prev != nil {
				prev(n)
			}
		}
	}
	code = c.Run(args)
	return code, o.String(), e.String(), c
}

func TestProjectDir(t *testing.T) {
	for in, want := range map[string]string{
		"/r/app":                             "/r/app",
		"/r/app/src":                         "/r/app/src", // the hub finds the top level
		"/r/app/.claude/worktrees/fix-login": "/r/app",
		"/r/app/.claude/worktrees/fix-login/web/": "/r/app",
		"/r/app/.claude/worktreesx/a":             "/r/app/.claude/worktreesx/a",
	} {
		if got := ProjectDir(in); got != want {
			t.Errorf("ProjectDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFindPrefix(t *testing.T) {
	list := []task.Task{{ID: "abc1230000"}, {ID: "abd4560000"}, {ID: "abc"}}
	if got, err := find(list, "abd"); err != nil || got.ID != "abd4560000" {
		t.Errorf("unique prefix: %v %v", got.ID, err)
	}
	if got, err := find(list, "abc"); err != nil || got.ID != "abc" {
		t.Errorf("an exact id wins over a prefix: %v %v", got.ID, err)
	}
	if _, err := find(list, "ab"); err == nil || !strings.Contains(err.Error(), "好几个") {
		t.Errorf("ambiguous: %v", err)
	}
	if _, err := find(list, "zz"); err == nil || !strings.Contains(err.Error(), "没有任务 zz") {
		t.Errorf("unknown: %v", err)
	}
}

func TestNewArguments(t *testing.T) {
	h := newHub(t)
	repo := t.TempDir()
	wt := filepath.Join(repo, ".claude", "worktrees", "lead")
	os.MkdirAll(wt, 0o755)
	brief := filepath.Join(t.TempDir(), "brief.md")
	os.WriteFile(brief, []byte("从文件来的需求\n第二行"), 0o600)
	hostile := "it's $(touch /tmp/x) `id` \"q\" \\ $HOME\n第二行"
	var o bytes.Buffer
	c := &CLI{URL: h.srv.URL, Token: "tok", Pane: "%5", Cwd: wt, Exe: "/opt/hub/bin/claude-hub", In: strings.NewReader(hostile), Out: &o, Err: &o}
	// flags after positional arguments, -- before a text that looks like a flag
	code := c.Run([]string{"new", "第一个需求", "--model", "haiku", "--file", brief, "-", "--no-worktree", "--", "--不是选项"})
	if code != 0 {
		t.Fatalf("exit %d: %s", code, o.String())
	}
	got := h.created
	texts := got["texts"].([]any)
	if len(texts) != 4 || texts[0] != "从文件来的需求\n第二行" || texts[1] != "第一个需求" || texts[2] != hostile || texts[3] != "--不是选项" {
		t.Errorf("texts: %q", texts)
	}
	if got["dir"] != repo || got["model"] != "haiku" || got["worktree"] != false || got["pane"] != "%5" {
		t.Errorf("request: %v", got)
	}
	s := o.String()
	for _, want := range []string{"派出了 4 个任务", "new000000a  会话 cc-wa  分支 worktree-w  从文件来的需求", "new000000b  会话 cc-wb  分支 worktree-w  第一个需求", "cc-main 名下", "run_in_background",
		"/opt/hub/bin/claude-hub task wait new000000a new000000b new000000c new000000d"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}

	// outside tmux: no pane; a malformed one is not sent either
	for _, pane := range []string{"", "cc-main"} {
		o.Reset()
		c := &CLI{URL: h.srv.URL, Token: "tok", Pane: pane, Cwd: repo, Out: &o, Err: &o}
		if code := c.Run([]string{"new", "--dir", "sub", "x y"}); code != 0 {
			t.Fatalf("exit %d: %s", code, o.String())
		}
		if _, ok := h.created["pane"]; ok || h.created["dir"] != filepath.Join(repo, "sub") || h.created["worktree"] != nil {
			t.Errorf("pane %q: request %v", pane, h.created)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	h := newHub(t)
	for _, args := range [][]string{
		{"new"}, {"new", "   "}, {"new", "--bogus", "x"}, {"new", "-", "--file", "-"},
		{"show"}, {"wait"}, {"send", "abc"}, {"finish"}, {"list", "extra"}, {"nope"}, {},
		{"next", "abc"}, {"answer", "abc"}, {"answer", "abc", "x"}, {"answer", "abc", "10"},
	} {
		code, out, errOut, _ := run(t, h, "", args...)
		if code != exitUsage || errOut == "" || out != "" {
			t.Errorf("%q: exit %d, out %q, err %q", args, code, out, errOut)
		}
	}
	for _, sub := range []string{"", "new", "list", "show", "wait", "next", "send", "answer", "finish"} {
		args := []string{"--help"}
		if sub != "" {
			args = []string{sub, "--help"}
		}
		code, out, _, _ := run(t, nil, "", args...)
		if code != 0 || !strings.Contains(out, "/opt/hub/bin/claude-hub task") {
			t.Errorf("%s --help: exit %d\n%s", sub, code, out)
		}
	}
}

func TestOnlyThisMachine(t *testing.T) {
	var e bytes.Buffer
	c := &CLI{URL: "http://100.64.1.2:7788", Token: "tok", Out: &e, Err: &e}
	if code := c.Run([]string{"list"}); code != exitErr || !strings.Contains(e.String(), "只连本机") {
		t.Fatalf("exit %d: %s", code, e.String())
	}
}

func TestListAndShow(t *testing.T) {
	h := newHub(t,
		task.Task{ID: "aaa1110000", Dir: "/r/app", Title: "Fix login", Text: "Fix login\n细节", Session: "fix-login", Parent: "cc-main", Branch: "worktree-fix-login", WorktreePath: "/r/app/.claude/worktrees/fix-login", State: task.Review, Last: "改好了，提交了 1 个", Git: &task.Facts{Exists: true, Base: "main", Dirty: 0, Ahead: 1}},
		task.Task{ID: "bbb2220000", Dir: "/r/other", Title: "Old one", Session: "x", State: task.Ended, Ended: 1},
	)
	code, out, _, _ := run(t, h, "", "list")
	if code != 0 || !strings.Contains(out, "aaa1110000  待验收  worktree-fix-login  改了 0 个文件 · 领先 1 个提交  app  Fix login") || strings.Contains(out, "Old one") {
		t.Errorf("list:\n%s", out)
	}
	_, out, _, _ = run(t, h, "", "list", "--all", "--dir", "/r/other")
	if !strings.Contains(out, "bbb2220000  已结束  Old one") || strings.Contains(out, "Fix login") {
		t.Errorf("list --all --dir:\n%s", out)
	}
	_, out, _, _ = run(t, h, "", "list", "--json")
	var l []task.Task
	if json.Unmarshal([]byte(out), &l) != nil || len(l) != 1 {
		t.Errorf("list --json: %s", out)
	}
	code, out, _, _ = run(t, h, "", "show", "aaa")
	for _, want := range []string{"aaa1110000 · 待验收 · Fix login", "由 cc-main 派出", "/r/app/.claude/worktrees/fix-login", "分支 worktree-fix-login（主分支 main）", "细节", "改好了，提交了 1 个"} {
		if code != 0 || !strings.Contains(out, want) {
			t.Errorf("show lacks %q:\n%s", want, out)
		}
	}
}

func waitHub(t *testing.T) *fakeHub {
	return newHub(t,
		task.Task{ID: "aaa0000001", Title: "A", Session: "wa", State: task.Working},
		task.Task{ID: "bbb0000002", Title: "B", Session: "wb", State: task.Starting},
	)
}

func TestWaitAll(t *testing.T) {
	h := waitHub(t)
	h.onWait = func(n int) {
		switch n {
		case 2:
			h.tasks[0].State, h.tasks[0].Last = task.Review, "A 做完了"
		case 4:
			h.tasks[1].State, h.tasks[1].Last = task.Ended, "B 退出了"
		}
	}
	code, out, _, _ := run(t, h, "", "wait", "aaa", "bbb")
	if code != 0 || len(h.waits) != 4 {
		t.Fatalf("exit %d after %d polls:\n%s", code, len(h.waits), out)
	}
	for _, want := range []string{"2 个任务都做完了", "A 做完了", "B 退出了", "aaa0000001 · 待验收 · A"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if q := h.waits[0]; !strings.Contains(q, "ids=aaa0000001%2Cbbb0000002") || !strings.Contains(q, "pane=%255") || !strings.Contains(q, "hold=25") || strings.Contains(q, "any") {
		t.Errorf("wait query %s", q)
	}
}

func TestWaitAny(t *testing.T) {
	h := waitHub(t)
	h.onWait = func(n int) {
		if n == 3 {
			h.tasks[1].State, h.tasks[1].Last = task.Review, "B 好了"
		}
	}
	code, out, _, _ := run(t, h, "", "wait", "--any", "aaa", "bbb")
	if code != 0 || len(h.waits) != 3 || !strings.Contains(out, "2 个任务里有 1 个做完了") || !strings.Contains(out, "B 好了") {
		t.Fatalf("exit %d, %d polls:\n%s", code, len(h.waits), out)
	}
}

// A worker that waits on its user is not done; the timeout says so.
func TestWaitTimeoutWithAQuestion(t *testing.T) {
	h := waitHub(t)
	h.tasks[0].State = task.Waiting
	h.asks["aaa0000001"] = "Do you want to proceed?"
	h.tasks[1].State = task.Review
	code, out, _, _ := run(t, h, "", "wait", "--timeout", "2m", "aaa", "bbb")
	if code != exitTimeout {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	// 2m at 25s a poll: 5 polls (the last one shorter), never past the deadline
	if len(h.waits) != 5 || !strings.Contains(h.waits[4], "hold=20") {
		t.Errorf("polls: %v", h.waits)
	}
	for _, want := range []string{"等了 2m0s，还没做完", "1 个做完了，0 个还在做，1 个在等用户回答问题", "在等用户回答：Do you want to proceed?"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
}

// The hub restarting in the middle: the wait retries and carries on.
func TestWaitSurvivesAHubRestart(t *testing.T) {
	h := waitHub(t)
	h.onWait = func(n int) {
		if n == 1 {
			h.down = 3 // the next three requests fail
		}
		if n == 2 {
			h.tasks[0].State, h.tasks[1].State = task.Review, task.Review
		}
	}
	code, out, errOut, _ := run(t, h, "", "wait", "aaa", "bbb")
	if code != 0 || len(h.waits) != 2 || !strings.Contains(out, "都做完了") || !strings.Contains(errOut, "重试") {
		t.Fatalf("exit %d, %d polls\nout %s\nerr %s", code, len(h.waits), out, errOut)
	}
	if strings.Count(errOut, "继续重试") != 1 {
		t.Errorf("one warning, not one per retry:\n%s", errOut)
	}
}

func TestWaitNeverReachesTheHub(t *testing.T) {
	code, _, errOut, _ := run(t, nil, "", "wait", "--timeout", "10s", "aaa")
	if code != exitTimeout || !strings.Contains(errOut, "一直连不上") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestSend(t *testing.T) {
	h := newHub(t,
		task.Task{ID: "aaa0000001", Session: "wa", State: task.Review},
		task.Task{ID: "bbb0000002", Session: "wb", State: task.Waiting},
		task.Task{ID: "ccc0000003", Session: "wc", State: task.Ended},
	)
	code, out, _, _ := run(t, h, "", "send", "aaa", "再加个测试", "吧")
	if code != 0 || h.sent["wa"] != "再加个测试 吧" || !strings.Contains(out, "task wait aaa0000001") {
		t.Fatalf("exit %d, sent %q:\n%s", code, h.sent, out)
	}
	code, _, _, _ = run(t, h, "多行\n'内容'", "send", "aaa", "-")
	if code != 0 || h.sent["wa"] != "多行\n'内容'" {
		t.Fatalf("stdin: %d %q", code, h.sent["wa"])
	}
	code, _, errOut, _ := run(t, h, "", "send", "bbb", "hi")
	if code != exitErr || !strings.Contains(errOut, "等用户回答") || h.sent["wb"] != "" {
		t.Fatalf("waiting worker: %d %s", code, errOut)
	}
	code, _, errOut, _ = run(t, h, "", "send", "ccc", "hi")
	if code != exitErr || !strings.Contains(errOut, "已经结束") {
		t.Fatalf("ended: %d %s", code, errOut)
	}
}

func TestFinish(t *testing.T) {
	h := newHub(t,
		task.Task{ID: "merged0001", Session: "wa", WorktreePath: "/r/.claude/worktrees/a", State: task.Review},
		task.Task{ID: "unmerged02", Session: "wb", WorktreePath: "/r/.claude/worktrees/b", State: task.Review},
		task.Task{ID: "locked0003", Session: "wc", WorktreePath: "/r/.claude/worktrees/c", State: task.Review},
	)
	if code, out, _, _ := run(t, h, "", "finish", "merged"); code != 0 || !strings.Contains(out, "worktree 和分支已删除") {
		t.Errorf("merged: %d %s", code, out)
	}
	if code, _, errOut, _ := run(t, h, "", "finish", "unmerged"); code != exitErr || !strings.Contains(errOut, "没合并") {
		t.Errorf("unmerged: %d %s", code, errOut)
	}
	if code, out, _, _ := run(t, h, "", "finish", "locked"); code != 0 || !strings.Contains(out, "git 没有删掉全部") || !strings.Contains(out, "被锁定") {
		t.Errorf("locked: %d %s", code, out)
	}
	if code, out, _, _ := run(t, h, "", "finish", "--keep", "locked"); code != 0 || !strings.Contains(out, "worktree 和分支留着") {
		t.Errorf("keep: %d %s", code, out)
	}
}

// The inbox of a main conversation: one task done, one asking; printed,
// then acknowledged, so a second next doesn't report them again.
func TestNext(t *testing.T) {
	h := newHub(t,
		task.Task{ID: "aaa0000001", Title: "A", Session: "wa", Parent: "cc-lead", Branch: "worktree-a", WorktreePath: "/r/.claude/worktrees/a", State: task.Working, Git: &task.Facts{Exists: true, Ahead: 1}},
		task.Task{ID: "bbb0000002", Title: "B", Session: "wb", Parent: "cc-lead", State: task.Working},
		task.Task{ID: "ccc0000003", Title: "C", Session: "wc", Parent: "cc-lead", State: task.Working},
	)
	h.prompts["bbb0000002"] = map[string]any{"question": "Do you want to proceed?", "options": []map[string]string{{"key": "1", "label": "Yes"}, {"key": "2", "label": "No"}}}
	h.asks["bbb0000002"] = "Do you want to proceed?"
	h.onWait = func(n int) {
		if n == 2 {
			h.tasks[0].State, h.tasks[0].Rev, h.tasks[0].Last = task.Review, 1, "A 做完了"
			h.tasks[1].State, h.tasks[1].Rev = task.Waiting, 1
		}
	}
	code, out, _, _ := run(t, h, "", "next")
	if code != 0 || len(h.waits) != 2 {
		t.Fatalf("exit %d after %d polls:\n%s", code, len(h.waits), out)
	}
	for _, want := range []string{"2 个任务有结果了", "aaa0000001 · 做完了 · A", "分支 worktree-a · 改了 0 个文件 · 领先 1 个提交", "worktree /r/.claude/worktrees/a", "A 做完了",
		"bbb0000002 · 在问问题 · B", "问题：Do you want to proceed?", "1. Yes", "2. No", "/opt/hub/bin/claude-hub task answer bbb0000002 编号",
		"还有 1 个任务没出结果", "run_in_background 运行 /opt/hub/bin/claude-hub task next"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(h.waits[0], "pane=%255") || strings.Join(h.told, ",") != "aaa0000001:1,bbb0000002:1" {
		t.Errorf("query %s, told %v", h.waits[0], h.told)
	}
	// the second next does not report them again: it waits for C
	h.waits, h.onWait = nil, func(n int) {
		if n == 3 {
			h.tasks[2].State, h.tasks[2].Rev = task.Ended, 1
		}
	}
	code, out, _, _ = run(t, h, "", "next")
	if code != 0 || len(h.waits) != 3 || strings.Contains(out, "aaa0000001") || !strings.Contains(out, "ccc0000003 · 已结束 · C") {
		t.Fatalf("second next: exit %d, %d polls:\n%s", code, len(h.waits), out)
	}
	// B still asks (told): live, so this one would wait; answered and done, nothing is left
	h.tasks[1].State, h.tasks[1].Rev = task.Review, 2
	code, out, _, _ = run(t, h, "", "next")
	if code != 0 || !strings.Contains(out, "bbb0000002 · 做完了") || !strings.Contains(out, "没有别的任务在做了") {
		t.Fatalf("third: %d\n%s", code, out)
	}
	// nothing live: exits at once, says so
	h.waits = nil
	code, out, _, _ = run(t, h, "", "next")
	if code != 0 || len(h.waits) != 1 || !strings.Contains(out, "没有在做的任务") {
		t.Fatalf("nothing live: %d, %d polls\n%s", code, len(h.waits), out)
	}
}

func TestNextNeedsAPaneAndTimesOut(t *testing.T) {
	h := newHub(t, task.Task{ID: "aaa0000001", Session: "wa", Parent: "cc-lead", State: task.Working})
	var o, e bytes.Buffer
	c := &CLI{URL: h.srv.URL, Token: "tok", Out: &o, Err: &e}
	if code := c.Run([]string{"next"}); code != exitUsage || !strings.Contains(e.String(), "task wait ID") {
		t.Fatalf("outside tmux: %d %s", code, e.String())
	}
	code, out, _, _ := run(t, h, "", "next", "--timeout", "1m")
	if code != exitTimeout || !strings.Contains(out, "还没有任务出结果") || len(h.told) != 0 {
		t.Fatalf("timeout: %d\n%s", code, out)
	}
	// the hub restarting in the middle
	h.waits = nil
	h.onWait = func(n int) {
		if n == 1 {
			h.down = 2
			h.tasks[0].State, h.tasks[0].Rev = task.Review, 1
		}
	}
	code, out, errOut, _ := run(t, h, "", "next")
	if code != 0 || !strings.Contains(out, "做完了") || !strings.Contains(errOut, "重试") || strings.Join(h.told, ",") != "aaa0000001:1" {
		t.Fatalf("restart: %d\nout %s\nerr %s\ntold %v", code, out, errOut, h.told)
	}
}

func TestAnswer(t *testing.T) {
	h := newHub(t,
		task.Task{ID: "aaa0000001", Session: "wa", State: task.Waiting},
		task.Task{ID: "bbb0000002", Session: "wb", State: task.Working},
	)
	h.prompts["aaa0000001"] = map[string]any{"question": "?"}
	code, out, _, _ := run(t, h, "", "answer", "aaa", "1")
	if code != 0 || h.answers["aaa0000001"] != "1" || !strings.Contains(out, "选了 1（Yes）") || !strings.Contains(out, "task wait aaa0000001") {
		t.Fatalf("answer: %d %v\n%s", code, h.answers, out)
	}
	code, _, errOut, _ := run(t, h, "", "answer", "bbb", "1")
	if code != exitErr || !strings.Contains(errOut, "没有在等选择题") {
		t.Fatalf("not asking: %d %s", code, errOut)
	}
	// a main conversation is told the next step instead
	h.caller["lead"] = true
	_, out, _, _ = run(t, h, "", "answer", "aaa", "2")
	if !strings.Contains(out, "task next") || strings.Contains(out, "task wait") {
		t.Fatalf("lead: %s", out)
	}
}

// After new / send, a main conversation is told to start task next, or that
// one is already waiting; others get task wait as before.
func TestLeadNextStep(t *testing.T) {
	h := newHub(t, task.Task{ID: "aaa0000001", Session: "wa", State: task.Review})
	h.caller["lead"] = true
	_, out, _, _ := run(t, h, "", "new", "做个东西")
	if !strings.Contains(out, "run_in_background 运行下面这条命令") || !strings.Contains(out, "/opt/hub/bin/claude-hub task next") || strings.Contains(out, "task wait") {
		t.Errorf("lead, no waiter:\n%s", out)
	}
	h.caller["waiting"] = true
	_, out, _, _ = run(t, h, "", "new", "做个东西")
	if !strings.Contains(out, "后台已经有一个 task next 在等") || strings.Contains(out, "task wait") {
		t.Errorf("lead, waiter attached:\n%s", out)
	}
	_, out, _, _ = run(t, h, "", "send", "aaa", "再改改")
	if !strings.Contains(out, "已发给任务 aaa0000001") || !strings.Contains(out, "后台已经有一个 task next 在等") {
		t.Errorf("send, lead:\n%s", out)
	}
	h.caller = map[string]bool{}
	_, out, _, _ = run(t, h, "", "send", "aaa", "再改改")
	if !strings.Contains(out, "task wait aaa0000001") {
		t.Errorf("send, not a lead:\n%s", out)
	}
}
