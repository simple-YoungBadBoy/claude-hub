// Package taskcli is `claude-hub task`: the command line a Claude (or a
// person) uses to dispatch requirements as hub tasks, wait for them and read
// the results. It only talks to the hub's HTTP API on this machine, with the
// token from the data directory, like the hook client; it never runs tmux or
// git itself.
package taskcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"claudehub/internal/hooks"
	"claudehub/internal/task"
)

// Exit codes.
const (
	exitOK      = 0
	exitErr     = 1
	exitUsage   = 2
	exitTimeout = 3
)

// CLI is one invocation. Main fills it from the environment; tests set the
// fields directly.
type CLI struct {
	URL   string // the hub, e.g. http://127.0.0.1:7788
	Data  string // data directory (the token is read from it when needed)
	Token string // set by tests instead of Data
	Pane  string // $TMUX_PANE of the caller ("" outside tmux)
	Cwd   string
	Exe   string // this binary, for the commands it prints
	In    io.Reader
	Out   io.Writer
	Err   io.Writer
	HTTP  *http.Client
	Now   func() time.Time
	Sleep func(time.Duration)
	// Hold is how long one wait request may be held by the hub.
	Hold time.Duration
}

// Main runs `claude-hub task <args>` and returns the exit code.
func Main(args []string) int {
	c := &CLI{
		URL: os.Getenv("CLAUDE_HUB_URL"), Data: os.Getenv("CLAUDE_HUB_DATA"), Pane: os.Getenv("TMUX_PANE"),
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
	}
	if c.URL == "" {
		c.URL = "http://127.0.0.1:7788"
	}
	if c.Data == "" {
		c.Data = hooks.DefaultDataDir()
	}
	c.Cwd, _ = os.Getwd()
	if exe, err := os.Executable(); err == nil {
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			exe = r
		}
		c.Exe = exe
	}
	return c.Run(args)
}

func (c *CLI) defaults() {
	if c.HTTP == nil {
		c.HTTP = &http.Client{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = time.Sleep
	}
	if c.Hold == 0 {
		c.Hold = 25 * time.Second
	}
	if c.Exe == "" {
		c.Exe = "claude-hub"
	}
	if c.In == nil {
		c.In = strings.NewReader("")
	}
}

// Run dispatches a subcommand.
func (c *CLI) Run(args []string) int {
	c.defaults()
	if len(args) == 0 {
		fmt.Fprint(c.Err, mainHelp(c.Exe))
		return exitUsage
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "-h", "--help", "-help", "help":
		fmt.Fprint(c.Out, mainHelp(c.Exe))
		return exitOK
	case "new":
		err = c.cmdNew(rest)
	case "list", "ls":
		err = c.cmdList(rest)
	case "show":
		err = c.cmdShow(rest)
	case "wait":
		err = c.cmdWait(rest)
	case "next":
		err = c.cmdNext(rest)
	case "answer":
		err = c.cmdAnswer(rest)
	case "send":
		err = c.cmdSend(rest)
	case "finish":
		err = c.cmdFinish(rest)
	default:
		fmt.Fprintf(c.Err, "没有子命令 %q。\n\n%s", cmd, mainHelp(c.Exe))
		return exitUsage
	}
	var ex exitError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &ex):
		if ex.msg != "" {
			fmt.Fprintln(c.Err, ex.msg)
		}
		return ex.code
	}
	fmt.Fprintln(c.Err, "错误："+err.Error())
	return exitErr
}

// exitError carries a specific exit code.
type exitError struct {
	code int
	msg  string
}

func (e exitError) Error() string { return e.msg }

func usageErr(format string, a ...any) error {
	return exitError{exitUsage, "用法错误：" + fmt.Sprintf(format, a...) + "（--help 看用法）"}
}

// ---- flags ----

// strs is a repeatable string flag.
type strs []string

func (s *strs) String() string     { return strings.Join(*s, ",") }
func (s *strs) Set(v string) error { *s = append(*s, v); return nil }

// newFlags makes a quiet flag set: parse prints our own help and errors.
func (c *CLI) newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	return fs
}

