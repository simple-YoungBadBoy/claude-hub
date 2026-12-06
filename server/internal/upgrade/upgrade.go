// Package upgrade checks whether the git checkout the hub was deployed from
// is behind its upstream and, on request, fast-forwards it and runs the
// checkout's own deploy/install.sh in a job outside the hub (the deploy
// restarts the hub). It does that one fixed thing: nothing a request sends
// reaches git or a command line.
package upgrade

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"claudehub/internal/store"
)

const (
	// FetchEvery limits checks on request; the automatic one runs daily,
	// the first time FirstAuto after the hub starts (never at start).
	FetchEvery = time.Minute
	FirstAuto  = 10 * time.Minute
	Daily      = 24 * time.Hour
	// JobTimeout: a job with no recorded end after this is given up on.
	JobTimeout = 45 * time.Minute
	// BuildMem is what a build (npm ci, vite, go build) is assumed to need on
	// top of the floor the task dispatcher keeps free; MemoryMax caps the job.
	BuildMem  = int64(1 << 30)
	MemoryMax = "1400M"
	// Unit is the transient systemd unit the job runs in.
	Unit = "claude-hub-upgrade"
	// log tail shown on the page
	tailBytes = 8 << 10
	tailLines = 40
)

// Runner starts the job (an argv; see JobArgv) so that it outlives the hub.
type Runner interface {
	// Usable says why jobs can't be started here (nil: they can).
	Usable() error
	Start(job []string) error
}

// Config is how the hub sets a Manager up.
type Config struct {
	Repo    string // the checkout; "" = not deployed from git (Reason says why)
	Reason  string
	DataDir string // the record, log and exit status live here
	Version string // of the running binary
	Commit  string // the running binary was built from (may be empty)
	Runner  Runner
	Mem     func() (avail, total int64, ok bool) // nil: not checked
	Now     func() time.Time
	Redact  string // never shown in the log tail (the hub's token)
	// WatchEvery is how often a running job is looked at (0: 2 s, <0: never,
	// tests call poll themselves).
	WatchEvery time.Duration
	OnChange   func(Status)
}

// Job is the record of the last upgrade, kept in upgrade.json.
type Job struct {
	State       string `json:"state"`       // running | ok | failed
	From        string `json:"from"`        // commit running when it started
	FromVersion string `json:"fromVersion"` // version running when it started
	To          string `json:"to"`          // the commit upgraded to
	ToTag       string `json:"toTag,omitempty"`
	Commits     int    `json:"commits"`
	Started     int64  `json:"started"` // unix ms
	Ended       int64  `json:"ended,omitempty"`
	Exit        *int   `json:"exit,omitempty"`
	Version     string `json:"version,omitempty"` // running afterwards (ok)
	Message     string `json:"message,omitempty"`
	Log         string `json:"log,omitempty"` // tail: while running, and kept on failure
	Seen        bool   `json:"seen,omitempty"`
}

// Status is what the page shows.
type Status struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"` // why not enabled
	Repo    string `json:"repo,omitempty"`
	Version string `json:"version"`
	Running string `json:"running,omitempty"` // short hash of the running build
	Build   string `json:"build"`             // changes whenever another build runs (known at once, before Init)
	Facts
	Undeployed bool     `json:"undeployed"` // the checkout's HEAD isn't what runs
	New        bool     `json:"new"`        // something to upgrade to
	CheckedAt  int64    `json:"checkedAt,omitempty"`
	CheckError string   `json:"checkError,omitempty"`
	Checking   bool     `json:"checking,omitempty"`
	Can        bool     `json:"can"`
	Refusal    string   `json:"refusal,omitempty"`
	Manual     []string `json:"manual,omitempty"` // when the job can't be run here
	Job        *Job     `json:"job,omitempty"`
}

// Manager owns the checks and the job.
type Manager struct {
	cfg     Config
	running string // full hash the binary was built from, "" unknown

	mu        sync.Mutex
	facts     Facts
	runnerErr error
	lastFetch time.Time
	checkErr  string
	checking  bool
	nextAuto  time.Time
	job       *Job
	starting  bool
	watching  bool
	ready     bool // the checkout has been read once
}

// New sets the manager up. Call Init before use.
func New(cfg Config) *Manager {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.WatchEvery == 0 {
		cfg.WatchEvery = 2 * time.Second
	}
	if cfg.Repo != "" {
		if abs, err := filepath.Abs(cfg.Repo); err == nil {
			cfg.Repo = abs
		}
	}
	if cfg.Repo == "" && cfg.Reason == "" {
		cfg.Reason = "不是从 git 仓库部署的，不能一键升级"
	}
	return &Manager{cfg: cfg}
}

