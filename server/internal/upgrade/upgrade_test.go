package upgrade

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// Every test works on throwaway repositories: a bare "origin", a seed
// checkout that pushes to it, and the clone the manager acts on (its path
// has a space and a quote).

func gitEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com",
		"GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com",
	} {
		t.Setenv(k, v)
	}
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type repos struct {
	root, origin, seed, clone string
}

// fakeInstall writes ../marker, or fails with 3 when ../fail exists.
const fakeInstall = `#!/bin/sh
echo "installing from $(pwd)"
if [ -e ../fail ]; then echo "boom: build failed"; exit 3; fi
echo done > ../marker
`

func setup(t *testing.T) repos {
	t.Helper()
	gitEnv(t)
	root := t.TempDir()
	r := repos{root: root, origin: filepath.Join(root, "origin.git"), seed: filepath.Join(root, "seed"), clone: filepath.Join(root, "my repo's clone")}
	run(t, root, "init", "-q", "--bare", "-b", "main", r.origin)
	run(t, root, "init", "-q", "-b", "main", r.seed)
	os.MkdirAll(filepath.Join(r.seed, "deploy"), 0o755)
	os.WriteFile(filepath.Join(r.seed, "deploy", "install.sh"), []byte(fakeInstall), 0o755)
	os.WriteFile(filepath.Join(r.seed, "README"), []byte("hi\n"), 0o644)
	run(t, r.seed, "add", ".")
	run(t, r.seed, "commit", "-qm", "first")
	run(t, r.seed, "remote", "add", "origin", r.origin)
	run(t, r.seed, "push", "-q", "origin", "main")
	run(t, root, "clone", "-q", r.origin, r.clone)
	return r
}

// land commits a change on origin (through the seed checkout).
func (r repos) land(t *testing.T, subject string) string {
	t.Helper()
	f := filepath.Join(r.seed, "log.txt")
	b, _ := os.ReadFile(f)
	os.WriteFile(f, append(b, subject+"\n"...), 0o644)
	run(t, r.seed, "add", ".")
	run(t, r.seed, "commit", "-qm", subject)
	run(t, r.seed, "push", "-q", "--tags", "origin", "main")
	return run(t, r.seed, "rev-parse", "HEAD")
}

func head(t *testing.T, dir string) string { return run(t, dir, "rev-parse", "HEAD") }

type fakeRunner struct {
	mu       sync.Mutex
	jobs     [][]string
	usable   error
	startErr error
}

func (f *fakeRunner) Usable() error { return f.usable }
func (f *fakeRunner) Start(job []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobs = append(f.jobs, job)
	return f.startErr
}

type clock struct{ t time.Time }

func (c *clock) Now() time.Time             { return c.t }
func (c *clock) add(d time.Duration)        { c.t = c.t.Add(d) }
func plenty() (avail, total int64, ok bool) { return 6 << 30, 8 << 30, true }

func newMgr(t *testing.T, r repos, data, commit string, fr *fakeRunner, c *clock) *Manager {
	t.Helper()
	m := New(Config{Repo: r.clone, DataDir: data, Version: "v-" + short(commit), Commit: commit, Runner: fr,
		Mem: plenty, Now: c.Now, Redact: "secret-token", WatchEvery: -1})
	m.Init()
	return m
}