// parse parses flags anywhere among the arguments (a Claude writes
// `new "text" --model haiku` as often as the other way round); "--" ends
// them. It returns the positional arguments.
func (c *CLI) parse(fs *flag.FlagSet, help string, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				fmt.Fprint(c.Out, help)
				return nil, flag.ErrHelp
			}
			return nil, usageErr("%s", strings.TrimPrefix(err.Error(), "flag provided but not defined: "))
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// ---- talking to the hub ----

// hubDown is a failure to reach the hub at all (worth retrying in wait).
type hubDown struct{ err error }

func (e hubDown) Error() string { return e.err.Error() }

func (c *CLI) token() (string, error) {
	if c.Token != "" {
		return c.Token, nil
	}
	b, err := os.ReadFile(filepath.Join(c.Data, "token"))
	if err != nil {
		return "", fmt.Errorf("读不到 hub 的 token（%v）。claude-hub 是否装在这台机器上？可以用 CLAUDE_HUB_DATA 指定数据目录", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// base checks the hub address: this machine only.
func (c *CLI) base() (string, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("CLAUDE_HUB_URL 不对：%q", c.URL)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return "", fmt.Errorf("只连本机的 hub（127.0.0.1），不连 %s", host)
	}
	return strings.TrimRight(c.URL, "/"), nil
}

// call does one API request; out receives the JSON answer.
func (c *CLI) call(method, path string, body, out any, timeout time.Duration) error {
	base, err := c.base()
	if err != nil {
		return err
	}
	tok, err := c.token()
	if err != nil {
		return err
	}
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-Hub", "1")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := *c.HTTP
	client.Timeout = timeout
	resp, err := client.Do(req)
	if err != nil {
		return hubDown{fmt.Errorf("连不上 hub（%s）：%v。hub 在运行吗？（systemctl --user status claude-hub）", base, err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return hubDown{fmt.Errorf("hub 的回答没读完：%v", err)}
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error string }
		if json.Unmarshal(raw, &e) == nil && e.Error != "" {
			if resp.StatusCode == http.StatusUnauthorized {
				return errors.New("hub 不认这个 token（" + e.Error + "）")
			}
			return errors.New(e.Error)
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusBadGateway {
			return hubDown{fmt.Errorf("hub 回答 %s", resp.Status)}
		}
		return fmt.Errorf("hub 回答 %s", resp.Status)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("看不懂 hub 的回答：%v", err)
		}
	}
	return nil
}

const callTimeout = 30 * time.Second

func (c *CLI) tasks() ([]task.Task, error) {
	var r struct{ Tasks []task.Task }
	if err := c.call("GET", "/api/tasks", nil, &r, callTimeout); err != nil {
		return nil, err
	}
	return r.Tasks, nil
}

// find resolves an id or a unique prefix of one.
func find(list []task.Task, id string) (task.Task, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return task.Task{}, usageErr("缺任务 ID")
	}
	var hits []task.Task
	for _, t := range list {
		if t.ID == id {
			return t, nil
		}
		if strings.HasPrefix(t.ID, id) {
			hits = append(hits, t)
		}
	}
	switch len(hits) {
	case 0:
		return task.Task{}, fmt.Errorf("没有任务 %s（task list --all 看全部）", id)
	case 1:
		return hits[0], nil
	}
	ids := make([]string, len(hits))
	for i, t := range hits {
		ids[i] = t.ID
	}
	return task.Task{}, fmt.Errorf("%s 对应好几个任务：%s。多写几位", id, strings.Join(ids, "、"))
}

// ProjectDir is the project a directory belongs to: inside a Claude Code
// worktree (<repo>/.claude/worktrees/<name>) that is the repository; the hub
// finds the top level of anything else.
func ProjectDir(dir string) string {
	dir = filepath.Clean(dir)
	sep := string(filepath.Separator)
	mark := sep + filepath.Join(".claude", "worktrees") + sep
	if i := strings.Index(dir+sep, mark); i > 0 {
		return dir[:i]
	}
	return dir
}

func (c *CLI) project(flagDir string) string {
	d := flagDir
	if d == "" {
		d = c.Cwd
	} else if !filepath.IsAbs(d) && !strings.HasPrefix(d, "~") {
		d = filepath.Join(c.Cwd, d)
	}
	if strings.HasPrefix(d, "~") {
		return d // the hub expands it
	}
	return ProjectDir(d)
}

func (c *CLI) pane() string {
	if task.ValidPane(c.Pane) {
		return c.Pane
	}
	return ""
}

func (c *CLI) printJSON(v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = c.Out.Write(append(b, '\n'))
	return err
}

func shellArg(s string) string { return task.ShellArg(s) }

// ---- new ----

func (c *CLI) cmdNew(args []string) error {
	fs := c.newFlags("new")
	dir := fs.String("dir", "", "")
	noWT := fs.Bool("no-worktree", false, "")
	model := fs.String("model", "", "")
	asJSON := fs.Bool("json", false, "")
	var files strs
	fs.Var(&files, "file", "")
	pos, err := c.parse(fs, newHelp(c.Exe), args)
	if err != nil {
		return err
	}
	var texts []string
	stdin := false
	readIn := func() error {
		if stdin {
			return usageErr("标准输入只能用一次")
		}
		stdin = true
		b, err := io.ReadAll(io.LimitReader(c.In, 1<<20))
		if err != nil {
			return fmt.Errorf("读标准输入：%v", err)
		}
		texts = append(texts, string(b))
		return nil
	}
	for _, f := range files {
		if f == "-" {
			if err := readIn(); err != nil {
				return err
			}
			continue
		}
		if !filepath.IsAbs(f) {
			f = filepath.Join(c.Cwd, f)
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("读需求文件：%v", err)
		}
		texts = append(texts, string(b))
	}
	for _, p := range pos {
		if p == "-" {
			if err := readIn(); err != nil {
				return err
			}
			continue
		}
		texts = append(texts, p)
	}
	n := 0
	for _, t := range texts {
		if strings.TrimSpace(t) != "" {
			n++
		}
	}
	if n == 0 {
		return usageErr("先写需求：每个参数一个任务，或 --file 文件 / - 从标准输入读")
	}
	req := map[string]any{"dir": c.project(*dir), "texts": texts, "model": *model}
	if *noWT {
		req["worktree"] = false
	}
	if p := c.pane(); p != "" {
		req["pane"] = p
	}
	var r struct {
		Tasks  []task.Task
		Caller caller
	}
	if err := c.call("POST", "/api/tasks", req, &r, 2*time.Minute); err != nil {
		if strings.Contains(err.Error(), "派出了") {
			return fmt.Errorf("%v（task list 看已经派出的）", err)
		}
		return err
	}
	if *asJSON {
		return c.printJSON(r.Tasks)
	}
	if len(r.Tasks) == 0 {
		return errors.New("hub 没有派出任务")
	}
	fmt.Fprintf(c.Out, "派出了 %d 个任务（项目 %s）：\n", len(r.Tasks), r.Tasks[0].Dir)
	ids := make([]string, len(r.Tasks))
	for i, t := range r.Tasks {
		ids[i] = t.ID
		where := "不用 worktree，直接在项目目录里改"
		if t.Branch != "" {
			where = "分支 " + t.Branch
		}
		fmt.Fprintf(c.Out, "  %s  会话 %s  %s  %s\n", t.ID, t.Session, where, t.Title)
	}
	if r.Tasks[0].Parent != "" {
		fmt.Fprintf(c.Out, "它们记在会话 %s 名下，用户在 hub 的总览和侧栏里能看到、打开每一个。\n", r.Tasks[0].Parent)
	} else {
		fmt.Fprintln(c.Out, "用户在 hub 的总览和侧栏里能看到、打开每一个。")
	}
	if r.Caller.Lead {
		fmt.Fprintln(c.Out)
		c.leadNext(r.Caller)
		return nil
	}
	fmt.Fprintln(c.Out, "\n下一步：在后台运行这条命令（Bash 工具的 run_in_background），然后结束这一轮。任务都做完时它会退出，你会被自动唤醒并看到结果：")
	fmt.Fprintf(c.Out, "  %s task wait %s\n", shellArg(c.Exe), strings.Join(ids, " "))
	return nil
}

// caller is what the hub knows of the session a command came from.
type caller struct {
	Lead    bool // a main conversation
	Waiting bool // a task next (or wait) of it is attached
}

// leadNext tells a main conversation what to do after handing out work.
func (c *CLI) leadNext(k caller) {
	if k.Waiting {
		fmt.Fprintln(c.Out, "下一步：后台已经有一个 task next 在等结果，不用再起。直接结束这一轮，有结果时你会被唤醒。")
		return
	}
	fmt.Fprintln(c.Out, "下一步：用 Bash 的 run_in_background 运行下面这条命令，然后结束这一轮。任何一个任务有结果（做完了、在问问题、结束了）它就退出，你会被唤醒：")
	fmt.Fprintf(c.Out, "  %s task next\n", shellArg(c.Exe))
}

// callerInfo asks the hub about the calling session (zero outside tmux or
// when the hub can't tell).
func (c *CLI) callerInfo() caller {
	var k caller
	if p := c.pane(); p != "" {
		c.call("GET", "/api/tasks/caller?"+url.Values{"pane": {p}}.Encode(), nil, &k, callTimeout)
	}
	return k
}

// ---- list / show ----

var stateText = map[string]string{
	task.Starting: "启动中", task.Working: "工作中", task.Waiting: "等用户确认", task.Review: "待验收", task.Ended: "已结束",
}

func gitLine(t task.Task) string {
	g := t.Git
	if g == nil || !g.Exists {
		return ""
	}
	return fmt.Sprintf("改了 %d 个文件 · 领先 %d 个提交", g.Dirty, g.Ahead)
}

func (c *CLI) cmdList(args []string) error {
	fs := c.newFlags("list")
	dir := fs.String("dir", "", "")
	all := fs.Bool("all", false, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, listHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("list 不要参数：%s", strings.Join(pos, " "))
	}
	list, err := c.tasks()
	if err != nil {
		return err
	}
	proj := ""
	if *dir != "" {
		proj = c.project(*dir)
	}
	var out []task.Task
	for _, t := range list {
		if (*all || t.State != task.Ended) && (proj == "" || t.Dir == proj) {
			out = append(out, t)
		}
	}
	if *asJSON {
		if out == nil {
			out = []task.Task{}
		}
		return c.printJSON(out)
	}
	if len(out) == 0 {
		if *all {
			fmt.Fprintln(c.Out, "没有任务")
		} else {
			fmt.Fprintln(c.Out, "没有进行中的任务（--all 连已结束的一起看）")
		}
		return nil
	}
	for _, t := range out {
		parts := []string{t.ID, stateText[t.State]}
		if t.Branch != "" {
			parts = append(parts, t.Branch)
		}
		if g := gitLine(t); g != "" {
			parts = append(parts, g)
		}
		if proj == "" {
			parts = append(parts, filepath.Base(t.Dir))
		}
		parts = append(parts, t.Title)
		fmt.Fprintln(c.Out, strings.Join(parts, "  "))
	}
	return nil
}

func (c *CLI) cmdShow(args []string) error {
	fs := c.newFlags("show")
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, showHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr("show 要一个任务 ID")
	}
	list, err := c.tasks()
	if err != nil {
		return err
	}
	t, err := find(list, pos[0])
	if err != nil {
		return err
	}
	if *asJSON {
		return c.printJSON(t)
	}
	c.describe(t, "", true)
	return nil
}

func indent(s, pre string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pre + l
	}
	return strings.Join(lines, "\n")
}

