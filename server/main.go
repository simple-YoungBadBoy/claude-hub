// claude-hub: serve tmux-hosted Claude Code sessions, a poker table and a pet
// to the Mac client over Tailscale.
package main

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"claudehub/internal/hooks"
	"claudehub/internal/hub"
	"claudehub/internal/limits"
	"claudehub/internal/mahjong"
	"claudehub/internal/pet"
	"claudehub/internal/poker"
	"claudehub/internal/preview"
	"claudehub/internal/store"
	"claudehub/internal/sysinfo"
	"claudehub/internal/task"
	"claudehub/internal/taskcli"
	"claudehub/internal/term"
	"claudehub/internal/tmux"
	"claudehub/internal/upgrade"
	"claudehub/internal/usage"
	"claudehub/internal/webpush"
	"claudehub/internal/workspace"

	"github.com/gorilla/websocket"
)

//go:embed all:webdist
var webdist embed.FS

const cookieName = "claudehub"

// Version is set at build time: -ldflags "-X main.Version=v0.2.0".
var Version = "dev"

// Commit is the commit the binary was built from (build.sh sets it).
var Commit = ""

type server struct {
	dataDir  string
	token    string
	command  string
	exe      string // this binary, for the commands a main conversation runs
	escMs    int    // tmux escape-time to set when it's still tmux's 500ms default; <0 = leave alone
	hub      *hub.Hub
	mon      *tmux.Monitor
	table    *poker.Table
	mahjong  *mahjong.Game
	pet      *pet.Pet
	usage    *usage.Scanner
	limits   *limits.Tracker
	tasks    *task.Manager
	previews *preview.Manager
	upgrade  *upgrade.Manager
	push     *webpush.Pusher // nil if the VAPID key couldn't be set up
	looked   atomic.Int64    // unix ms when an open page last said someone is looking
	pushQ    chan func()     // push sends, one at a time so notifications arrive in order
	dirsMu   sync.Mutex      // dirs.json read-modify-write
	up       websocket.Upgrader
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "hook": // called by Claude Code on every hook event
			hooks.RunClient()
			return
		case "hooks":
			hooksCmd(os.Args[2:])
			return
		case "statusline": // Claude Code's status line command (see hooks/statusline.go)
			os.Exit(hooks.RunStatusline(os.Stdin, os.Stdout, os.Stderr))
		case "task": // dispatch and follow tasks from a shell (see taskcli)
			os.Exit(taskcli.Main(os.Args[2:]))
		}
	}
	home, _ := os.UserHomeDir()
	addrs := flag.String("addr", "", "comma-separated listen addresses (default: <tailscale ip>:7788,127.0.0.1:7788)")
	data := flag.String("data", filepath.Join(home, "claude-hub", "data"), "data directory")
	command := flag.String("cmd", "claude", "command run in new sessions")
	socket := flag.String("tmux-socket", "", "use a private tmux server (tmux -L NAME); for tests")
	escMs := flag.Int("tmux-escape-time", 10, "lower tmux's escape-time to this many ms if it is still the 500ms default (Esc reacts at once); -1 leaves it alone")
	mjBotMs := flag.Int("mahjong-bot-ms", -1, "fixed thinking time of the mahjong bots in ms; for tests")
	taskGitMs := flag.Int("task-git-ms", 10000, "how often to re-read the git state of tasks' worktrees, in ms")
	usageMs := flag.Int("usage-rescan-ms", 15000, "the usage page reuses a scan of the transcripts younger than this, in ms")
	upRepo := flag.String("upgrade-repo", "", `the git checkout 升级 fast-forwards and deploys (default: the one this binary was built in, <repo>/bin/claude-hub; "none": off). Tests must point it at a throwaway clone`)
	upRunner := flag.String("upgrade-runner", "systemd", "how the upgrade job runs: systemd (systemd-run --user, outlives the hub's restart) or direct (a detached child, no memory check; for tests only)")
	upCommit := flag.String("upgrade-commit", "", "pretend the running binary was built from this commit; for tests")
	version := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *version {
		fmt.Println(Version)
		return
	}
	tmux.Socket = *socket

	mime.AddExtensionType(".webmanifest", "application/manifest+json")
	s := &server{dataDir: *data, command: *command, escMs: *escMs, hub: hub.New(), mon: tmux.NewMonitor(), pushQ: make(chan func(), 32)}
	if exe, err := hooks.Executable(); err == nil {
		s.exe = exe
	} else {
		s.exe = "claude-hub"
	}
	go func() {
		for {
			pruneUploads(filepath.Join(s.dataDir, "uploads"), uploadMaxAge)
			time.Sleep(6 * time.Hour)
		}
	}()
	go func() {
		for f := range s.pushQ {
			f()
		}
	}()
	tmux.FastEscape(s.escMs)
	s.up.CheckOrigin = checkOrigin
	// terminal output and state pushes shrink several times over the wire
	s.up.EnableCompression = true
	s.mon.Hooks = tmux.NewHookTracker()
	s.usage = usage.New(usage.DefaultRoot())
	s.usage.MinEvery = time.Duration(max(*usageMs, 0)) * time.Millisecond
	s.limits = limits.New()
	go func() {
		for range time.Tick(30 * time.Second) {
			if s.limits.Expire() {
				s.hub.Publish("limits", s.limits.Get())
			}
		}
	}()
	if err := os.MkdirAll(s.dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	s.token = loadToken(filepath.Join(s.dataDir, "token"))

	var saved poker.Saved
	if err := store.Load(s.path("poker.json"), &saved); err != nil {
		log.Printf("poker.json: %v", err)
	}
	s.table = poker.NewTable(saved)
	s.table.Persist = func(v poker.Saved) { logErr(store.Save(s.path("poker.json"), v)) }
	s.table.OnChange = func(v poker.View) { s.hub.Publish("poker", v) }

	var ms mahjong.Saved
	if err := store.Load(s.path("mahjong.json"), &ms); err != nil {
		log.Printf("mahjong.json: %v", err)
	}
	s.mahjong = mahjong.New(ms, s.table)
	s.mahjong.Persist = func(v mahjong.Saved) { logErr(store.Save(s.path("mahjong.json"), v)) }
	s.mahjong.Recover() // a round cut short by the last restart returns its stake
	s.mahjong.OnChange = func(v mahjong.View) { s.hub.Publish("mahjong", v) }
	if *mjBotMs >= 0 {
		s.mahjong.BotDelay = func() time.Duration { return time.Duration(*mjBotMs) * time.Millisecond }
	}

	var ps pet.State
	if err := store.Load(s.path("pet.json"), &ps); err != nil {
		log.Printf("pet.json: %v", err)
	}
	s.pet = pet.New(ps, s.table)
	s.pet.Persist = func(v pet.State) { logErr(store.Save(s.path("pet.json"), v)) }
	s.pet.OnChange = func(v pet.State) { s.hub.Publish("pet", v) }

	if p, err := webpush.Open(s.path("vapid.pem"), s.path("push.json")); err != nil {
		log.Printf("web push disabled: %v", err)
	} else {
		s.push = p
	}

	s.tasks = task.Open(s.dataDir)
	s.tasks.Command = s.command
	s.tasks.Mem = sysinfo.Memory
	s.tasks.ConfigFile = claudeConfigFile()
	s.tasks.OnChange = func(l []task.Task) { s.hub.Publish("tasks", l) }
	s.tasks.Sessions = s.mon.Sessions
	s.tasks.PaneSession = tmux.PaneSession
	go s.tasks.Run(time.Duration(max(*taskGitMs, 500))*time.Millisecond, nil)

	s.upgrade = newUpgrade(s, *upRepo, *upRunner, *upCommit)
	go func() {
		s.upgrade.Init()
		s.upgrade.Run()
	}()

	list := listenAddrs(*addrs)
	s.previews = newPreviews(list)
	s.previews.OnChange = func(l []preview.Info) { s.hub.Publish("previews", l) }
	go func() {
		for range time.Tick(time.Minute) {
			s.previews.Sweep()
		}
	}()

	s.mon.OnList = func(l []tmux.Session) {
		s.tasks.Sync(l)
		names := make([]string, len(l))
		for i, x := range l {
			names[i] = x.Name
		}
		s.previews.Sessions(names) // a preview ends with its session
		s.hub.Publish("sessions", l)
	}
	s.mon.OnTransition = func(name, from, to string) {
		s.hub.Publish("status", map[string]string{"name": name, "from": from, "to": to})
		if from == "working" {
			go s.tasks.RefreshGit(false) // a turn ended: its changes are worth a look
		}
		switch {
		case from == "working" && to == "idle":
			s.pet.TaskDone(name)
		case to == "waiting":
			s.pet.Say(name + " 在等你确认！")
		case to == "error":
			s.pet.Say("呜… " + name + " 出错了")
		}
		select {
		case s.pushQ <- func() { s.pushTransition(name, from, to) }:
		default:
			log.Printf("push: queue full, dropped %s %s→%s", name, from, to)
		}
	}
	s.mon.OnTick = s.pet.Tick
	go s.mon.Run(2 * time.Second)

	mux := http.NewServeMux()
	s.routes(mux)

	errc := make(chan error, len(list))
	for _, a := range list {
		a := a
		go func() {
			srv := &http.Server{Addr: a, Handler: hubHeaders(logRequests(mux)), ReadHeaderTimeout: 10 * time.Second}
			log.Printf("listening on http://%s", a)
			errc <- srv.ListenAndServe()
		}()
	}
	log.Printf("token file: %s", filepath.Join(s.dataDir, "token"))
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	select {
	case err := <-errc:
		term.CloseAll()
		s.previews.CloseAll()
		log.Fatal(err)
	case got := <-sig:
		// systemd only stops the hub (KillMode=process): close our `tmux
		// attach` clients ourselves so none are left behind.
		log.Printf("%v: closing %d terminals", got, term.Open())
		term.CloseAll()
		s.previews.CloseAll()
	}
}