func TestFacts(t *testing.T) {
	r := setup(t)
	first := head(t, r.clone)
	c := &clock{time.Unix(1_000_000, 0)}
	m := newMgr(t, r, t.TempDir(), first, &fakeRunner{}, c)
	st := m.Status()
	if !st.Enabled || st.Behind != 0 || st.Ahead != 0 || st.Dirty || st.New || st.Can || st.Refusal != "已是最新，没有要升级的" || st.Undeployed {
		t.Fatalf("fresh clone: %+v", st)
	}
	if st.Branch != "main" || st.Upstream != "origin/main" || st.Running != short(first) {
		t.Fatalf("branch/upstream/running: %+v", st)
	}

	r.land(t, "fix: one")
	run(t, r.seed, "tag", "v0.0.1")
	run(t, r.seed, "tag", "-a", "-m", "release", "v0.0.2")
	r.land(t, "feat: two")
	run(t, r.seed, "push", "-q", "--tags", "origin", "main")
	if st := m.Status(); st.Behind != 0 {
		t.Fatal("knew of new commits before fetching")
	}
	st, fetched, err := m.Check()
	if err != nil || !fetched {
		t.Fatalf("check: %v %v", fetched, err)
	}
	if st.Behind != 2 || st.Ahead != 0 || len(st.Commits) != 2 || st.Commits[0].Subject != "feat: two" || st.Commits[1].Subject != "fix: one" {
		t.Fatalf("behind: %+v", st)
	}
	if st.Tag != "v0.0.2" && st.Tag != "v0.0.1" {
		t.Fatalf("tag among them: %q", st.Tag)
	}
	if !st.New || !st.Can || st.Refusal != "" || st.CheckedAt != c.t.UnixMilli() {
		t.Fatalf("can upgrade: %+v", st)
	}

	// dirty: a tracked file changed (an untracked one doesn't count)
	os.WriteFile(filepath.Join(r.clone, "stray.txt"), []byte("x"), 0o644)
	m.refresh()
	if m.Status().Dirty {
		t.Fatal("untracked file counted as a change")
	}
	os.WriteFile(filepath.Join(r.clone, "README"), []byte("changed\n"), 0o644)
	m.refresh()
	if st := m.Status(); !st.Dirty || st.Can {
		t.Fatalf("dirty: %+v", st)
	}
	run(t, r.clone, "checkout", "--", "README")

	// HEAD differs from what runs: someone pulled but didn't deploy
	run(t, r.clone, "merge", "-q", "--ff-only", "origin/main")
	m.refresh()
	if st := m.Status(); !st.Undeployed || st.Behind != 0 || !st.New || !st.Can {
		t.Fatalf("pulled, not deployed: %+v", st)
	}

	// more than 20 commits behind: 20 subjects, the count says the rest
	for i := 0; i < 23; i++ {
		r.land(t, "c"+string(rune('a'+i)))
	}
	c.add(2 * time.Minute)
	st, _, _ = m.Check()
	if st.Behind != 23 || len(st.Commits) != maxCommits {
		t.Fatalf("capped subjects: behind %d, %d subjects", st.Behind, len(st.Commits))
	}
}