func (m *Manager) path(name string) string { return filepath.Join(m.cfg.DataDir, name) }

// Init reads the checkout (without going online) and the record the last
// upgrade left; a job still running is watched until it ends.
func (m *Manager) Init() {
	var job *Job
	var j Job
	if err := store.Load(m.path("upgrade.json"), &j); err == nil && j.State != "" {
		job = &j
	}
	if m.cfg.Repo != "" {
		m.running = resolveCommit(m.cfg.Repo, m.cfg.Commit, m.cfg.Version)
	}
	m.mu.Lock()
	m.job = job
	m.nextAuto = m.cfg.Now().Add(FirstAuto)
	m.mu.Unlock()
	m.refresh()
	if job != nil && job.State == "running" {
		m.watch()
	}
}

// Run makes the automatic daily check; it never returns.
func (m *Manager) Run() {
	for range time.Tick(time.Minute) {
		m.Tick()
	}
}

// Tick runs the automatic check when it is due; reports whether it did.
func (m *Manager) Tick() bool {
	m.mu.Lock()
	due := m.cfg.Repo != "" && !m.checking && !m.cfg.Now().Before(m.nextAuto)
	m.mu.Unlock()
	if !due {
		return false
	}
	m.check()
	return true
}

// Check fetches the upstream on request, at most once per FetchEvery;
// otherwise (and always) it re-reads the checkout. fetched says whether it
// went online.
func (m *Manager) Check() (st Status, fetched bool, err error) {
	if m.cfg.Repo == "" {
		return m.Status(), false, errors.New(m.cfg.Reason)
	}
	m.mu.Lock()
	recent := !m.lastFetch.IsZero() && m.cfg.Now().Sub(m.lastFetch) < FetchEvery
	busy := m.checking
	m.mu.Unlock()
	if recent || busy {
		m.refresh()
		return m.Status(), false, nil
	}
	m.check()
	return m.Status(), true, nil
}

// check fetches and re-reads; the next automatic one is a day later.
func (m *Manager) check() {
	m.mu.Lock()
	if m.checking {
		m.mu.Unlock()
		return
	}
	m.checking = true
	now := m.cfg.Now()
	m.lastFetch, m.nextAuto = now, now.Add(Daily)
	branch := m.facts.Branch
	m.mu.Unlock()
	m.publish()

	if branch == "" {
		branch = readFacts(m.cfg.Repo).Branch
	}
	var err error
	if branch == "" {
		err = errors.New("源码不在任何分支上（detached HEAD），不能检查更新")
	} else {
		err = fetch(m.cfg.Repo, branch)
	}
	m.mu.Lock()
	m.checking = false
	m.checkErr = ""
	if err != nil {
		m.checkErr = err.Error()
	}
	m.mu.Unlock()
	m.refresh()
}

// refresh re-reads the checkout and whether the job can run here.
func (m *Manager) refresh() {
	if m.cfg.Repo == "" {
		return
	}
	m.reread()
	m.publish()
}

// reread is refresh without telling the pages.
func (m *Manager) reread() {
	f := readFacts(m.cfg.Repo)
	var rerr error
	if m.cfg.Runner == nil {
		rerr = errors.New("没有配置升级方式")
	} else {
		rerr = m.cfg.Runner.Usable()
	}
	m.mu.Lock()
	m.facts, m.runnerErr, m.ready = f, rerr, true
	m.mu.Unlock()
}

func (m *Manager) publish() {
	if m.cfg.OnChange != nil {
		m.cfg.OnChange(m.Status())
	}
}

// Status is the current picture (no git calls: from the last read).
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked(m.starting)
}

// status is Status as Upgrade answers it: without its own start in progress.
func (m *Manager) status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.statusLocked(false)
}