func logErr(err error) {
	if err != nil {
		log.Print(err)
	}
}

func (s *server) path(name string) string { return filepath.Join(s.dataDir, name) }

func loadToken(path string) string {
	if b, err := os.ReadFile(path); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b))
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		log.Fatal(err)
	}
	tok := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		log.Fatal(err)
	}
	return tok
}

func listenAddrs(flagVal string) []string {
	if flagVal != "" {
		return strings.Split(flagVal, ",")
	}
	out, err := exec.Command("tailscale", "ip", "-4").Output()
	ip := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	if err != nil || net.ParseIP(ip) == nil {
		log.Fatalf("找不到 Tailscale IP（%v），用 -addr 指定", err)
	}
	return []string{ip + ":7788", "127.0.0.1:7788"}
}

// tailnetIP reports whether ip is a Tailscale address (100.64.0.0/10 or
// fd7a:115c:a1e0::/48).
func tailnetIP(ip net.IP) bool {
	for _, cidr := range []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"} {
		if _, n, _ := net.ParseCIDR(cidr); n.Contains(ip) {
			return true
		}
	}
	return false
}

// previewHost is where previews listen: the hub's Tailscale address, else
// loopback. Never every address, never a public one.
func previewHost(addrs []string) string {
	for _, a := range addrs {
		host, _, err := net.SplitHostPort(strings.TrimSpace(a))
		if ip := net.ParseIP(host); err == nil && ip != nil && tailnetIP(ip) {
			return ip.String()
		}
	}
	return "127.0.0.1"
}

// newPreviews makes the preview manager; the hub's own ports are never
// proxied.
func newPreviews(addrs []string) *preview.Manager {
	own := map[int]bool{}
	for _, a := range addrs {
		if _, p, err := net.SplitHostPort(strings.TrimSpace(a)); err == nil {
			n, _ := strconv.Atoi(p)
			own[n] = true
		}
	}
	host := previewHost(addrs)
	log.Printf("previews listen on %s", host)
	return preview.New(host, cookieName, func(p int) bool { return own[p] })
}

// newUpgrade sets up 一键升级 (see internal/upgrade).
func newUpgrade(s *server, repoFlag, runner, commit string) *upgrade.Manager {
	cfg := upgrade.Config{DataDir: s.dataDir, Version: Version, Commit: Commit, Redact: s.token,
		OnChange: func(st upgrade.Status) { s.hub.Publish("upgrade", st) }}
	if commit != "" {
		cfg.Commit = commit
	}
	exe, _ := os.Executable()
	own, _ := upgrade.FindRepo(exe)
	switch repoFlag {
	case "":
		cfg.Repo, cfg.Reason = upgrade.FindRepo(exe)
	case "none":
		cfg.Reason = "一键升级已关闭（-upgrade-repo none）"
	default:
		cfg.Repo, cfg.Reason = upgrade.CheckRepo(repoFlag)
	}
	switch runner {
	case "systemd":
		// the PATH the last build found node and go on, then the hub's own
		cfg.Runner = upgrade.Systemd{Env: []string{"PATH=" + upgrade.JobPath(cfg.Repo, os.Getenv("PATH")), "LANG=C.UTF-8"}}
		cfg.Mem = sysinfo.Memory
	case "direct":
		// a test runner never acts on the checkout this binary was built in
		if cfg.Repo == "" || (own != "" && samePath(cfg.Repo, own)) {
			log.Fatal("-upgrade-runner direct needs -upgrade-repo pointing at a throwaway clone")
		}
		cfg.Runner = upgrade.Direct{}
	default:
		log.Fatalf("-upgrade-runner: %q is neither systemd nor direct", runner)
	}
	if cfg.Repo != "" {
		log.Printf("upgrade: checkout %s", cfg.Repo)
	}
	return upgrade.New(cfg)
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// hubHeaders marks every hub response as for the hub's own pages only. A
// preview on another port of this host is same-site, so the browser sends
// the hub's cookie in its subresources and frames: it must not embed
// the hub's answers (images, scripts and the like), nor frame the hub's
// logged-in pages to trick a click out of the user. Handlers may set
// stricter values (workspace.ServeRaw does).
func hubHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		h.ServeHTTP(w, r)
	})
}

// statusWriter remembers the status code for the request log.
type statusWriter struct {
	http.ResponseWriter
	code int
}

func (w *statusWriter) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

// logRequests logs writes (except the frequent hook posts), failed requests
// and slow ones, with status and latency. Websockets pass through unwrapped.
func logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			h.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(sw, r)
		d := time.Since(start)
		write := r.Method != http.MethodGet && r.URL.Path != "/api/hook"
		slow := d > 2*time.Second && r.URL.Path != "/api/tasks/wait" // a long poll
		if write || sw.code >= 400 || slow {
			log.Printf("%s %s %s %d %s", r.RemoteAddr, r.Method, r.URL.Path, sw.code, d.Round(time.Millisecond))
		}
	})
}

// ---- auth ----