func TestResolveRunningCommit(t *testing.T) {
	r := setup(t)
	first := head(t, r.clone)
	run(t, r.clone, "tag", "v1.2.3")
	for _, c := range []struct{ commit, version, want string }{
		{first, "whatever", first},
		{first[:9], "dev", first},
		{"", "v1.2.3-4-g" + first[:7], first},
		{"", "v1.2.3-4-g" + first[:7] + "-dirty", first},
		{"", "v1.2.3", first},
		{"", "dev", ""},
		{"", "--output=/tmp/x", ""},
	} {
		if got := resolveCommit(r.clone, c.commit, c.version); got != c.want {
			t.Errorf("resolve(%q, %q) = %q, want %q", c.commit, c.version, got, c.want)
		}
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name string
		prep func(t *testing.T, r repos) (commit string, fr *fakeRunner, mem func() (int64, int64, bool))
		want string
	}{
		{"no upstream", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			r.land(t, "new")
			run(t, r.clone, "fetch", "-q")
			run(t, r.clone, "branch", "--unset-upstream")
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "没有上游"},
		{"detached", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			run(t, r.clone, "checkout", "-q", "--detach")
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "不在任何分支上"},
		{"dirty", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			r.land(t, "new")
			run(t, r.clone, "fetch", "-q")
			os.WriteFile(filepath.Join(r.clone, "README"), []byte("local edit\n"), 0o644)
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "没提交的改动"},
		{"ahead", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			os.WriteFile(filepath.Join(r.clone, "mine"), []byte("x"), 0o644)
			run(t, r.clone, "add", ".")
			run(t, r.clone, "commit", "-qm", "local")
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "比上游多 1 个提交"},
		{"diverged", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			r.land(t, "theirs")
			run(t, r.clone, "fetch", "-q")
			os.WriteFile(filepath.Join(r.clone, "mine"), []byte("x"), 0o644)
			run(t, r.clone, "add", ".")
			run(t, r.clone, "commit", "-qm", "local")
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "分叉"},
		{"nothing new", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			return head(t, r.clone), &fakeRunner{}, plenty
		}, "已是最新"},
		{"memory tight", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			r.land(t, "new")
			run(t, r.clone, "fetch", "-q")
			return head(t, r.clone), &fakeRunner{}, func() (int64, int64, bool) { return 1500 << 20, 4 << 30, true }
		}, "内存紧张"},
		{"no systemd", func(t *testing.T, r repos) (string, *fakeRunner, func() (int64, int64, bool)) {
			r.land(t, "new")
			run(t, r.clone, "fetch", "-q")
			return head(t, r.clone), &fakeRunner{usable: errors.New("找不到 systemd-run")}, plenty
		}, "手动执行"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := setup(t)
			commit, fr, mem := c.prep(t, r)
			var published []string
			m := New(Config{Repo: r.clone, DataDir: t.TempDir(), Version: "v", Commit: commit, Runner: fr, Mem: mem, WatchEvery: -1,
				OnChange: func(st Status) { published = append(published, st.Refusal) }})
			m.Init()
			defer func() {
				// pages are never told "already upgrading" while a refusal is decided
				for _, p := range published {
					if strings.Contains(p, "已经在升级") {
						t.Errorf("published %q", p)
					}
				}
			}()
			if st := m.Status(); st.Can || !strings.Contains(st.Refusal, c.want) {
				t.Fatalf("status refusal %q, want %q", st.Refusal, c.want)
			}
			_, err := m.Upgrade()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("upgrade: %v, want %q", err, c.want)
			}
			if len(fr.jobs) != 0 {
				t.Fatalf("a job started: %v", fr.jobs)
			}
			if c.name == "no systemd" {
				st := m.Status()
				q := `'` + strings.ReplaceAll(r.clone, `'`, `'\''`) + `'`
				if !reflect.DeepEqual(st.Manual, []string{"git -C " + q + " pull --ff-only", q + "/deploy/install.sh"}) {
					t.Fatalf("manual commands: %q", st.Manual)
				}
			}
		})
	}

	t.Run("not found", func(t *testing.T) {
		fr := &fakeRunner{}
		_, reason := FindRepo(filepath.Join(t.TempDir(), "bin", "claude-hub"))
		m := New(Config{Reason: reason, DataDir: t.TempDir(), Runner: fr})
		m.Init()
		st := m.Status()
		if st.Enabled || st.Can || !strings.Contains(st.Refusal, "不是从 git 仓库部署的") {
			t.Fatalf("%+v", st)
		}
		if _, err := m.Upgrade(); err == nil || !strings.Contains(err.Error(), "不是从 git 仓库部署的") {
			t.Fatalf("upgrade: %v", err)
		}
		if _, _, err := m.Check(); err == nil {
			t.Fatal("check without a checkout")
		}
		if len(fr.jobs) != 0 {
			t.Fatal("job started")
		}
	})

	t.Run("already running", func(t *testing.T) {
		r := setup(t)
		r.land(t, "new")
		run(t, r.clone, "fetch", "-q")
		fr := &fakeRunner{}
		m := New(Config{Repo: r.clone, DataDir: t.TempDir(), Version: "v", Commit: head(t, r.clone), Runner: fr, Mem: plenty, WatchEvery: -1})
		m.Init()
		if _, err := m.Upgrade(); err != nil {
			t.Fatal(err)
		}
		if _, err := m.Upgrade(); err == nil || !strings.Contains(err.Error(), "已经在升级") {
			t.Fatalf("second: %v", err)
		}
		if st := m.Status(); st.Can || st.Job == nil || st.Job.State != "running" {
			t.Fatalf("%+v", st)
		}
		if len(fr.jobs) != 1 {
			t.Fatalf("jobs: %d", len(fr.jobs))
		}
	})
}