// describe prints a task: in full (show) or short (wait); ask is what a
// waiting worker asks its user.
func (c *CLI) describe(t task.Task, ask string, full bool) {
	w := c.Out
	fmt.Fprintf(w, "── %s · %s · %s\n", t.ID, stateText[t.State], t.Title)
	if t.Session != "" {
		s := "   会话 " + t.Session
		if t.State != task.Ended {
			s += "（普通的 Claude 会话，用户能在 hub 里打开）"
		}
		if t.Parent != "" && full {
			s += " · 由 " + t.Parent + " 派出"
		}
		fmt.Fprintln(w, s)
	}
	if full {
		fmt.Fprintf(w, "   项目 %s\n", t.Dir)
		if t.Model != "" {
			fmt.Fprintf(w, "   模型 %s\n", t.Model)
		}
		fmt.Fprintf(w, "   派出 %s", time.Unix(t.Created, 0).Format("2006-01-02 15:04"))
		if t.Ended != 0 {
			fmt.Fprintf(w, " · 结束 %s", time.Unix(t.Ended, 0).Format("2006-01-02 15:04"))
		}
		fmt.Fprintln(w)
	}
	if t.WorktreePath != "" {
		var parts []string
		if t.Branch != "" {
			b := "分支 " + t.Branch
			if t.Git != nil && t.Git.Base != "" {
				b += "（主分支 " + t.Git.Base + "）"
			}
			if t.BranchGone {
				b += "（已删除）"
			}
			parts = append(parts, b)
		}
		if g := gitLine(t); g != "" {
			parts = append(parts, g)
		}
		if len(parts) > 0 {
			fmt.Fprintln(w, "   "+strings.Join(parts, " · "))
		}
		if t.Removed {
			fmt.Fprintf(w, "   worktree %s（已删除）\n", t.WorktreePath)
		} else {
			fmt.Fprintf(w, "   worktree %s\n", t.WorktreePath)
		}
	} else if full {
		fmt.Fprintln(w, "   没用 worktree：直接在项目目录里改")
	}
	if ask != "" {
		fmt.Fprintf(w, "   在等用户回答：%s（要用户在 hub 里回答）\n", ask)
	}
	if full {
		fmt.Fprintln(w, "   需求：")
		fmt.Fprintln(w, indent(t.Text, "     "))
	}
	if last := strings.TrimSpace(t.Last); last != "" {
		fmt.Fprintln(w, "   最后的话：")
		fmt.Fprintln(w, indent(last, "     "))
	} else if full || t.State != task.Ended {
		fmt.Fprintln(w, "   最后的话：（还没有）")
	}
}