func loopback(r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return net.ParseIP(host).IsLoopback()
}

// checkOrigin allows websockets only from our own pages: the Origin must
// match the Host, or, for requests that `tailscale serve` (HTTPS on the
// tailnet) proxies from loopback, the forwarded host.
func checkOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true // not a browser
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	fwd := r.Header.Get("X-Forwarded-Host")
	return fwd != "" && loopback(r) && strings.EqualFold(u.Host, fwd)
}

// authed checks the token: the bearer header if there is one, else every
// cookie of our name (a page on another port of this host can add one of the
// same name with a longer path, which the browser then sends first).
func (s *server) authed(r *http.Request) bool {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, "Bearer ")), []byte(s.token)) == 1
	}
	ok := false
	for _, c := range r.Cookies() {
		if c.Name == cookieName && subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.token)) == 1 {
			ok = true
		}
	}
	return ok
}

// allowed checks what every API route requires: the token, and the custom
// header on writes (blocks cross-site form posts). It answers a refused
// request itself.
func (s *server) allowed(w http.ResponseWriter, r *http.Request) bool {
	if !s.authed(r) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return false
	}
	if r.Method != http.MethodGet && r.Header.Get("X-Hub") != "1" {
		http.Error(w, `{"error":"missing X-Hub header"}`, http.StatusForbidden)
		return false
	}
	return true
}

// stream wraps a read-only handler that writes its own (non-JSON) body; it
// has the same checks as api, and errors are answered as JSON.
func (s *server) stream(fn func(w http.ResponseWriter, r *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowed(w, r) {
			return
		}
		if err := fn(w, r); err != nil {
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			b, _ := json.Marshal(map[string]string{"error": err.Error()})
			code := http.StatusBadRequest
			if errors.Is(err, workspace.ErrOutside) {
				code = http.StatusForbidden
			}
			w.WriteHeader(code)
			w.Write(append(b, '\n'))
		}
	}
}

// api wraps a JSON handler: auth, a custom header on writes (blocks
// cross-site form posts), JSON in/out.
func (s *server) api(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.allowed(w, r) {
			return
		}
		v, err := fn(r)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		status := http.StatusOK
		if err != nil {
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			status = http.StatusBadRequest
			v = map[string]string{"error": err.Error()}
		} else if v == nil {
			v = map[string]bool{"ok": true}
		}
		b, err := json.Marshal(v)
		if err != nil {
			log.Printf("%s %s: encode: %v", r.Method, r.URL.Path, err)
			http.Error(w, `{"error":"encode failed"}`, http.StatusInternalServerError)
			return
		}
		writeBody(w, r, status, append(b, '\n'))
	}
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("bad json: %w", err)
	}
	return nil
}

// ---- routes ----