func TestFindRepo(t *testing.T) {
	r := setup(t)
	exe := filepath.Join(r.clone, "bin", "claude-hub")
	if repo, why := FindRepo(exe); repo != r.clone || why != "" {
		t.Fatalf("%q %q", repo, why)
	}
	os.Remove(filepath.Join(r.clone, "deploy", "install.sh"))
	if repo, why := FindRepo(exe); repo != "" || !strings.Contains(why, "deploy/install.sh") {
		t.Fatalf("without install.sh: %q %q", repo, why)
	}
	if repo, _ := FindRepo(filepath.Join(r.clone, "claude-hub")); repo != "" {
		t.Fatal("not in bin/")
	}
}

func TestScheduleAndRateLimit(t *testing.T) {
	r := setup(t)
	c := &clock{time.Unix(5_000_000, 0)}
	m := newMgr(t, r, t.TempDir(), head(t, r.clone), &fakeRunner{}, c)
	if m.Tick() || m.Status().CheckedAt != 0 {
		t.Fatal("checked at start")
	}
	c.add(FirstAuto - time.Second)
	if m.Tick() {
		t.Fatal("checked before FirstAuto")
	}
	r.land(t, "landed")
	c.add(time.Second)
	if !m.Tick() || m.Status().Behind != 1 {
		t.Fatalf("automatic check: %+v", m.Status())
	}
	if m.Tick() {
		t.Fatal("checked twice in a row")
	}
	// on request: at most once a minute (the checkout is still re-read)
	c.add(30 * time.Second)
	r.land(t, "second")
	if _, fetched, _ := m.Check(); fetched {
		t.Fatal("fetched within a minute of the last check")
	}
	if m.Status().Behind != 1 {
		t.Fatal("went online anyway")
	}
	c.add(31 * time.Second)
	st, fetched, _ := m.Check()
	if !fetched || st.Behind != 2 || st.CheckedAt != c.t.UnixMilli() {
		t.Fatalf("second check: %v %+v", fetched, st)
	}
	// the next automatic one is a day after the last check
	c.add(Daily - time.Minute)
	if m.Tick() {
		t.Fatal("automatic check before a day passed")
	}
	c.add(time.Minute)
	if !m.Tick() {
		t.Fatal("daily check")
	}
}

func TestJobArgv(t *testing.T) {
	repo := "/srv/my repo's \"hub\""
	sha := strings.Repeat("a", 40)
	job := JobArgv(repo, sha, "/d/upgrade.log", "/d/upgrade.exit")
	want := []string{"/bin/sh", "-c", jobScript, "claude-hub-upgrade", repo, sha, "/d/upgrade.log", "/d/upgrade.exit"}
	if !reflect.DeepEqual(job, want) {
		t.Fatalf("job argv:\n%q\nwant\n%q", job, want)
	}
	sd := Systemd{Env: []string{"PATH=/usr/bin:/bin", "LANG=C.UTF-8"}}.Argv(job)
	wantSD := append([]string{"systemd-run", "--user", "--quiet", "--collect", "--unit=claude-hub-upgrade", "--description=Claude Hub upgrade",
		"-p", "Nice=10", "-p", "CPUWeight=20", "-p", "MemoryMax=1400M", "-p", "MemorySwapMax=512M", "-p", "OOMPolicy=continue",
		"--setenv=PATH=/usr/bin:/bin", "--setenv=LANG=C.UTF-8", "--"}, want...)
	if !reflect.DeepEqual(sd, wantSD) {
		t.Fatalf("systemd argv:\n%q\nwant\n%q", sd, wantSD)
	}
	if strings.Contains(jobScript, repo) || strings.Contains(jobScript, sha) {
		t.Fatal("arguments inside the script text")
	}
}

// runJob runs the job the way a runner would, and waits for it.
func runJob(t *testing.T, job []string) {
	t.Helper()
	cmd := exec.Command(job[0], job[1:]...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("job: %v %s", err, out)
	}
}