// ---- wait ----

type waitReply struct {
	Done  bool
	Tasks []task.Task
	Asks  map[string]string
}

func (c *CLI) cmdWait(args []string) error {
	fs := c.newFlags("wait")
	anyOne := fs.Bool("any", false, "")
	timeout := fs.Duration("timeout", 6*time.Hour, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, waitHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) == 0 {
		return usageErr("wait 要至少一个任务 ID")
	}
	if *timeout <= 0 {
		return usageErr("--timeout 要大于 0")
	}
	deadline := c.Now().Add(*timeout)
	warned := false
	retry := func(err error) bool {
		var down hubDown
		if !errors.As(err, &down) || !c.Now().Before(deadline) {
			return false
		}
		if !warned {
			warned = true
			fmt.Fprintf(c.Err, "%v\n继续重试，直到 hub 回来或等够 %s\n", err, *timeout)
		}
		c.Sleep(min(3*time.Second, deadline.Sub(c.Now())))
		return true
	}
	// the ids, resolved once (the hub may be restarting: retry)
	var ids []string
	for ids == nil {
		list, err := c.tasks()
		if err != nil {
			if retry(err) {
				continue
			}
			var down hubDown
			if errors.As(err, &down) {
				return exitError{exitTimeout, fmt.Sprintf("等了 %s，hub 一直连不上：%v", *timeout, err)}
			}
			return err
		}
		ids = []string{}
		for _, p := range pos {
			t, err := find(list, p)
			if err != nil {
				return err
			}
			ids = append(ids, t.ID)
		}
	}
	q := url.Values{"ids": {strings.Join(ids, ",")}}
	if *anyOne {
		q.Set("any", "1")
	}
	if p := c.pane(); p != "" {
		q.Set("pane", p)
	}
	var last *waitReply
	for {
		left := deadline.Sub(c.Now())
		if left <= 0 {
			break
		}
		hold := min(c.Hold, left)
		q.Set("hold", fmt.Sprint(max(int(hold.Round(time.Second)/time.Second), 1)))
		var r waitReply
		err := c.call("GET", "/api/tasks/wait?"+q.Encode(), nil, &r, hold+20*time.Second)
		if err != nil {
			if retry(err) {
				continue
			}
			return err
		}
		if warned {
			fmt.Fprintln(c.Err, "hub 连上了，继续等")
			warned = false
		}
		last = &r
		if r.Done {
			if *asJSON {
				return c.printJSON(r)
			}
			c.waitReport(r, *anyOne, "")
			return nil
		}
	}
	if last == nil {
		return exitError{exitTimeout, fmt.Sprintf("等了 %s，hub 一直连不上", *timeout)}
	}
	if *asJSON {
		c.printJSON(last)
		return exitError{exitTimeout, ""}
	}
	c.waitReport(*last, *anyOne, fmt.Sprintf("等了 %s，还没做完（退出码 3）。", *timeout))
	return exitError{exitTimeout, ""}
}