func (s *server) routes(mux *http.ServeMux) {
	sub, _ := fs.Sub(webdist, "webdist")
	mux.Handle("GET /", newStaticFiles(sub))

	mux.HandleFunc("POST /api/login", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Token string }
		decode(r, &body)
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(body.Token)), []byte(s.token)) != 1 {
			time.Sleep(500 * time.Millisecond)
			http.Error(w, `{"error":"token 不对"}`, http.StatusUnauthorized)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.token, Path: "/", HttpOnly: true,
			SameSite: http.SameSiteLaxMode, MaxAge: 365 * 24 * 3600})
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("GET /api/state", s.api(func(r *http.Request) (any, error) { return s.state(), nil }))
	mux.HandleFunc("GET /api/system", s.api(func(r *http.Request) (any, error) {
		return sysinfo.Read(tmux.PanePIDs()), nil
	}))
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"version": Version})
	})

	mux.HandleFunc("POST /api/sessions", s.api(func(r *http.Request) (any, error) {
		var body struct {
			Name, Dir string
			Continue  bool   // resume the directory's last conversation
			Resume    string // or this one (a session id from /api/history)
			Fork      bool   // as a new conversation branching off it
			Lead      bool   // a main conversation: dispatches, verifies, reports
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		dir := expandHome(strings.TrimSpace(body.Dir))
		command := s.command
		switch {
		case body.Resume != "":
			// only ids of this directory's transcripts: the id goes into a shell command
			if !tmux.HasConversation(tmux.ProjectsDir(), filepath.Clean(dir), body.Resume) {
				return nil, errors.New("这个目录里没有这段对话")
			}
			command += " --resume " + body.Resume
			if body.Fork {
				command += " --fork-session"
			}
		case body.Continue:
			command += " --continue"
		}
		create := tmux.Create
		if body.Lead {
			flags, err := s.leadFlags()
			if err != nil {
				return nil, err
			}
			command += flags
			create = tmux.CreateLead
		}
		name, err := create(body.Name, dir, command)
		if err != nil {
			return nil, err
		}
		tmux.FastEscape(s.escMs) // the tmux server may have just started
		s.rememberDir(dir)
		s.mon.Poke()
		return map[string]string{"name": name}, nil
	}))
	mux.HandleFunc("GET /api/history", s.api(func(r *http.Request) (any, error) {
		dir := filepath.Clean(expandHome(strings.TrimSpace(r.URL.Query().Get("dir"))))
		if !filepath.IsAbs(dir) {
			return []tmux.Past{}, nil
		}
		list := tmux.History(tmux.ProjectsDir(), dir, 20)
		open := s.mon.OpenTranscripts()
		for i := range list {
			list[i].Open = open[filepath.Join(tmux.ProjectDir(tmux.ProjectsDir(), dir), list[i].ID+".jsonl")]
		}
		return list, nil
	}))
	mux.HandleFunc("DELETE /api/sessions/{name}", s.api(func(r *http.Request) (any, error) {
		err := tmux.Kill(r.PathValue("name"))
		s.mon.Poke()
		return nil, err
	}))
	mux.HandleFunc("POST /api/sessions/{name}/rename", s.api(func(r *http.Request) (any, error) {
		var body struct{ Name string }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		n, err := tmux.Rename(r.PathValue("name"), body.Name)
		if err == nil {
			s.previews.Renamed(r.PathValue("name"), n)
			s.mon.Renamed(r.PathValue("name"), n)
			s.tasks.Renamed(r.PathValue("name"), n)
		}
		s.mon.Poke()
		return map[string]string{"name": n}, err
	}))
	mux.HandleFunc("POST /api/sessions/{name}/paste", s.api(func(r *http.Request) (any, error) {
		var body struct{ Text string }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		return nil, tmux.Paste(r.PathValue("name"), body.Text)
	}))
	mux.HandleFunc("POST /api/sessions/{name}/send", s.api(func(r *http.Request) (any, error) {
		var body struct{ Text string }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		if !tmux.Exists(r.PathValue("name")) {
			return nil, errors.New("会话不存在")
		}
		return nil, tmux.Send(r.PathValue("name"), body.Text)
	}))
	mux.HandleFunc("POST /api/sessions/{name}/answer", s.api(func(r *http.Request) (any, error) {
		var body struct{ Key string }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		name := r.PathValue("name")
		err := tmux.Answer(name, s.mon.Prompt(name), body.Key)
		if err == nil {
			s.mon.Nudge()
		}
		return nil, err
	}))
	// the user has looked at the session: it is no longer unread
	mux.HandleFunc("POST /api/sessions/{name}/seen", s.api(func(r *http.Request) (any, error) {
		s.mon.Seen(r.PathValue("name"))
		return nil, nil
	}))
	mux.HandleFunc("POST /api/upload/{name}", s.api(s.upload))
	// read-only views of a session's working directory and conversation
	mux.HandleFunc("GET /api/sessions/{name}/git", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return workspace.Status(cwd)
	}))
	mux.HandleFunc("GET /api/sessions/{name}/diff", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return workspace.FileDiff(cwd, r.URL.Query().Get("path"))
	}))
	mux.HandleFunc("GET /api/sessions/{name}/commits", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return workspace.Commits(cwd)
	}))
	mux.HandleFunc("GET /api/sessions/{name}/commit", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return workspace.CommitDiff(cwd, r.URL.Query().Get("sha"))
	}))
	mux.HandleFunc("GET /api/sessions/{name}/file", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return workspace.Read(cwd, r.URL.Query().Get("path"))
	}))
	// a file's bytes: images and PDFs inline (decided by content), anything
	// else as a download; see workspace.ServeRaw for the safeguards
	mux.HandleFunc("GET /api/sessions/{name}/raw", s.stream(func(w http.ResponseWriter, r *http.Request) error {
		cwd, _, err := s.locate(r)
		if err != nil {
			return err
		}
		q := r.URL.Query()
		return workspace.ServeRaw(w, r, cwd, q.Get("path"), q.Get("download") == "1")
	}))
	mux.HandleFunc("GET /api/sessions/{name}/complete", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return map[string]any{"files": workspace.CompleteFiles(cwd, r.URL.Query().Get("q"), 30)}, nil
	}))
	mux.HandleFunc("GET /api/sessions/{name}/commands", s.api(func(r *http.Request) (any, error) {
		cwd, _, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		return map[string]any{"commands": workspace.Commands(cwd)}, nil
	}))
	mux.HandleFunc("GET /api/sessions/{name}/chat", s.api(func(r *http.Request) (any, error) {
		_, tr, err := s.locate(r)
		if err != nil {
			return nil, err
		}
		if !strings.HasSuffix(tr, ".jsonl") {
			return &tmux.Chat{Messages: []tmux.ChatMsg{}}, nil
		}
		// the page polls while Claude works: skip the read when nothing changed
		fi, err := os.Stat(tr)
		if errors.Is(err, os.ErrNotExist) { // a new session writes it with the first prompt
			return &tmux.Chat{Messages: []tmux.ChatMsg{}}, nil
		}
		if err != nil {
			return nil, err
		}
		key := tr + "|" + fi.ModTime().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(fi.Size(), 10)
		if r.URL.Query().Get("since") == key {
			return map[string]any{"unchanged": true, "key": key}, nil
		}
		c, err := tmux.ReadChat(tr, 300)
		if c != nil {
			c.Key = key
		}
		return c, err
	}))

	// tasks: one requirement, one session, usually in its own worktree
	mux.HandleFunc("GET /api/tasks/project", s.api(func(r *http.Request) (any, error) {
		dir := filepath.Clean(expandHome(strings.TrimSpace(r.URL.Query().Get("dir"))))
		if st, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !st.IsDir() {
			return task.Project{Dir: dir}, nil
		}
		return task.Inspect(dir), nil
	}))
	mux.HandleFunc("POST /api/tasks", s.api(func(r *http.Request) (any, error) {
		var req task.Request
		if err := decode(r, &req); err != nil {
			return nil, err
		}
		req.Dir = expandHome(strings.TrimSpace(req.Dir))
		made, err := s.tasks.Create(req)
		if len(made) > 0 {
			tmux.FastEscape(s.escMs) // the tmux server may have just started
			s.rememberDir(made[0].Dir)
			s.mon.Poke()
		}
		if err != nil {
			if len(made) > 0 {
				err = fmt.Errorf("派出了 %d 个，后面的失败了：%w", len(made), err)
			}
			return nil, err
		}
		return map[string]any{"tasks": made, "caller": s.caller(req.Pane)}, nil
	}))
	mux.HandleFunc("GET /api/tasks", s.api(func(r *http.Request) (any, error) {
		return map[string]any{"tasks": s.tasks.List()}, nil
	}))
	// `claude-hub task wait`: a long poll on some tasks
	mux.HandleFunc("GET /api/tasks/wait", s.api(s.waitTasks))
	// `claude-hub task next`: a long poll on the results of a session's tasks
	mux.HandleFunc("GET /api/tasks/next", s.api(s.nextTasks))
	mux.HandleFunc("POST /api/tasks/told", s.api(s.toldTasks))
	// what the session in a pane is, for the next step a command suggests
	mux.HandleFunc("GET /api/tasks/caller", s.api(func(r *http.Request) (any, error) {
		return s.caller(r.URL.Query().Get("pane")), nil
	}))
	mux.HandleFunc("POST /api/tasks/{id}/answer", s.api(s.answerTask))
	mux.HandleFunc("POST /api/tasks/{id}/finish", s.api(func(r *http.Request) (any, error) {
		var body struct{ Clean bool }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		t, notes, err := s.tasks.Finish(r.PathValue("id"), body.Clean)
		s.mon.Poke()
		if err != nil {
			return nil, err
		}
		if notes == nil {
			notes = []string{}
		}
		return map[string]any{"task": t, "notes": notes}, nil
	}))
	mux.HandleFunc("DELETE /api/tasks/{id}", s.api(func(r *http.Request) (any, error) {
		return nil, s.tasks.Delete(r.PathValue("id"))
	}))

	// Web Push (lock-screen notifications on a home-screen iPhone app)
	mux.HandleFunc("GET /api/push", s.api(func(r *http.Request) (any, error) {
		if s.push == nil {
			return map[string]any{"available": false}, nil
		}
		return map[string]any{"available": true, "key": s.push.PublicKey(), "devices": s.push.Count(), "subscribed": s.push.Has(r.URL.Query().Get("endpoint"))}, nil
	}))
	mux.HandleFunc("POST /api/push/subscribe", s.api(func(r *http.Request) (any, error) {
		var sub webpush.Subscription
		if err := decode(r, &sub); err != nil {
			return nil, err
		}
		if s.push == nil {
			return nil, errors.New("服务器没能启用推送")
		}
		return nil, s.push.Add(sub)
	}))
	mux.HandleFunc("POST /api/push/unsubscribe", s.api(func(r *http.Request) (any, error) {
		var body struct{ Endpoint string }
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		if s.push != nil {
			s.push.Remove(body.Endpoint)
		}
		return nil, nil
	}))
	mux.HandleFunc("POST /api/push/test", s.api(func(r *http.Request) (any, error) {
		if s.push == nil || s.push.Count() == 0 {
			return nil, errors.New("还没有设备开启推送")
		}
		go s.push.SendAll(webpush.Message{Title: "🔔 Claude Hub", Body: "锁屏通知已开启", Tag: "test"})
		return nil, nil
	}))

	// previews of a session's dev servers (see internal/preview)
	mux.HandleFunc("GET /api/sessions/{name}/ports", s.api(func(r *http.Request) (any, error) {
		name := r.PathValue("name")
		if !tmux.Exists(name) {
			return nil, errors.New("会话不存在")
		}
		ports := []preview.Port{}
		for _, p := range preview.Listening(tmux.PanePIDs()[name]) {
			if p.Port >= preview.MinPort && !s.previews.Reserved(p.Port) && !s.previews.IsPreviewPort(p.Port) {
				ports = append(ports, p)
			}
		}
		return map[string]any{"ports": ports}, nil
	}))
	mux.HandleFunc("GET /api/previews", s.api(func(r *http.Request) (any, error) { return s.previews.List(), nil }))
	mux.HandleFunc("POST /api/previews", s.api(func(r *http.Request) (any, error) {
		var body struct {
			Session string
			Port    int
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		if !tmux.Exists(body.Session) {
			return nil, errors.New("会话不存在")
		}
		return s.previews.Open(body.Session, body.Port)
	}))
	// a one-time ticket: the page opens its URL, the preview trades it for a
	// cookie of its own (the hub's token never goes to a preview)
	mux.HandleFunc("POST /api/previews/{port}/ticket", s.api(func(r *http.Request) (any, error) {
		port, _ := strconv.Atoi(r.PathValue("port"))
		u, err := s.previews.Ticket(port)
		return map[string]string{"url": u}, err
	}))
	mux.HandleFunc("DELETE /api/previews/{port}", s.api(func(r *http.Request) (any, error) {
		port, _ := strconv.Atoi(r.PathValue("port"))
		return nil, s.previews.Close(port)
	}))

	mux.HandleFunc("GET /ws/term/{name}", func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		name := r.PathValue("name")
		if !tmux.Exists(name) {
			http.Error(w, "no such session", http.StatusNotFound)
			return
		}
		release, err := term.Acquire()
		if err != nil {
			http.Error(w, err.Error(), http.StatusTooManyRequests)
			return
		}
		defer release()
		ws, err := s.up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c, _ := strconv.Atoi(r.URL.Query().Get("c"))
		rw, _ := strconv.Atoi(r.URL.Query().Get("r"))
		term.Serve(ws, name, c, rw)
	})
	mux.HandleFunc("GET /ws/events", s.events)
	mux.HandleFunc("GET /api/usage", s.api(func(r *http.Request) (any, error) { return s.usageReport(), nil }))
	mux.HandleFunc("POST /api/hook", s.api(func(r *http.Request) (any, error) {
		// only the local `claude-hub hook` client posts here
		if err := localOnly(r); err != nil {
			return nil, err
		}
		var e tmux.HookEvent
		if err := decode(r, &e); err != nil {
			return nil, err
		}
		s.mon.Hooks.Apply(e)
		s.mon.Nudge() // coalesced: a burst of hooks costs one poll
		return nil, nil
	}))
	mux.HandleFunc("POST /api/statusline", s.api(s.statusLine))

	// 一键升级: fixed actions, so the handlers never look at the request
	// (no body, query or path value reaches git or a command line)
	mux.HandleFunc("POST /api/upgrade/check", s.api(func(*http.Request) (any, error) {
		if s.upgrade == nil {
			return nil, errors.New("一键升级不可用")
		}
		st, fetched, err := s.upgrade.Check()
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": st, "fetched": fetched}, nil
	}))
	mux.HandleFunc("POST /api/upgrade", s.api(func(*http.Request) (any, error) {
		if s.upgrade == nil {
			return nil, errors.New("一键升级不可用")
		}
		return s.upgrade.Upgrade()
	}))
	mux.HandleFunc("POST /api/upgrade/dismiss", s.api(func(*http.Request) (any, error) {
		if s.upgrade == nil {
			return nil, errors.New("一键升级不可用")
		}
		return s.upgrade.Dismiss(), nil
	}))

	// poker
	mux.HandleFunc("POST /api/poker/start", s.api(func(r *http.Request) (any, error) { return nil, s.table.StartHand() }))
	mux.HandleFunc("POST /api/poker/relief", s.api(func(r *http.Request) (any, error) { return nil, s.table.Relief() }))
	mux.HandleFunc("POST /api/poker/act", s.api(func(r *http.Request) (any, error) {
		var body struct {
			Action string
			Amount int
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		return nil, s.table.Act(body.Action, body.Amount)
	}))

	// mahjong
	mux.HandleFunc("POST /api/mahjong/start", s.api(func(r *http.Request) (any, error) { return nil, s.mahjong.Start() }))
	mux.HandleFunc("POST /api/mahjong/act", s.api(func(r *http.Request) (any, error) {
		var body struct {
			Action string
			Tile   int
			Tiles  []int
			Suit   int
		}
		if err := decode(r, &body); err != nil {
			return nil, err
		}
		switch body.Action {
		case "que":
			return nil, s.mahjong.ChooseQue(body.Suit)
		case "swap":
			tiles := make([]mahjong.Tile, len(body.Tiles))
			for i, t := range body.Tiles {
				tiles[i] = mahjong.Tile(t)
			}
			return nil, s.mahjong.Swap(tiles)
		}
		return nil, s.mahjong.Act(body.Action, mahjong.Tile(body.Tile))
	}))

	// pet
	type petBody struct{ ID, Name string }
	petAction := func(fn func(b petBody) (pet.State, error)) http.HandlerFunc {
		return s.api(func(r *http.Request) (any, error) {
			var b petBody
			if err := decode(r, &b); err != nil {
				return nil, err
			}
			return fn(b)
		})
	}
	mux.HandleFunc("POST /api/pet/feed", petAction(func(b petBody) (pet.State, error) { return s.pet.Feed(b.ID) }))
	mux.HandleFunc("POST /api/pet/play", petAction(func(b petBody) (pet.State, error) { return s.pet.Play() }))
	mux.HandleFunc("POST /api/pet/pat", petAction(func(b petBody) (pet.State, error) { return s.pet.Pat(), nil }))
	mux.HandleFunc("POST /api/pet/buy", petAction(func(b petBody) (pet.State, error) { return s.pet.BuyHat(b.ID) }))
	mux.HandleFunc("POST /api/pet/wear", petAction(func(b petBody) (pet.State, error) { return s.pet.Wear(b.ID) }))
	mux.HandleFunc("POST /api/pet/rename", petAction(func(b petBody) (pet.State, error) { return s.pet.Rename(b.Name) }))
}