func TestUpgradeJobAndOutcome(t *testing.T) {
	start := func(t *testing.T) (repos, string, string, *fakeRunner, *clock, string) {
		r := setup(t)
		old := head(t, r.clone)
		target := r.land(t, "feat: new thing")
		run(t, r.clone, "fetch", "-q")
		data := t.TempDir()
		fr := &fakeRunner{}
		c := &clock{time.Unix(9_000_000, 0)}
		m := newMgr(t, r, data, old, fr, c)
		st, err := m.Upgrade()
		if err != nil {
			t.Fatal(err)
		}
		if st.Job == nil || st.Job.State != "running" || st.Job.To != target || st.Job.From != old || st.Job.Commits != 1 {
			t.Fatalf("record: %+v", st.Job)
		}
		want := JobArgv(r.clone, target, filepath.Join(data, "upgrade.log"), filepath.Join(data, "upgrade.exit"))
		if len(fr.jobs) != 1 || !reflect.DeepEqual(fr.jobs[0], want) {
			t.Fatalf("runner got %q", fr.jobs)
		}
		// the old hub sees it running, with the log so far
		os.WriteFile(filepath.Join(data, "upgrade.log"), []byte("building…\n"), 0o600)
		if m.poll() {
			t.Fatal("ended before the exit status")
		}
		if st := m.Status(); st.Job.Log != "building…" || st.Can || !strings.Contains(st.Refusal, "已经在升级") {
			t.Fatalf("while running: %+v", st)
		}
		return r, old, target, fr, c, data
	}

	t.Run("success", func(t *testing.T) {
		r, _, target, fr, c, data := start(t)
		runJob(t, fr.jobs[0]) // the real script, through the path with a space and a quote
		if head(t, r.clone) != target {
			t.Fatal("not fast-forwarded")
		}
		if b, _ := os.ReadFile(filepath.Join(r.root, "marker")); string(b) != "done\n" {
			t.Fatal("install.sh didn't run")
		}
		// the hub that comes up afterwards is the build of the target
		next := newMgr(t, r, data, target, &fakeRunner{}, c)
		if !next.poll() {
			t.Fatal("not settled")
		}
		st := next.Status()
		if st.Job == nil || st.Job.State != "ok" || st.Job.Message != "已升级到 v-"+short(target) || st.Job.Log != "" || *st.Job.Exit != 0 {
			t.Fatalf("outcome: %+v", st.Job)
		}
		if st.Can || st.New || st.Refusal != "已是最新，没有要升级的" {
			t.Fatalf("after: %+v", st)
		}
		// reported once: after it is dismissed, no hub shows it again
		if next.Dismiss().Job != nil {
			t.Fatal("still shown after dismiss")
		}
		if again := newMgr(t, r, data, target, &fakeRunner{}, c); again.Status().Job != nil {
			t.Fatal("shown again by a later hub")
		}
	})

	t.Run("failed build", func(t *testing.T) {
		r, old, target, fr, c, data := start(t)
		os.WriteFile(filepath.Join(r.root, "fail"), nil, 0o644)
		runJob(t, fr.jobs[0])
		// the build failed: the old hub was never restarted and notices it
		same := newMgr(t, r, data, old, &fakeRunner{}, c)
		same.poll()
		st := same.Status()
		j := st.Job
		if j == nil || j.State != "failed" || *j.Exit != 3 || !strings.Contains(j.Message, "退出码 3") ||
			!strings.Contains(j.Message, "源码已经是新的提交 "+short(target)) || !strings.Contains(j.Message, "运行的还是原来的程序") {
			t.Fatalf("outcome: %+v", j)
		}
		if !strings.Contains(j.Log, "boom: build failed") || !strings.Contains(j.Log, "退出码 3") {
			t.Fatalf("log: %q", j.Log)
		}
		// the source is new, the binary old: upgrading again just redeploys
		if !st.Undeployed || !st.Can {
			t.Fatalf("redeploy offered: %+v", st)
		}
	})

	t.Run("version did not change", func(t *testing.T) {
		r, old, _, fr, c, data := start(t)
		runJob(t, fr.jobs[0])
		next := newMgr(t, r, data, old, &fakeRunner{}, c) // came back as the old build
		next.poll()
		j := next.Status().Job
		if j == nil || j.State != "failed" || *j.Exit != 0 || !strings.Contains(j.Message, "运行的版本没有变") {
			t.Fatalf("outcome: %+v", j)
		}
	})

	t.Run("start fails", func(t *testing.T) {
		r := setup(t)
		r.land(t, "x")
		run(t, r.clone, "fetch", "-q")
		fr := &fakeRunner{startErr: errors.New("Unit claude-hub-upgrade.service already exists")}
		m := newMgr(t, r, t.TempDir(), head(t, r.clone), fr, &clock{time.Unix(1, 0)})
		if _, err := m.Upgrade(); err == nil || !strings.Contains(err.Error(), "没能启动升级") {
			t.Fatalf("%v", err)
		}
		if st := m.Status(); st.Job == nil || st.Job.State != "failed" || !st.Can {
			t.Fatalf("%+v", st)
		}
	})
}