func (m *Manager) statusLocked(starting bool) Status {
	st := Status{Enabled: m.cfg.Repo != "", Reason: m.cfg.Reason, Repo: m.cfg.Repo, Version: m.cfg.Version,
		Running: short(m.running), Build: m.cfg.Version + "@" + m.cfg.Commit}
	if !st.Enabled {
		st.Refusal = m.cfg.Reason
		return st
	}
	st.Reason = ""
	st.Facts = m.facts
	st.Undeployed = m.undeployed(m.facts)
	st.New = m.facts.Behind > 0 || st.Undeployed
	if !m.lastFetch.IsZero() {
		st.CheckedAt = m.lastFetch.UnixMilli()
	}
	st.CheckError, st.Checking = m.checkErr, m.checking
	if m.job != nil && (m.job.State == "running" || !m.job.Seen) {
		j := *m.job
		st.Job = &j
	}
	st.Refusal = m.refusal(m.facts, m.runnerErr, starting)
	if !m.ready {
		st.Refusal = "正在读取源码的状态…"
	}
	st.Can = st.Refusal == ""
	if m.runnerErr != nil {
		q := shellQuote(m.cfg.Repo)
		st.Manual = []string{"git -C " + q + " pull --ff-only", q + "/deploy/install.sh"}
	}
	return st
}

func (m *Manager) undeployed(f Facts) bool {
	return m.running != "" && f.Head != "" && f.Head != m.running
}

// refusal says why upgrading can't start now ("" = it can). Holds m.mu.
func (m *Manager) refusal(f Facts, runnerErr error, starting bool) string {
	switch {
	case m.cfg.Repo == "":
		return m.cfg.Reason
	case starting || (m.job != nil && m.job.State == "running"):
		return "已经在升级了，等它结束"
	case f.Err != "":
		return f.Err
	case f.Branch == "":
		return "源码不在任何分支上（detached HEAD），不能一键升级"
	case f.Upstream == "":
		return "当前分支 " + f.Branch + " 没有上游（git branch -u），不知道升级到哪里"
	case f.Dirty:
		return "服务器上的源码有没提交的改动，先提交或撤销再升级"
	case f.Ahead > 0 && f.Behind > 0:
		return fmt.Sprintf("本地分支和上游分叉了（本地多 %d 个、上游多 %d 个提交），不能快进", f.Ahead, f.Behind)
	case f.Ahead > 0:
		return fmt.Sprintf("本地分支比上游多 %d 个提交，不能快进", f.Ahead)
	case f.Behind == 0 && !m.undeployed(f):
		return "已是最新，没有要升级的"
	case runnerErr != nil:
		return "这台服务器上不能一键升级（" + runnerErr.Error() + "），请在服务器上手动执行下面两条命令"
	}
	if m.cfg.Mem != nil {
		if avail, total, ok := m.cfg.Mem(); ok {
			floor := max(total*15/100, int64(500<<20))
			if avail-BuildMem < floor {
				return fmt.Sprintf("内存紧张：服务器还剩 %s，升级要编译，大约要 %s。先关掉一些不用的会话再升级", fmtBytes(avail), fmtBytes(BuildMem))
			}
		}
	}
	return ""
}

// Upgrade fast-forwards the current branch to its upstream and runs
// deploy/install.sh, in a job outside the hub. It takes nothing from the
// caller: what it does is decided from the checkout alone.
func (m *Manager) Upgrade() (Status, error) {
	m.mu.Lock()
	if m.cfg.Repo == "" {
		m.mu.Unlock()
		return m.Status(), errors.New(m.cfg.Reason)
	}
	if m.starting || (m.job != nil && m.job.State == "running") {
		m.mu.Unlock()
		return m.Status(), errors.New("已经在升级了，等它结束")
	}
	m.starting = true
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.starting = false
		m.mu.Unlock()
		m.publish()
	}()

	m.reread() // decide from the checkout as it is now, not as last read
	m.mu.Lock()
	f, rerr := m.facts, m.runnerErr
	why := m.refusal(f, rerr, false)
	m.mu.Unlock()
	if why != "" {
		return m.status(), errors.New(why)
	}
	if !shaRe.MatchString(f.UpstreamSHA) {
		return m.status(), errors.New("读不出上游的提交")
	}

	logPath, exitPath := m.path("upgrade.log"), m.path("upgrade.exit")
	os.Remove(exitPath)
	os.Remove(exitPath + ".tmp")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		return m.status(), err
	}
	job := &Job{State: "running", From: m.running, FromVersion: m.cfg.Version, To: f.UpstreamSHA, ToTag: f.Tag,
		Commits: f.Behind, Started: m.cfg.Now().UnixMilli()}
	if err := store.Save(m.path("upgrade.json"), job); err != nil {
		return m.status(), err
	}
	m.mu.Lock()
	m.job = job
	m.mu.Unlock()
	if err := m.cfg.Runner.Start(JobArgv(m.cfg.Repo, f.UpstreamSHA, logPath, exitPath)); err != nil {
		m.mu.Lock()
		job.State, job.Ended, job.Message = "failed", m.cfg.Now().UnixMilli(), "没能启动升级："+clip(err.Error(), 500)
		m.mu.Unlock()
		m.save()
		return m.status(), errors.New(job.Message)
	}
	m.watch()
	return m.status(), nil
}