// locate finds a session's working directory and transcript.
func (s *server) locate(r *http.Request) (cwd, transcript string, err error) {
	cwd, transcript, ok := s.mon.Locate(r.PathValue("name"))
	if !ok {
		return "", "", errors.New("会话不存在")
	}
	if cwd == "" {
		return "", "", errors.New("不知道这个会话的工作目录")
	}
	return cwd, transcript, nil
}

func (s *server) state() map[string]any {
	return map[string]any{
		"sessions": s.mon.Sessions(),
		"poker":    s.table.View(),
		"mahjong":  s.mahjong.View(),
		"pet":      s.pet.Get(),
		"foods":    pet.Foods,
		"hats":     pet.Hats,
		"dirs":     s.dirs(),
		"tasks":    s.tasks.List(),
		"hooks":    s.hooksInfo(),
		"limits":   s.limits.Get(),
		"previews": s.previews.List(),
		"upgrade":  s.upgradeStatus(),
	}
}

func (s *server) upgradeStatus() any {
	if s.upgrade == nil {
		return nil
	}
	return s.upgrade.Status()
}

// localOnly admits only clients on this machine: the `claude-hub hook` and
// `claude-hub statusline` commands. tailscale serve also connects from
// loopback, but marks the request as forwarded.
func localOnly(r *http.Request) error {
	if !loopback(r) || r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Forwarded-Host") != "" {
		return errors.New("accepted from localhost only")
	}
	return nil
}