func (c *CLI) waitReport(r waitReply, anyOne bool, timedOut string) {
	done, waiting := 0, 0
	for _, t := range r.Tasks {
		if task.Finished(t.State) {
			done++
		} else if t.State == task.Waiting {
			waiting++
		}
	}
	switch {
	case timedOut != "":
		fmt.Fprintf(c.Out, "%s%d 个做完了，%d 个还在做", timedOut, done, len(r.Tasks)-done-waiting)
		if waiting > 0 {
			fmt.Fprintf(c.Out, "，%d 个在等用户回答问题", waiting)
		}
		fmt.Fprintln(c.Out, "：")
	case len(r.Tasks) == 1:
		fmt.Fprintln(c.Out, "任务做完了：")
	case anyOne && done < len(r.Tasks):
		fmt.Fprintf(c.Out, "%d 个任务里有 %d 个做完了：\n", len(r.Tasks), done)
	default:
		fmt.Fprintf(c.Out, "%d 个任务都做完了：\n", len(r.Tasks))
	}
	for _, t := range r.Tasks {
		c.describe(t, r.Asks[t.ID], false)
	}
	fmt.Fprintf(c.Out, "\n完整记录：%s task show ID。在 worktree 里看改动（git log / git diff 主分支...分支）后再告诉用户结果。\n", shellArg(c.Exe))
}