// Dismiss hides the outcome of the last upgrade.
func (m *Manager) Dismiss() Status {
	m.mu.Lock()
	changed := m.job != nil && m.job.State != "running" && !m.job.Seen
	if changed {
		m.job.Seen = true
	}
	m.mu.Unlock()
	if changed {
		m.save()
		m.publish()
	}
	return m.Status()
}

func (m *Manager) save() {
	m.mu.Lock()
	var j Job
	if m.job != nil {
		j = *m.job
	}
	m.mu.Unlock()
	if j.State != "" {
		if err := store.Save(m.path("upgrade.json"), j); err != nil {
			log.Printf("upgrade.json: %v", err)
		}
	}
}

// watch looks at the running job every WatchEvery until it ends.
func (m *Manager) watch() {
	if m.cfg.WatchEvery < 0 {
		return
	}
	m.mu.Lock()
	if m.watching {
		m.mu.Unlock()
		return
	}
	m.watching = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			m.watching = false
			m.mu.Unlock()
		}()
		for !m.poll() {
			time.Sleep(m.cfg.WatchEvery)
		}
	}()
}

// poll reads the job's log tail and exit status; true once it has ended.
func (m *Manager) poll() bool {
	m.mu.Lock()
	if m.job == nil || m.job.State != "running" {
		m.mu.Unlock()
		return true
	}
	started := m.job.Started
	m.mu.Unlock()
	tail := readTail(m.path("upgrade.log"), m.cfg.Redact)
	var code *int
	if b, err := os.ReadFile(m.path("upgrade.exit")); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			code = &n
		} else {
			n = -1
			code = &n
		}
	}
	timedOut := code == nil && m.cfg.Now().Sub(time.UnixMilli(started)) > JobTimeout
	if code == nil && !timedOut {
		m.mu.Lock()
		changed := m.job.Log != tail
		m.job.Log = tail
		m.mu.Unlock()
		if changed {
			m.publish()
		}
		return false
	}
	m.settle(code, tail)
	return true
}

// settle records how the job ended. The hub that runs now decides: it was
// a success when this hub is the build of the target commit and the job
// exited 0.
func (m *Manager) settle(code *int, tail string) {
	head := readFacts(m.cfg.Repo).Head
	m.mu.Lock()
	j := m.job
	j.Exit, j.Ended, j.Log = code, m.cfg.Now().UnixMilli(), tail
	switch {
	case code != nil && *code == 0 && m.running == j.To:
		j.State, j.Version, j.Log = "ok", m.cfg.Version, ""
		j.Message = "已升级到 " + m.cfg.Version
	case m.running == j.To:
		j.State, j.Version = "failed", m.cfg.Version
		j.Message = fmt.Sprintf("新版本 %s 已经在运行，但升级脚本最后报错了（退出码 %d），看下面的日志", m.cfg.Version, deref(code))
	case code == nil:
		j.State = "failed"
		j.Message = fmt.Sprintf("升级在 %d 分钟内没有结束，已不再等它。", int(JobTimeout/time.Minute)) + where(head, j, m.cfg.Version)
	case *code == 0:
		j.State = "failed"
		j.Message = "升级脚本结束了，但运行的版本没有变（hub 没有重启成新版本）。" + where(head, j, m.cfg.Version)
	default:
		j.State = "failed"
		j.Message = fmt.Sprintf("升级失败（退出码 %d）。", *code) + where(head, j, m.cfg.Version)
	}
	m.mu.Unlock()
	m.save()
	m.refresh()
}

// where says what state a failed upgrade left things in.
func where(head string, j *Job, version string) string {
	switch {
	case head != "" && head == j.To:
		return "源码已经是新的提交 " + short(j.To) + "，但运行的还是原来的程序 " + version + "。修好原因后再点一次升级（会只重新部署），或在服务器上运行 deploy/install.sh。"
	case head != "" && head == j.From:
		return "源码没有变（快进没有成功），运行的还是原来的版本 " + version + "。"
	case head != "":
		return "源码现在在 " + short(head) + "，运行的是 " + version + "。"
	}
	return "运行的是 " + version + "。"
}

func deref(p *int) int {
	if p == nil {
		return -1
	}
	return *p
}