// statusLine takes the rate limits `claude-hub statusline` forwards. The
// status line runs after every reply, so the page hears only of changes.
func (s *server) statusLine(r *http.Request) (any, error) {
	if err := localOnly(r); err != nil {
		return nil, err
	}
	var rep limits.Report
	if err := decode(r, &rep); err != nil {
		return nil, err
	}
	changed, alerts := s.limits.Update(rep)
	if changed {
		s.hub.Publish("limits", s.limits.Get())
	}
	for _, a := range alerts {
		title, body := a.Text(time.Now())
		s.hub.Publish("limitAlert", map[string]string{"title": title, "body": body})
		select {
		case s.pushQ <- func() { s.pushNotice(title, body, "limits") }:
		default:
			log.Printf("push: queue full, dropped %q", title)
		}
	}
	return nil, nil
}

// pushNotice sends a notification that is not about one session, unless
// someone is looking at an open page (it is shown there).
func (s *server) pushNotice(title, body, tag string) {
	if s.push == nil || s.push.Count() == 0 || time.Since(time.UnixMilli(s.looked.Load())) < 45*time.Second {
		return
	}
	s.push.SendAll(webpush.Message{Title: title, Body: body, Tag: tag})
}

// usageAnswer is /api/usage: the report, and whether our status line is in
// place (the page polls this, so a change in settings.json shows up there).
type usageAnswer struct {
	usage.Report
	StatusLine bool `json:"statusLine"`
}

// usageReport is today's usage with each conversation that belongs to a
// running session named after it.
func (s *server) usageReport() usageAnswer {
	ours, _ := hooks.StatusLineInfo(hooks.SettingsPath())
	r := s.usage.Report()
	if len(r.Convs) == 0 {
		return usageAnswer{r, ours}
	}
	byID := map[string]tmux.Session{}
	for _, x := range s.mon.Sessions() {
		if x.Transcript != "" {
			byID[strings.TrimSuffix(filepath.Base(x.Transcript), ".jsonl")] = x
		}
	}
	convs := make([]usage.Conv, len(r.Convs)) // the report is shared: copy
	copy(convs, r.Convs)
	for i, c := range convs {
		if x, ok := byID[c.ID]; ok {
			convs[i].Session = x.Name
			if convs[i].Title == "" && x.Summary != nil {
				convs[i].Title = x.Summary.Title
			}
		}
	}
	r.Convs = convs
	return usageAnswer{r, ours}
}

// pushTransition sends "finished / needs you / error" to subscribed devices,
// unless someone is looking at an open page right now (it chimes there).
func (s *server) pushTransition(name, from, to string) {
	if s.push == nil || s.push.Count() == 0 || time.Since(time.UnixMilli(s.looked.Load())) < 45*time.Second {
		return
	}
	var sess tmux.Session
	for _, x := range s.mon.Sessions() {
		if x.Name == name {
			sess = x
		}
	}
	body := name
	if sess.Summary != nil && sess.Summary.Title != "" {
		body += " · " + sess.Summary.Title
	}
	m := webpush.Message{Session: name, Tag: name}
	switch {
	case from == "working" && to == "idle":
		m.Title = "✅ Claude 完成了"
		if sess.Summary != nil && sess.Summary.Last != "" {
			body += "\n" + sess.Summary.Last
		}
	case to == "waiting":
		m.Title = "❓ Claude 需要你确认"
		if sess.Prompt != nil {
			body += "\n" + sess.Prompt.Question
		} else if sess.Activity != "" {
			body += "\n" + sess.Activity
		}
	case to == "error":
		m.Title = "❌ Claude 出错了"
	default:
		return
	}
	m.Body = body
	s.push.SendAll(m)
}