func TestJobTimeout(t *testing.T) {
	r := setup(t)
	old := head(t, r.clone)
	r.land(t, "x")
	run(t, r.clone, "fetch", "-q")
	data := t.TempDir()
	c := &clock{time.Unix(9_000_000, 0)}
	m := newMgr(t, r, data, old, &fakeRunner{}, c)
	if _, err := m.Upgrade(); err != nil {
		t.Fatal(err)
	}
	c.add(JobTimeout - time.Minute)
	if m.poll() {
		t.Fatal("gave up early")
	}
	c.add(2 * time.Minute)
	if !m.poll() {
		t.Fatal("still waiting")
	}
	if j := m.Status().Job; j.State != "failed" || j.Exit != nil || !strings.Contains(j.Message, "没有结束") || !strings.Contains(j.Message, "源码没有变") {
		t.Fatalf("%+v", j)
	}
}

func TestLogTail(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		b.WriteString("line with token secret-token and \x1b[31mcolour\x1b[0m\n")
	}
	b.WriteString("progress 10%\rprogress 100%\n")
	b.WriteString("最后一行\n")
	path := filepath.Join(t.TempDir(), "upgrade.log")
	os.WriteFile(path, []byte(b.String()), 0o600)
	tail := readTail(path, "secret-token")
	lines := strings.Split(tail, "\n")
	if len(tail) > tailBytes || len(lines) > tailLines {
		t.Fatalf("not capped: %d bytes, %d lines", len(tail), len(lines))
	}
	if strings.Contains(tail, "secret-token") || strings.Contains(tail, "\x1b") || strings.Contains(tail, "\r") {
		t.Fatalf("leaks: %q", tail[:200])
	}
	if lines[len(lines)-1] != "最后一行" || lines[len(lines)-2] != "progress 100%" {
		t.Fatalf("end: %q", lines[len(lines)-3:])
	}
	if readTail(filepath.Join(t.TempDir(), "none"), "") != "" {
		t.Fatal("missing log")
	}
}

func TestJobPath(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// what build.sh records: the user's shell PATH, here with nvm first
	rec := "/home/u/.nvm/versions/node/v22/bin:/usr/bin:relative/dir:/opt/with%percent::/usr/local/bin\n"
	if err := os.WriteFile(filepath.Join(repo, "bin", "build-path"), []byte(rec), 0o644); err != nil {
		t.Fatal(err)
	}
	got := JobPath(repo, "/srv/hub/bin:/usr/bin")
	want := "/home/u/.nvm/versions/node/v22/bin:/usr/bin:/usr/local/bin:/srv/hub/bin:/bin:/usr/local/go/bin"
	if got != want {
		t.Errorf("JobPath = %q\nwant      %q", got, want)
	}
	// no record (an older build), or a mangled one: the hub's own and the usual places
	if got := JobPath(t.TempDir(), "/a:/b"); got != "/a:/b:/usr/local/bin:/usr/bin:/bin:/usr/local/go/bin" {
		t.Errorf("without a record: %q", got)
	}
	os.WriteFile(filepath.Join(repo, "bin", "build-path"), []byte("/x\n/y; rm -rf /\n"), 0o644)
	if got := JobPath(repo, ""); strings.Contains(got, "rm -rf") || strings.Contains(got, "\n") {
		t.Errorf("a multi-line record leaked into PATH: %q", got)
	}
}