// The job: one fixed script; the repository, target commit and file paths
// are its positional arguments, never part of the script text.
const jobScript = `repo=$1 target=$2 log=$3 status=$4
exec >>"$log" 2>&1 </dev/null
export GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat
echo "== $(date '+%F %T') 快进到 $target 并重新部署"
code=0
{ cd "$repo" && git -c core.hooksPath=/dev/null -c core.fsmonitor=false merge --ff-only "$target" && ./deploy/install.sh; } || code=$?
echo "== $(date '+%F %T') 结束，退出码 $code"
printf '%s\n' "$code" >"$status.tmp" && mv -f "$status.tmp" "$status"
`

// JobArgv is the job's command line.
func JobArgv(repo, target, logPath, exitPath string) []string {
	return []string{"/bin/sh", "-c", jobScript, Unit, repo, target, logPath, exitPath}
}

// JobPath is the PATH the upgrade job builds with: the one build.sh last
// built with (it records it in <repo>/bin/build-path: node and go are often
// only on the PATH of the user's shell, under nvm for example), then the
// hub's own, then the usual places. Only absolute directories are taken.
func JobPath(repo, own string) string {
	var parts []string
	seen := map[string]bool{}
	add := func(list string) {
		for _, d := range strings.Split(list, ":") {
			if d == "" || !filepath.IsAbs(d) || seen[d] || strings.ContainsAny(d, "\n\r\x00%") {
				continue
			}
			seen[d] = true
			parts = append(parts, d)
		}
	}
	if repo != "" {
		if b, err := os.ReadFile(filepath.Join(repo, "bin", "build-path")); err == nil && len(b) <= 8192 {
			add(strings.TrimSpace(string(b)))
		}
	}
	add(own)
	add("/usr/local/bin:/usr/bin:/bin:/usr/local/go/bin")
	return strings.Join(parts, ":")
}

// Systemd runs the job as a transient `systemd-run --user` unit: outside
// the hub's own unit, so the restart it causes doesn't end it; at low
// priority and with a memory cap like scripts/check.sh gives itself.
type Systemd struct {
	Env []string // NAME=VALUE for the job (PATH: the build needs git, go, npm)
}

// Argv is the systemd-run command line around job.
func (r Systemd) Argv(job []string) []string {
	a := []string{"systemd-run", "--user", "--quiet", "--collect", "--unit=" + Unit, "--description=Claude Hub upgrade",
		"-p", "Nice=10", "-p", "CPUWeight=20", "-p", "MemoryMax=" + MemoryMax, "-p", "MemorySwapMax=512M",
		// an OOM kill of the build must still let the script record its exit status
		"-p", "OOMPolicy=continue"}
	for _, e := range r.Env {
		a = append(a, "--setenv="+e)
	}
	return append(append(a, "--"), job...)
}

func (r Systemd) Usable() error {
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return errors.New("找不到 systemd-run")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Run(); err != nil {
		return errors.New("systemctl --user 不可用")
	}
	return nil
}

func (r Systemd) Start(job []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	argv := r.Argv(job)
	var out capped
	out.n = 2 << 10
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		if s := strings.TrimSpace(out.b.String()); s != "" {
			return fmt.Errorf("%v: %s", err, s)
		}
		return err
	}
	return nil
}

// Direct runs the job as a detached child of the hub, without systemd. For
// tests (the e2e's fake install.sh): a real deploy would be killed with the
// hub's unit, or run without a memory cap.
type Direct struct{}

func (Direct) Usable() error { return nil }

func (Direct) Start(job []string) error {
	cmd := exec.Command(job[0], job[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[()][0-9A-Za-z]|\x1b[=>]`)

// readTail is the end of the log as shown on the page: at most tailBytes
// and tailLines, without terminal escapes or progress-bar rewrites, valid
// UTF-8, and with secret (if any) removed.
func readTail(path, secret string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	off := max(st.Size()-tailBytes, 0)
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(io.LimitReader(f, tailBytes))
	if off > 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:] // a partial first line
		}
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 64<<10), tailBytes+1)
	for sc.Scan() {
		l := ansiRe.ReplaceAllString(sc.Text(), "")
		if i := strings.LastIndexByte(l, '\r'); i >= 0 {
			l = l[i+1:]
		}
		if secret != "" {
			l = strings.ReplaceAll(l, secret, "******")
		}
		lines = append(lines, strings.ToValidUTF8(l, "?"))
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	s := strings.Join(lines, "\n")
	if len(s) > tailBytes {
		s = strings.ToValidUTF8(s[len(s)-tailBytes:], "")
	}
	return s
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func fmtBytes(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%d MB", n>>20)
}