func (s *server) events(w http.ResponseWriter, r *http.Request) {
	if !s.authed(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ws, err := s.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(4 << 10) // clients send nothing but pongs and "looking"
	// pings alone never fail on a vanished peer (they just sit in the kernel
	// buffer), so also require a pong: then a dead subscriber leaves in ~1 min
	ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	ws.SetPongHandler(func(string) error { return ws.SetReadDeadline(time.Now().Add(60 * time.Second)) })
	ch, cancel := s.hub.Subscribe()
	defer cancel()
	init, _ := json.Marshal(map[string]any{"type": "state", "data": s.state()})
	ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if ws.WriteMessage(websocket.TextMessage, init) != nil {
		return
	}
	// reader: detect close
	done := make(chan struct{})
	pong := make(chan struct{}, 1)
	go func() {
		defer close(done)
		for {
			_, msg, err := ws.ReadMessage()
			if err != nil {
				return
			}
			ws.SetReadDeadline(time.Now().Add(60 * time.Second))
			switch string(msg) {
			case "looking": // a visible, focused page
				s.looked.Store(time.Now().UnixMilli())
			case "ping": // the page checks the link is alive (after sleep, a network change)
				select {
				case pong <- struct{}{}:
				default:
				}
			}
		}
	}()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-done:
			return
		case b, ok := <-ch:
			ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if !ok || ws.WriteMessage(websocket.TextMessage, b) != nil {
				return
			}
		case <-pong:
			ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"pong"}`)) != nil {
				return
			}
		case <-ping.C:
			if ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second)) != nil {
				return
			}
		}
	}
}

// waitTasks answers one long poll of `claude-hub task wait`: the tasks named
// in ids, once the wait is over (all finished, or with any=1 one of them) or
// after hold seconds (at most 30), whichever comes first. With pane (the
// waiting Claude's $TMUX_PANE) that session shows as working on "等任务"
// while it is being answered.
func (s *server) waitTasks(r *http.Request) (any, error) {
	q := r.URL.Query()
	var ids []string
	for _, id := range strings.Split(q.Get("ids"), ",") {
		if id = strings.TrimSpace(id); id != "" && len(ids) < 64 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("没有要等的任务")
	}
	anyOne := q.Get("any") == "1"
	hold, _ := strconv.Atoi(q.Get("hold"))
	hold = min(max(hold, 0), 30)
	deadline := time.NewTimer(time.Duration(hold) * time.Second)
	defer deadline.Stop()
	pane := q.Get("pane")
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		changes := s.tasks.Changes()
		picked, states := pickTasks(s.tasks.List(), ids)
		if task.ValidPane(pane) {
			next := s.mon.WaitTasks(pane, waitText(states))
			if release != nil {
				release()
			}
			release = next
		}
		if task.WaitDone(states, anyOne) {
			if task.ValidPane(pane) {
				s.mon.EndWait(pane) // the client exits with this answer
			}
			return s.waitAnswer(picked, true), nil
		}
		select {
		case <-changes:
		case <-deadline.C:
			return s.waitAnswer(picked, false), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}

// pickTasks finds the tasks with these ids, in that order; one that is gone
// (its record deleted) counts as ended.
func pickTasks(all []task.Task, ids []string) ([]task.Task, []string) {
	by := map[string]task.Task{}
	for _, t := range all {
		by[t.ID] = t
	}
	var out []task.Task
	var states []string
	for _, id := range ids {
		t, ok := by[id]
		if !ok {
			t = task.Task{ID: id, State: task.Ended, Last: "（这个任务的记录已经删掉了）"}
		}
		out = append(out, t)
		states = append(states, t.State)
	}
	return out, states
}

// waitText is what a waiting session shows: "等任务：2 个在做，1 个待验收".
func waitText(states []string) string {
	n := map[string]int{}
	for _, st := range states {
		n[st]++
	}
	var parts []string
	if c := n[task.Waiting]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d 个等你确认", c))
	}
	if c := n[task.Working] + n[task.Starting]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d 个在做", c))
	}
	if c := n[task.Review] + n[task.Ended]; c > 0 {
		parts = append(parts, fmt.Sprintf("%d 个做完了", c))
	}
	return "等任务：" + strings.Join(parts, "，")
}

// waitAnswer is the reply to a wait: the tasks, and for those waiting on
// their user what the session is asking.
func (s *server) waitAnswer(list []task.Task, done bool) map[string]any {
	asks := map[string]string{}
	sessions := s.mon.Sessions()
	for _, t := range list {
		if t.State != task.Waiting {
			continue
		}
		for _, x := range sessions {
			if x.Name != t.Session {
				continue
			}
			switch {
			case x.Prompt != nil && x.Prompt.Question != "":
				asks[t.ID] = x.Prompt.Question
			case x.Activity != "":
				asks[t.ID] = x.Activity
			}
		}
	}
	return map[string]any{"done": done, "tasks": list, "asks": asks}
}

// ---- main conversations ----

// leadFlags writes the main conversation's system prompt into the data
// directory (every time, so an upgrade refreshes it) and returns what its
// claude command line gets on top of the usual.
func (s *server) leadFlags() (string, error) {
	file := s.path("lead-prompt.md")
	if err := os.WriteFile(file, []byte(task.LeadPrompt(s.exe)), 0o600); err != nil {
		return "", fmt.Errorf("写主对话的提示词：%w", err)
	}
	return task.LeadFlags(s.exe, file), nil
}

// callerInfo is what the hub knows of the session a task command came from:
// whether it is a main conversation and whether a `task next` (or `task
// wait`) of its is attached, so the command can say what to do next.
type callerInfo struct {
	Lead    bool `json:"lead"`
	Waiting bool `json:"waiting"`
}

func (s *server) paneSession(pane string) string {
	if !task.ValidPane(pane) || s.tasks.PaneSession == nil {
		return ""
	}
	return s.tasks.PaneSession(pane)
}

func (s *server) caller(pane string) callerInfo {
	name := s.paneSession(pane)
	if name == "" {
		return callerInfo{}
	}
	c := callerInfo{Waiting: s.mon.Waiters(pane) > 0}
	for _, x := range s.mon.Sessions() {
		if x.Name == name {
			c.Lead = x.Lead
		}
	}
	return c
}

// nextTasks answers one long poll of `claude-hub task next`: the results of
// the pane's session's tasks it hasn't been told yet (at once if there are
// any, or if nothing is left to wait for), else after hold seconds (at most
// 30) or as soon as one comes. The session is the pane's, never the
// client's word. While held the session shows its tasks' counts.
func (s *server) nextTasks(r *http.Request) (any, error) {
	q := r.URL.Query()
	pane := q.Get("pane")
	if !task.ValidPane(pane) {
		return nil, errors.New("task next 要在 hub 的会话里运行（缺 $TMUX_PANE）")
	}
	parent := s.paneSession(pane)
	if parent == "" {
		return nil, errors.New("找不到这个 pane 所在的会话")
	}
	hold, _ := strconv.Atoi(q.Get("hold"))
	hold = min(max(hold, 0), 30)
	deadline := time.NewTimer(time.Duration(hold) * time.Second)
	defer deadline.Stop()
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	for {
		changes := s.tasks.Changes()
		pending, live := s.tasks.Inbox(parent)
		next := s.mon.WaitTasks(pane, nextText(s.tasks.List(), parent))
		if release != nil {
			release()
		}
		release = next
		if len(pending) > 0 || live == 0 {
			s.mon.EndWait(pane) // the client exits with this answer
			return s.nextAnswer(pending, live, true), nil
		}
		select {
		case <-changes:
		case <-deadline.C:
			return s.nextAnswer(nil, live, false), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	}
}

// nextText is what a session waiting on its tasks shows, e.g.
// "等任务：2 个任务在做，1 个待验收" (a main conversation drops the prefix).
func nextText(all []task.Task, parent string) string {
	n := map[string]int{}
	for _, t := range all {
		if t.Parent != parent || !t.Live() {
			continue
		}
		switch {
		case t.State == task.Starting || t.State == task.Working:
			n["在做"]++
		case t.State == task.Waiting:
			n["在等回答"]++
		case t.State == task.Review:
			n["待验收"]++
		default:
			n["已结束"]++
		}
	}
	var parts []string
	for _, w := range []string{"在做", "在等回答", "待验收", "已结束"} {
		if c := n[w]; c > 0 {
			if len(parts) == 0 {
				parts = append(parts, fmt.Sprintf("%d 个任务%s", c, w))
			} else {
				parts = append(parts, fmt.Sprintf("%d 个%s", c, w))
			}
		}
	}
	if len(parts) == 0 {
		return "等任务"
	}
	return "等任务：" + strings.Join(parts, "，")
}

// nextAnswer is the reply to `task next`: the results (with, for a worker
// that asks, its question and numbered options) and how many other tasks
// are still live.
func (s *server) nextAnswer(pending []task.Task, live int, done bool) map[string]any {
	if pending == nil {
		pending = []task.Task{}
	}
	a := s.waitAnswer(pending, done)
	prompts := map[string]*tmux.Prompt{}
	for _, t := range pending {
		if t.State != task.Waiting {
			continue
		}
		if p := s.mon.Prompt(t.Session); p != nil {
			prompts[t.ID] = p
		}
	}
	a["prompts"] = prompts
	a["live"] = live
	return a
}

// toldTasks records results `task next` has printed: only for tasks of the
// pane's session.
func (s *server) toldTasks(r *http.Request) (any, error) {
	var body struct {
		Pane string
		Acks []task.Ack
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	parent := s.paneSession(body.Pane)
	if parent == "" {
		return nil, errors.New("找不到这个 pane 所在的会话")
	}
	return map[string]int{"told": s.tasks.Told(parent, body.Acks)}, nil
}

// answerTask picks an option of the numbered choice a task's worker has
// open (`claude-hub task answer`).
func (s *server) answerTask(r *http.Request) (any, error) {
	var body struct{ Key, Pane string }
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	var t *task.Task
	for _, x := range s.tasks.List() {
		if x.ID == id {
			x := x
			t = &x
		}
	}
	switch {
	case t == nil:
		return nil, errors.New("没有这个任务")
	case t.State == task.Ended:
		return nil, fmt.Errorf("任务 %s 已经结束了，没有问题可答", t.ID)
	}
	p := s.mon.Prompt(t.Session)
	if p == nil {
		return nil, fmt.Errorf("任务 %s 的 worker 现在没有在等选择题（%s）", t.ID, taskStateWord(t.State))
	}
	label := ""
	for _, o := range p.Options {
		if o.Key == body.Key {
			label = o.Label
		}
	}
	if err := tmux.Answer(t.Session, p, body.Key); err != nil {
		return nil, err
	}
	s.mon.Nudge()
	return map[string]any{"task": t, "label": label, "caller": s.caller(body.Pane)}, nil
}

func taskStateWord(st string) string {
	switch st {
	case task.Starting:
		return "启动中"
	case task.Working:
		return "工作中"
	case task.Waiting:
		return "在等用户，但不是选择题"
	case task.Review:
		return "待验收"
	}
	return st
}

// ---- hooks ----

func (s *server) hooksInfo() map[string]any {
	n, total := hooks.Installed(hooks.SettingsPath())
	last := s.mon.Hooks.LastEvent()
	ours, _ := hooks.StatusLineInfo(hooks.SettingsPath())
	info := map[string]any{"installed": n, "total": total, "statusLine": ours}
	if !last.IsZero() {
		info["lastEvent"] = last.Unix()
	}
	return info
}

func hooksCmd(args []string) {
	path := hooks.SettingsPath()
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "install":
		cmd, err := hooks.Command()
		if err != nil {
			log.Fatal(err)
		}
		scmd, err := hooks.StatusCommand()
		if err != nil {
			log.Fatal(err)
		}
		backup, status, err := hooks.InstallAll(path, cmd, scmd, hooks.RecordPath(hooks.DataDir()))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("已在 %s 安装 Claude Hub hooks（%d 个事件）\n命令：%s\n", path, len(hooks.Events), cmd)
		fmt.Println(status + "（订阅账号的 5 小时 / 每周额度从这里读）")
		if backup != "" {
			fmt.Printf("原文件备份：%s\n", backup)
		}
		exe, err := hooks.Executable()
		if err != nil {
			log.Fatal(err)
		}
		msg, err := hooks.InstallCommand(hooks.CommandPath(path), exe)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(msg)
		fmt.Println("新开的 Claude 会话立即生效；已在运行的会话需要重启 claude 才会加载。")
	case "uninstall":
		backup, status, err := hooks.UninstallAll(path, hooks.RecordPath(hooks.DataDir()))
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("已从 %s 移除 Claude Hub hooks（其他设置未动）\n", path)
		if status != "" {
			fmt.Println(status)
		}
		if backup != "" {
			fmt.Printf("原文件备份：%s\n", backup)
		}
		msg, err := hooks.UninstallCommand(hooks.CommandPath(path))
		if err != nil {
			log.Fatal(err)
		}
		if msg != "" {
			fmt.Println(msg)
		}
	case "status":
		n, total := hooks.Installed(path)
		fmt.Printf("%s: Claude Hub hooks %d/%d\n", path, n, total)
		switch ours, other := hooks.StatusLineInfo(path); {
		case ours:
			prev := hooks.PreviousStatusLine(path, hooks.RecordPath(hooks.DataDir()))
			if prev == "" {
				prev = "无"
			}
			fmt.Printf("状态栏：已接入，额度会显示在用量页（原来的状态栏：%s）\n", prev)
		case other != "":
			if r := []rune(other); len(r) > 60 { // another tool's command can be thousands of characters
				other = string(r[:60]) + "…"
			}
			fmt.Printf("状态栏：现在是别的命令（%s），额度不会更新；hooks install 会接入并照常显示它\n", other)
		default:
			fmt.Println("状态栏：没接入，额度不会更新（hooks install 会接入）")
		}
		if cp := hooks.CommandPath(path); hooks.CommandInstalled(cp) {
			fmt.Printf("%s: /dispatch 已安装\n", cp)
		} else {
			fmt.Printf("%s: /dispatch 没装（hooks install 会装上）\n", cp)
		}
	default:
		fmt.Println("用法: claude-hub hooks install|uninstall|status")
		os.Exit(2)
	}
}

// ---- uploads ----

var unsafeChars = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)

func (s *server) upload(r *http.Request) (any, error) {
	name := r.PathValue("name")
	if !tmux.Exists(name) {
		return nil, errors.New("会话不存在")
	}
	r.Body = http.MaxBytesReader(nil, r.Body, 30<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		return nil, fmt.Errorf("上传失败（最大 30MB）: %w", err)
	}
	defer r.MultipartForm.RemoveAll()
	var paths []string
	ok := false
	defer func() { // all or nothing: never leave half a batch on disk
		if !ok {
			for _, p := range paths {
				os.Remove(p)
			}
		}
	}()
	stamp := time.Now().Format("0102-150405.000")
	for i, fh := range r.MultipartForm.File["file"] {
		f, err := fh.Open()
		if err != nil {
			return nil, err
		}
		head := make([]byte, 512)
		n, _ := io.ReadFull(f, head)
		ext := uploadExt(fh.Filename)
		switch http.DetectContentType(head[:n]) {
		case "image/png":
			ext = ".png"
		case "image/jpeg":
			ext = ".jpg"
		case "image/gif":
			ext = ".gif"
		case "image/webp":
			ext = ".webp"
		}
		base := strings.TrimSuffix(filepath.Base(fh.Filename), filepath.Ext(fh.Filename))
		base = strings.Trim(unsafeChars.ReplaceAllString(base, "-"), "-.")
		if base == "" || base == "image" || len(base) > 40 {
			base = "img"
		}
		dir := filepath.Join(s.dataDir, "uploads", tmux.SanitizeName(name))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			f.Close()
			return nil, err
		}
		// the index keeps names apart: iOS calls every photo image.jpeg
		dst := filepath.Join(dir, fmt.Sprintf("%s-%d-%s%s", stamp, i+1, base, ext))
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			f.Close()
			return nil, err
		}
		_, err = io.Copy(out, io.MultiReader(strings.NewReader(string(head[:n])), f))
		out.Close()
		f.Close()
		if err != nil {
			return nil, err
		}
		paths = append(paths, dst)
	}
	if len(paths) == 0 {
		return nil, errors.New("没有文件")
	}
	if err := tmux.Paste(name, strings.Join(paths, " ")+" "); err != nil {
		return nil, err
	}
	ok = true
	return map[string]any{"paths": paths}, nil
}