// ---- next ----

// prompt is a worker's open numbered choice.
type prompt struct {
	Question string
	Options  []struct{ Key, Label string }
}

type nextReply struct {
	Done    bool
	Tasks   []task.Task
	Asks    map[string]string
	Prompts map[string]*prompt
	Live    int
}

var eventText = map[string]string{task.Review: "做完了", task.Waiting: "在问问题", task.Ended: "已结束"}

func (c *CLI) cmdNext(args []string) error {
	fs := c.newFlags("next")
	timeout := fs.Duration("timeout", 24*time.Hour, "")
	asJSON := fs.Bool("json", false, "")
	pos, err := c.parse(fs, nextHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return usageErr("next 不要参数：%s（等某个任务用 task wait ID）", strings.Join(pos, " "))
	}
	if *timeout <= 0 {
		return usageErr("--timeout 要大于 0")
	}
	pane := c.pane()
	if pane == "" {
		return usageErr("task next 等的是你这个会话派出的任务，要在 hub 的会话里运行（需要 $TMUX_PANE）。在别处等某个任务用 %s task wait ID", shellArg(c.Exe))
	}
	deadline := c.Now().Add(*timeout)
	warned := false
	retry := func(err error) bool {
		var down hubDown
		if !errors.As(err, &down) || !c.Now().Before(deadline) {
			return false
		}
		if !warned {
			warned = true
			fmt.Fprintf(c.Err, "%v\n继续重试，直到 hub 回来或等够 %s\n", err, *timeout)
		}
		c.Sleep(min(3*time.Second, deadline.Sub(c.Now())))
		return true
	}
	q := url.Values{"pane": {pane}}
	var last *nextReply
	for {
		left := deadline.Sub(c.Now())
		if left <= 0 {
			break
		}
		hold := min(c.Hold, left)
		q.Set("hold", fmt.Sprint(max(int(hold.Round(time.Second)/time.Second), 1)))
		var r nextReply
		if err := c.call("GET", "/api/tasks/next?"+q.Encode(), nil, &r, hold+20*time.Second); err != nil {
			if retry(err) {
				continue
			}
			return err
		}
		if warned {
			fmt.Fprintln(c.Err, "hub 连上了，继续等")
			warned = false
		}
		last = &r
		if !r.Done {
			continue
		}
		if *asJSON {
			c.printJSON(r)
		} else {
			c.nextReport(r)
		}
		// printed: now the hub may stop reporting them (at least once)
		if len(r.Tasks) > 0 {
			acks := make([]task.Ack, len(r.Tasks))
			for i, t := range r.Tasks {
				acks[i] = task.Ack{ID: t.ID, Rev: t.Rev}
			}
			for {
				err := c.call("POST", "/api/tasks/told", map[string]any{"pane": pane, "acks": acks}, nil, callTimeout)
				if err == nil {
					break
				}
				if !retry(err) {
					fmt.Fprintf(c.Err, "没能告诉 hub 这些结果已经看过（%v），下次 task next 可能再报一遍\n", err)
					break
				}
			}
		}
		return nil
	}
	if last == nil {
		return exitError{exitTimeout, fmt.Sprintf("等了 %s，hub 一直连不上", *timeout)}
	}
	if *asJSON {
		c.printJSON(last)
		return exitError{exitTimeout, ""}
	}
	fmt.Fprintf(c.Out, "等了 %s，还没有任务出结果（退出码 3）：%d 个任务还没做完。要接着等就再在后台运行 %s task next。\n", *timeout, last.Live, shellArg(c.Exe))
	return exitError{exitTimeout, ""}
}

