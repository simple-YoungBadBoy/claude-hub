package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claudehub/internal/hub"
	"claudehub/internal/limits"
	"claudehub/internal/task"
	"claudehub/internal/tmux"
	"claudehub/internal/upgrade"
	"claudehub/internal/workspace"
)

func TestCheckOrigin(t *testing.T) {
	cases := []struct {
		name, remote, host, origin, fwd string
		ok                              bool
	}{
		{"same host", "100.64.0.2:5000", "100.82.0.1:7788", "http://100.82.0.1:7788", "", true},
		{"mac app forwarder", "100.64.0.2:5000", "127.0.0.1:17788", "http://127.0.0.1:17788", "", true},
		{"no origin (curl)", "100.64.0.2:5000", "100.82.0.1:7788", "", "", true},
		{"other site", "100.64.0.2:5000", "100.82.0.1:7788", "https://evil.example", "", false},
		{"tailscale serve", "127.0.0.1:5000", "127.0.0.1:7788", "https://hub.tail.ts.net", "hub.tail.ts.net", true},
		{"forwarded header from a remote peer is ignored", "100.64.0.2:5000", "100.82.0.1:7788", "https://evil.example", "evil.example", false},
		{"serve but origin differs", "127.0.0.1:5000", "127.0.0.1:7788", "https://evil.example", "hub.tail.ts.net", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/ws/events", nil)
		r.RemoteAddr, r.Host = c.remote, c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.fwd != "" {
			r.Header.Set("X-Forwarded-Host", c.fwd)
		}
		if got := checkOrigin(r); got != c.ok {
			t.Errorf("%s: got %v, want %v", c.name, got, c.ok)
		}
	}
}

func TestUploadExt(t *testing.T) {
	for in, want := range map[string]string{
		"a.PNG":               ".png",
		"photo.jpeg":          ".jpeg",
		"noext":               "",
		"a.p ng x":            "", // a space would split the pasted path in two
		"a.$(rm)":             "",
		"a.verylongextension": "",
		"report.tar.gz":       ".gz",
	} {
		if got := uploadExt(in); got != want {
			t.Errorf("uploadExt(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPruneUploads(t *testing.T) {
	root := t.TempDir()
	live := filepath.Join(root, "live")
	gone := filepath.Join(root, "gone")
	for _, d := range []string{live, gone} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	write := func(p string, mod time.Time) {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Chtimes(p, mod, mod)
	}
	write(filepath.Join(live, "old.png"), old)
	write(filepath.Join(live, "new.png"), time.Now())
	write(filepath.Join(gone, "old.png"), old)

	pruneUploads(root, 14*24*time.Hour)

	if _, err := os.Stat(filepath.Join(live, "old.png")); !os.IsNotExist(err) {
		t.Error("old upload kept")
	}
	if _, err := os.Stat(filepath.Join(live, "new.png")); err != nil {
		t.Error("recent upload deleted:", err)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Error("emptied folder kept")
	}
}

func TestStreamAuth(t *testing.T) {
	s := &server{token: "secret-token"}
	called := false
	h := s.stream(func(w http.ResponseWriter, r *http.Request) error {
		called = true
		w.Write([]byte("bytes"))
		return nil
	})
	for _, c := range []struct {
		name, cookie, bearer string
		ok                   bool
	}{
		{"no token", "", "", false},
		{"wrong cookie", "nope", "", false},
		{"cookie", "secret-token", "", true},
		{"bearer", "", "secret-token", true},
	} {
		called = false
		r := httptest.NewRequest("GET", "/api/sessions/x/raw?path=a.png", nil)
		if c.cookie != "" {
			r.AddCookie(&http.Cookie{Name: cookieName, Value: c.cookie})
		}
		if c.bearer != "" {
			r.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		w := httptest.NewRecorder()
		h(w, r)
		if called != c.ok {
			t.Errorf("%s: handler called = %v", c.name, called)
		}
		if !c.ok && w.Code != http.StatusUnauthorized {
			t.Errorf("%s: status %d", c.name, w.Code)
		}
	}
	// errors are answered as JSON, a path outside the folder as 403
	h = s.stream(func(w http.ResponseWriter, r *http.Request) error { return workspace.ErrOutside })
	r := httptest.NewRequest("GET", "/api/sessions/x/raw?path=../x", nil)
	r.Header.Set("Authorization", "Bearer secret-token")
	w := httptest.NewRecorder()
	h(w, r)
	if w.Code != http.StatusForbidden || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("outside: %d %v", w.Code, w.Header())
	}
}

func TestWaitText(t *testing.T) {
	got := waitText([]string{task.Working, task.Starting, task.Waiting, task.Review})
	if got != "等任务：1 个等你确认，2 个在做，1 个做完了" {
		t.Fatalf("%q", got)
	}
}

// One long poll of `task wait`: held until the task finishes its turn.
func TestWaitTasksLongPoll(t *testing.T) {
	m := task.Open(t.TempDir())
	m.Command = "claude"
	m.Start = func(name, dir string, argv []string) (string, error) { return "cc-" + name, nil }
	m.PaneSession = func(string) string { return "" }
	no := false
	made, err := m.Create(task.Request{Dir: t.TempDir(), Texts: []string{"do a thing"}, Worktree: &no})
	if err != nil {
		t.Fatal(err)
	}
	id, sess := made[0].ID, made[0].Session
	s := &server{tasks: m, mon: tmux.NewMonitor()}
	ask := func(q string) map[string]any {
		v, err := s.waitTasks(httptest.NewRequest("GET", "/api/tasks/wait?"+q, nil))
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	if r := ask("ids=" + id + "&hold=0"); r["done"] != false {
		t.Fatalf("done at once: %v", r)
	}
	if r := ask("ids=" + id + ",gone&any=1&hold=0"); r["done"] != true {
		t.Fatalf("a deleted task counts as ended: %v", r)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		m.Sync([]tmux.Session{{Name: sess, Claude: true, Status: "working"}})
		time.Sleep(50 * time.Millisecond)
		m.Sync([]tmux.Session{{Name: sess, Claude: true, Status: "idle"}})
	}()
	start := time.Now()
	r := ask("ids=" + id + "&hold=10&pane=%257")
	if r["done"] != true || time.Since(start) > 3*time.Second {
		t.Fatalf("not answered when the task finished: %v after %v", r, time.Since(start))
	}
	if l := r["tasks"].([]task.Task); len(l) != 1 || l[0].State != task.Review {
		t.Fatalf("tasks %+v", l)
	}
	if s.mon.Waiters("%7") != 0 {
		t.Fatal("a wait that is over still counts as attached")
	}
}

func TestStatusLineLocalOnly(t *testing.T) {
	s := &server{token: "tok", hub: hub.New(), limits: limits.New(), pushQ: make(chan func(), 4)}
	events, cancel := s.hub.Subscribe()
	defer cancel()
	h := s.api(s.statusLine)
	reset := time.Now().Unix() + 3600
	post := func(remote string, hdr map[string]string, pct int) int {
		r := httptest.NewRequest("POST", "/api/statusline", strings.NewReader(fmt.Sprintf(`{"fiveHour":{"pct":%d,"resetsAt":%d}}`, pct, reset)))
		r.RemoteAddr = remote
		r.Header.Set("Authorization", "Bearer tok")
		r.Header.Set("X-Hub", "1")
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w.Code
	}
	for _, c := range []struct {
		name   string
		remote string
		hdr    map[string]string
	}{
		{"tailnet", "100.64.1.2:5555", nil},
		{"tailscale serve", "127.0.0.1:5555", map[string]string{"X-Forwarded-For": "100.64.1.2"}},
		{"forwarded host", "127.0.0.1:5555", map[string]string{"X-Forwarded-Host": "hub.example.ts.net"}},
	} {
		if code := post(c.remote, c.hdr, 50); code != http.StatusBadRequest {
			t.Errorf("%s: %d", c.name, code)
		}
	}
	if s.limits.Get().FiveHour != nil {
		t.Fatal("a refused report was taken")
	}
	if code := post("127.0.0.1:5555", nil, 50); code != http.StatusOK {
		t.Fatalf("local: %d", code)
	}
	if code := post("[::1]:5555", nil, 50); code != http.StatusOK {
		t.Fatalf("local v6: %d", code)
	}
	if w := s.limits.Get().FiveHour; w == nil || w.Pct != 50 || w.ResetsAt != reset {
		t.Fatalf("state %+v", w)
	}
	// one "limits" event for the change, none for the repeat
	n := 0
	for len(events) > 0 {
		if strings.Contains(string(<-events), `"type":"limits"`) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d limits events", n)
	}
	// crossing 80% queues one notification
	post("127.0.0.1:5555", nil, 85)
	post("127.0.0.1:5555", nil, 86)
	if len(s.pushQ) != 1 {
		t.Fatalf("%d notifications queued", len(s.pushQ))
	}
}

// A preview is another port of the same host: same-site, so the browser
// sends it (and its page's requests) the hub's cookie. The hub must still
// refuse anything that page tries.
func TestPreviewOriginCannotUseHub(t *testing.T) {
	for _, c := range []struct{ name, remote, host, origin, fwd string }{
		{"tailscale address", "100.64.0.2:5000", "100.82.0.1:7788", "http://100.82.0.1:5173", ""},
		{"loopback (dev, e2e)", "127.0.0.1:5000", "127.0.0.1:7788", "http://127.0.0.1:41234", ""},
		{"through tailscale serve", "127.0.0.1:5000", "127.0.0.1:7788", "http://100.82.0.1:5173", "hub.tail.ts.net"},
	} {
		r := httptest.NewRequest("GET", "/ws/events", nil)
		r.RemoteAddr, r.Host = c.remote, c.host
		r.Header.Set("Origin", c.origin)
		if c.fwd != "" {
			r.Header.Set("X-Forwarded-Host", c.fwd)
		}
		if checkOrigin(r) {
			t.Errorf("%s: websocket from a preview origin accepted", c.name)
		}
	}

	s := &server{token: "secret-token", mon: tmux.NewMonitor()}
	mux := http.NewServeMux()
	s.routes(mux)
	h := hubHeaders(logRequests(mux))
	// a write with the cookie the browser attaches, but without X-Hub (a
	// cross-origin page can't add it without a preflight)
	r := httptest.NewRequest("POST", "/api/sessions/x/seen", strings.NewReader("{}"))
	r.Host = "100.82.0.1:7788"
	r.Header.Set("Origin", "http://100.82.0.1:5173")
	r.Header.Set("Content-Type", "text/plain")
	r.AddCookie(&http.Cookie{Name: cookieName, Value: "secret-token"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Errorf("write without X-Hub from a preview: %d", w.Code)
	}
	// and the preflight that X-Hub would need is never granted
	r = httptest.NewRequest("OPTIONS", "/api/sessions/x/seen", nil)
	r.Header.Set("Origin", "http://100.82.0.1:5173")
	r.Header.Set("Access-Control-Request-Method", "POST")
	r.Header.Set("Access-Control-Request-Headers", "x-hub")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	for k := range w.Header() {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("preflight answered with %s", k)
		}
	}
	if w.Code < 400 {
		t.Errorf("preflight: %d", w.Code)
	}
}

func TestHubResponsesSameOriginOnly(t *testing.T) {
	s := &server{token: "secret-token", mon: tmux.NewMonitor()}
	mux := http.NewServeMux()
	s.routes(mux)
	h := hubHeaders(logRequests(mux))
	for _, path := range []string{"/", "/index.html", "/api/version", "/api/state", "/api/sessions/x/raw?path=a.png"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if got := w.Header().Get("Cross-Origin-Resource-Policy"); got != "same-origin" {
			t.Errorf("%s (%d): CORP %q", path, w.Code, got)
		}
		// a preview's page (same-site) can't frame the logged-in hub
		if w.Header().Get("X-Frame-Options") != "SAMEORIGIN" || w.Header().Get("Content-Security-Policy") != "frame-ancestors 'self'" {
			t.Errorf("%s: framing allowed: %v", path, w.Header())
		}
	}
}

func TestAuthedShadowCookie(t *testing.T) {
	s := &server{token: "secret-token"}
	r := httptest.NewRequest("GET", "/api/state", nil)
	r.Header.Set("Cookie", cookieName+"=junk; "+cookieName+"=secret-token")
	if !s.authed(r) {
		t.Error("a cookie of the same name set by another page locks the user out")
	}
	r.Header.Set("Cookie", cookieName+"=junk")
	if s.authed(r) {
		t.Error("junk accepted")
	}
	r.Header.Set("Authorization", "Bearer nope")
	r.Header.Set("Cookie", cookieName+"=secret-token")
	if s.authed(r) {
		t.Error("a wrong bearer is not rescued by the cookie")
	}
}

func TestPreviewHost(t *testing.T) {
	for _, c := range []struct {
		addrs []string
		want  string
	}{
		{[]string{"100.82.0.1:7788", "127.0.0.1:7788"}, "100.82.0.1"},
		{[]string{"127.0.0.1:7788", "100.82.0.1:7788"}, "100.82.0.1"},
		{[]string{"127.0.0.1:20000"}, "127.0.0.1"},
		{[]string{"0.0.0.0:7788"}, "127.0.0.1"},
		{[]string{"[::]:7788"}, "127.0.0.1"},
		{[]string{"8.8.8.8:7788"}, "127.0.0.1"},
		{[]string{"192.168.1.5:7788"}, "127.0.0.1"},
		{[]string{"[fd7a:115c:a1e0::5]:7788"}, "fd7a:115c:a1e0::5"},
	} {
		if got := previewHost(c.addrs); got != c.want {
			t.Errorf("%v: %s, want %s", c.addrs, got, c.want)
		}
	}
	m := newPreviews([]string{"100.82.0.1:7788", "127.0.0.1:7799"})
	if !m.Reserved(7788) || !m.Reserved(7799) || m.Reserved(5173) {
		t.Error("the hub's own ports are reserved")
	}
}

type recordRunner struct{ jobs [][]string }

func (r *recordRunner) Usable() error            { return nil }
func (r *recordRunner) Start(job []string) error { r.jobs = append(r.jobs, job); return nil }

// The upgrade routes do one fixed thing: whatever a request carries (query,
// body, headers) never changes the job that runs.
func TestUpgradeRouteIgnoresRequest(t *testing.T) {
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		t.Setenv(k, v)
	}
	root := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	origin, seed, clone := filepath.Join(root, "origin.git"), filepath.Join(root, "seed"), filepath.Join(root, "a clone's dir")
	git(root, "init", "-q", "--bare", "-b", "main", origin)
	git(root, "init", "-q", "-b", "main", seed)
	os.MkdirAll(filepath.Join(seed, "deploy"), 0o755)
	os.WriteFile(filepath.Join(seed, "deploy", "install.sh"), []byte("#!/bin/sh\n"), 0o755)
	git(seed, "add", ".")
	git(seed, "commit", "-qm", "one")
	git(seed, "push", "-q", origin, "main")
	git(root, "clone", "-q", origin, clone)
	old := git(clone, "rev-parse", "HEAD")
	git(seed, "commit", "-q", "--allow-empty", "-m", "two")
	git(seed, "push", "-q", origin, "main")
	git(clone, "fetch", "-q")
	target := git(clone, "rev-parse", "origin/main")

	data := t.TempDir()
	rr := &recordRunner{}
	s := &server{token: "secret-token", hub: hub.New(), mon: tmux.NewMonitor()}
	s.upgrade = upgrade.New(upgrade.Config{Repo: clone, DataDir: data, Version: "v", Commit: old, Runner: rr, WatchEvery: -1})
	s.upgrade.Init()
	mux := http.NewServeMux()
	s.routes(mux)
	call := func(method, target string, body string, hdr map[string]string) int {
		r := httptest.NewRequest(method, target, strings.NewReader(body))
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	auth := map[string]string{"Authorization": "Bearer secret-token", "X-Hub": "1", "Content-Type": "application/json"}
	hostile := `{"repo":"/etc","branch":"evil","ref":"HEAD~1","url":"https://evil.example/x.git","cmd":"touch /tmp/pwned","target":"` + old + `"}`
	q := "?repo=%2Fetc&branch=evil&ref=HEAD~1&cmd=id&url=https://evil.example"

	if c := call("POST", "/api/upgrade"+q, hostile, map[string]string{"Authorization": "Bearer secret-token"}); c != http.StatusForbidden {
		t.Fatalf("without X-Hub: %d", c)
	}
	if c := call("POST", "/api/upgrade", "{}", map[string]string{"X-Hub": "1"}); c != http.StatusUnauthorized {
		t.Fatalf("without token: %d", c)
	}
	if c := call("POST", "/api/upgrade/check"+q, hostile, auth); c != http.StatusOK {
		t.Fatalf("check: %d", c)
	}
	if len(rr.jobs) != 0 {
		t.Fatal("a refused request started the job")
	}
	if c := call("POST", "/api/upgrade"+q, hostile, auth); c != http.StatusOK {
		t.Fatalf("upgrade: %d", c)
	}
	want := upgrade.JobArgv(clone, target, filepath.Join(data, "upgrade.log"), filepath.Join(data, "upgrade.exit"))
	if len(rr.jobs) != 1 || strings.Join(rr.jobs[0], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("job:\n%q\nwant\n%q", rr.jobs, want)
	}
	// a second one while it runs is refused
	if c := call("POST", "/api/upgrade", "", auth); c != http.StatusBadRequest || len(rr.jobs) != 1 {
		t.Fatalf("second upgrade: %d, %d jobs", c, len(rr.jobs))
	}
}

// `task next`: results of the pane's session's tasks, each once (after
// told), at once when any are there or nothing is left to wait for.
func TestNextTasks(t *testing.T) {
	m := task.Open(t.TempDir())
	m.Command = "claude"
	m.Start = func(name, dir string, argv []string) (string, error) { return "cc-" + name, nil }
	m.PaneSession = func(p string) string { return map[string]string{"%7": "cc-lead", "%8": "cc-other"}[p] }
	no := false
	made, err := m.Create(task.Request{Dir: t.TempDir(), Texts: []string{"task a", "task b"}, Worktree: &no, Pane: "%7"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := made[0], made[1]
	s := &server{tasks: m, mon: tmux.NewMonitor()}
	next := func(q string) map[string]any {
		t.Helper()
		v, err := s.nextTasks(httptest.NewRequest("GET", "/api/tasks/next?"+q, nil))
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]any)
	}
	told := func(pane string, acks ...task.Ack) int {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"pane": pane, "acks": acks})
		v, err := s.toldTasks(httptest.NewRequest("POST", "/api/tasks/told", bytes.NewReader(body)))
		if err != nil {
			t.Fatal(err)
		}
		return v.(map[string]int)["told"]
	}
	ids := func(r map[string]any) string {
		var out []string
		for _, x := range r["tasks"].([]task.Task) {
			out = append(out, x.ID)
		}
		return strings.Join(out, ",")
	}
	for _, q := range []string{"hold=0", "pane=x&hold=0", "pane=%259&hold=0"} {
		if _, err := s.nextTasks(httptest.NewRequest("GET", "/api/tasks/next?"+q, nil)); err == nil {
			t.Errorf("%s: no error", q)
		}
	}
	if r := next("pane=%257&hold=0"); r["done"] != false || r["live"] != 2 || ids(r) != "" {
		t.Fatalf("nothing yet: %v", r)
	}
	if s.mon.Waiters("%7") != 1 {
		t.Fatal("a held wait that will be asked again counts as attached")
	}
	sync := func(st map[string]string) {
		var l []tmux.Session
		for n, x := range st {
			l = append(l, tmux.Session{Name: n, Claude: true, Status: x})
		}
		m.Sync(l)
	}
	// another session's next sees nothing of these
	if r := next("pane=%258&hold=0"); r["done"] != true || ids(r) != "" || r["live"] != 0 {
		t.Fatalf("other session: %v", r)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		sync(map[string]string{a.Session: "working", b.Session: "working"})
		time.Sleep(50 * time.Millisecond)
		sync(map[string]string{a.Session: "idle", b.Session: "working"})
	}()
	start := time.Now()
	r := next("pane=%257&hold=10")
	if r["done"] != true || ids(r) != a.ID || r["live"] != 1 || time.Since(start) > 3*time.Second {
		t.Fatalf("a's result: %v", r)
	}
	if s.mon.Waiters("%7") != 0 {
		t.Fatal("the client exits with a result: no waiter attached any more")
	}
	// not told yet: reported again
	if r := next("pane=%257&hold=0"); ids(r) != a.ID {
		t.Fatalf("again before told: %v", r)
	}
	if told("%8", task.Ack{ID: a.ID, Rev: 1}) != 0 {
		t.Fatal("another session acknowledged it")
	}
	if told("%7", task.Ack{ID: a.ID, Rev: 1}) != 1 {
		t.Fatal("not told")
	}
	if r := next("pane=%257&hold=0"); r["done"] != false || ids(r) != "" || r["live"] != 1 {
		t.Fatalf("after told: %v", r)
	}
	m.SyncAt([]tmux.Session{{Name: a.Session, Claude: true, Status: "idle"}}, time.Now().Add(time.Minute)) // b's session is gone
	r = next("pane=%257&hold=0")
	if l := r["tasks"].([]task.Task); len(l) != 1 || l[0].ID != b.ID || l[0].State != task.Ended || r["live"] != 0 {
		t.Fatalf("b ended: %v", r)
	}
	told("%7", task.Ack{ID: b.ID, Rev: 1})
	if r := next("pane=%257&hold=30"); r["done"] != true || ids(r) != "" || r["live"] != 0 {
		t.Fatalf("nothing to wait for answers at once: %v", r)
	}
}

func TestNextText(t *testing.T) {
	all := []task.Task{
		{Parent: "p", State: task.Working}, {Parent: "p", State: task.Starting}, {Parent: "p", State: task.Review, Rev: 1},
		{Parent: "p", State: task.Review, Rev: 1, Told: 1}, {Parent: "q", State: task.Working}, {Parent: "p", State: task.Waiting, Rev: 1, Told: 1},
	}
	if got := nextText(all, "p"); got != "等任务：2 个任务在做，1 个在等回答，1 个待验收" {
		t.Fatalf("%q", got)
	}
	if got := tmux.LeadText(nextText(all[2:3], "p")); got != "1 个任务待验收" {
		t.Fatalf("%q", got)
	}
}

func TestAnswerTaskRefusals(t *testing.T) {
	m := task.Open(t.TempDir())
	m.Command = "claude"
	m.Start = func(name, dir string, argv []string) (string, error) { return "cc-" + name, nil }
	m.Kill = func(string) error { return nil }
	m.PaneSession = func(string) string { return "" }
	no := false
	made, err := m.Create(task.Request{Dir: t.TempDir(), Texts: []string{"one", "two"}, Worktree: &no})
	if err != nil {
		t.Fatal(err)
	}
	m.Finish(made[1].ID, false)
	s := &server{tasks: m, mon: tmux.NewMonitor()}
	answer := func(id string) error {
		r := httptest.NewRequest("POST", "/api/tasks/"+id+"/answer", strings.NewReader(`{"key":"1"}`))
		r.SetPathValue("id", id)
		_, err := s.answerTask(r)
		return err
	}
	for id, want := range map[string]string{"nope": "没有这个任务", made[0].ID: "没有在等选择题", made[1].ID: "已经结束"} {
		if err := answer(id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", id, err, want)
		}
	}
}

func TestLeadFlagsWritesThePrompt(t *testing.T) {
	s := &server{dataDir: t.TempDir(), exe: "/opt/hub/bin/claude-hub"}
	os.WriteFile(s.path("lead-prompt.md"), []byte("old"), 0o600)
	flags, err := s.leadFlags()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(s.path("lead-prompt.md"))
	if !strings.Contains(string(b), "/opt/hub/bin/claude-hub task next") || !strings.Contains(flags, s.path("lead-prompt.md")) || !strings.Contains(flags, "--allowedTools") {
		t.Fatalf("prompt %q\nflags %s", b, flags)
	}
}