// uploadExt is a file's extension made safe to paste as part of a path:
// lowercase letters and digits only, short, or none at all.
func uploadExt(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if len(ext) < 2 || len(ext) > 10 {
		return ""
	}
	for _, c := range ext[1:] {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return ""
		}
	}
	return ext
}

// uploadMaxAge is how long pasted files are kept. Claude reads an image when
// the message is sent, so old ones are only clutter on the disk.
const uploadMaxAge = 14 * 24 * time.Hour

// pruneUploads deletes uploads older than maxAge and folders left empty
// (closed sessions).
func pruneUploads(root string, maxAge time.Duration) {
	dirs, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(root, d.Name())
		files, _ := os.ReadDir(dir)
		left := len(files)
		for _, f := range files {
			if info, err := f.Info(); err == nil && info.Mode().IsRegular() && info.ModTime().Before(cutoff) {
				if os.Remove(filepath.Join(dir, f.Name())) == nil {
					left--
				}
			}
		}
		if left == 0 {
			os.Remove(dir)
		}
	}
}

// claudeConfigFile is Claude Code's own config (trusted directories):
// $CLAUDE_CONFIG_DIR/.claude.json or ~/.claude.json.
func claudeConfigFile() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, ".claude.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude.json")
}

// ---- recent directories ----

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

func (s *server) rememberDir(dir string) {
	if dir == "" {
		return
	}
	s.dirsMu.Lock()
	defer s.dirsMu.Unlock()
	var dirs []string
	store.Load(s.path("dirs.json"), &dirs)
	out := []string{dir}
	for _, d := range dirs {
		if d != dir && len(out) < 12 {
			out = append(out, d)
		}
	}
	logErr(store.Save(s.path("dirs.json"), out))
}

// dirs suggests working directories: recent ones, then those of live sessions.
func (s *server) dirs() []string {
	var dirs []string
	s.dirsMu.Lock()
	store.Load(s.path("dirs.json"), &dirs)
	s.dirsMu.Unlock()
	seen := map[string]bool{}
	var out []string
	add := func(d string) {
		if d != "" && !seen[d] {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, d := range dirs {
		add(d)
	}
	for _, ss := range s.mon.Sessions() {
		add(ss.Path)
	}
	home, _ := os.UserHomeDir()
	add(home)
	return out
}