func (c *CLI) nextReport(r nextReply) {
	w := c.Out
	if len(r.Tasks) == 0 {
		fmt.Fprintln(w, "你名下没有在做的任务，没有什么可等的，不用再运行 task next。")
		return
	}
	if len(r.Tasks) == 1 {
		fmt.Fprintln(w, "任务有结果了：")
	} else {
		fmt.Fprintf(w, "%d 个任务有结果了：\n", len(r.Tasks))
	}
	for _, t := range r.Tasks {
		c.printEvent(t, r.Asks[t.ID], r.Prompts[t.ID])
	}
	fmt.Fprintln(w)
	if r.Live > 0 {
		fmt.Fprintf(w, "还有 %d 个任务没出结果（在做，或在等回答）。处理完上面这些，再用 Bash 的 run_in_background 运行 %s task next，然后结束这一轮。\n", r.Live, shellArg(c.Exe))
	} else {
		fmt.Fprintln(w, "没有别的任务在做了，处理完上面这些不用再等。")
	}
}

// printEvent prints one result of task next.
func (c *CLI) printEvent(t task.Task, ask string, p *prompt) {
	w := c.Out
	fmt.Fprintf(w, "── %s · %s · %s\n", t.ID, eventText[t.State], t.Title)
	parts := []string{"会话 " + t.Session}
	if t.Branch != "" {
		parts = append(parts, "分支 "+t.Branch)
	}
	if g := gitLine(t); g != "" {
		parts = append(parts, g)
	}
	fmt.Fprintln(w, "   "+strings.Join(parts, " · "))
	if t.WorktreePath != "" && !t.Removed {
		fmt.Fprintf(w, "   worktree %s\n", t.WorktreePath)
	}
	if t.State == task.Waiting {
		switch {
		case p != nil && len(p.Options) > 0:
			fmt.Fprintf(w, "   问题：%s\n", p.Question)
			for _, o := range p.Options {
				fmt.Fprintf(w, "     %s. %s\n", o.Key, o.Label)
			}
			fmt.Fprintf(w, "   回答：%s task answer %s 编号（答案能从用户的话或项目约定里得出才代答；要权限的确认交给用户）\n", shellArg(c.Exe), t.ID)
		case ask != "":
			fmt.Fprintf(w, "   在等用户：%s（不是选择题：请用户在 hub 里打开会话 %s 处理）\n", ask, t.Session)
		default:
			fmt.Fprintf(w, "   在等用户（请用户在 hub 里打开会话 %s 看看）\n", t.Session)
		}
	}
	if last := strings.TrimSpace(t.Last); last != "" {
		fmt.Fprintln(w, "   最后的话：")
		fmt.Fprintln(w, indent(last, "     "))
	}
}

// ---- send / finish ----

func (c *CLI) cmdSend(args []string) error {
	fs := c.newFlags("send")
	pos, err := c.parse(fs, sendHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usageErr("send 要任务 ID 和要发的话")
	}
	text := strings.Join(pos[1:], " ")
	if len(pos) == 2 && pos[1] == "-" {
		b, err := io.ReadAll(io.LimitReader(c.In, 1<<20))
		if err != nil {
			return fmt.Errorf("读标准输入：%v", err)
		}
		text = string(b)
	}
	if strings.TrimSpace(text) == "" {
		return usageErr("要发的话是空的")
	}
	list, err := c.tasks()
	if err != nil {
		return err
	}
	t, err := find(list, pos[0])
	if err != nil {
		return err
	}
	switch t.State {
	case task.Ended:
		return fmt.Errorf("任务 %s 已经结束了，会话关了，发不了", t.ID)
	case task.Waiting:
		return fmt.Errorf("任务 %s 的 worker 正在等用户回答问题，现在发的话会被当成回答。选择题用 %s task answer %s 编号 回答（task show 看问题），否则请让用户在 hub 里打开会话 %s 回答", t.ID, shellArg(c.Exe), t.ID, t.Session)
	}
	if err := c.call("POST", "/api/sessions/"+url.PathEscape(t.Session)+"/send", map[string]string{"text": text}, nil, callTimeout); err != nil {
		return err
	}
	if k := c.callerInfo(); k.Lead {
		fmt.Fprintf(c.Out, "已发给任务 %s（会话 %s）。\n", t.ID, t.Session)
		c.leadNext(k)
		return nil
	}
	fmt.Fprintf(c.Out, "已发给任务 %s（会话 %s）。等它做完：%s task wait %s\n", t.ID, t.Session, shellArg(c.Exe), t.ID)
	return nil
}

// ---- answer ----

func (c *CLI) cmdAnswer(args []string) error {
	fs := c.newFlags("answer")
	pos, err := c.parse(fs, answerHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usageErr("answer 要任务 ID 和选项编号")
	}
	key := strings.TrimSpace(pos[1])
	if len(key) != 1 || key[0] < '1' || key[0] > '9' {
		return usageErr("选项编号是 1 到 9 的一个数字：%q", pos[1])
	}
	list, err := c.tasks()
	if err != nil {
		return err
	}
	t, err := find(list, pos[0])
	if err != nil {
		return err
	}
	var r struct {
		Label  string
		Caller caller
	}
	if err := c.call("POST", "/api/tasks/"+url.PathEscape(t.ID)+"/answer", map[string]string{"key": key, "pane": c.pane()}, &r, callTimeout); err != nil {
		return err
	}
	picked := key
	if r.Label != "" {
		picked += "（" + r.Label + "）"
	}
	fmt.Fprintf(c.Out, "已回答任务 %s：选了 %s。\n", t.ID, picked)
	if r.Caller.Lead {
		c.leadNext(r.Caller)
		return nil
	}
	fmt.Fprintf(c.Out, "等它做完：%s task wait %s\n", shellArg(c.Exe), t.ID)
	return nil
}

func (c *CLI) cmdFinish(args []string) error {
	fs := c.newFlags("finish")
	keep := fs.Bool("keep", false, "")
	pos, err := c.parse(fs, finishHelp(c.Exe), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usageErr("finish 要一个任务 ID")
	}
	list, err := c.tasks()
	if err != nil {
		return err
	}
	t, err := find(list, pos[0])
	if err != nil {
		return err
	}
	var r struct {
		Task  *task.Task
		Notes []string
	}
	if err := c.call("POST", "/api/tasks/"+url.PathEscape(t.ID)+"/finish", map[string]bool{"clean": !*keep}, &r, 2*time.Minute); err != nil {
		return err
	}
	switch {
	case *keep && t.WorktreePath != "" && !t.Removed:
		fmt.Fprintf(c.Out, "任务 %s 结束了：会话已关，worktree 和分支留着（%s）\n", t.ID, t.WorktreePath)
	case *keep || t.WorktreePath == "":
		fmt.Fprintf(c.Out, "任务 %s 结束了：会话已关\n", t.ID)
	case len(r.Notes) == 0:
		fmt.Fprintf(c.Out, "任务 %s 结束了：会话已关，worktree 和分支已删除\n", t.ID)
	default:
		fmt.Fprintf(c.Out, "任务 %s 结束了，会话已关，但 git 没有删掉全部：\n", t.ID)
		for _, n := range r.Notes {
			fmt.Fprintln(c.Out, "  "+n)
		}
	}
	return nil
}
