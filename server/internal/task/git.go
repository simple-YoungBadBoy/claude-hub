package task

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// git runs git in dir with a timeout and capped output. Repository config
// that would run programs (fsmonitor, hooks, pagers, external diff) is
// switched off: the repository is the user's, the hub only reads it and
// removes what it created.
func git(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base := []string{"-C", dir,
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.hooksPath=/dev/null", "-c", "diff.external=",
		"-c", "core.pager=cat", "-c", "color.ui=false"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.WaitDelay = time.Second
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "LC_ALL=C")
	var out, errb capped
	out.n, errb.n = 256<<10, 4<<10
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.b.String())
		if msg == "" {
			msg = err.Error()
		}
		return out.b.String(), errors.New(msg)
	}
	return out.b.String(), nil
}

// capped keeps the first n bytes written to it.
type capped struct {
	b bytes.Buffer
	n int
}

func (c *capped) Write(p []byte) (int, error) {
	if k := min(len(p), c.n-c.b.Len()); k > 0 {
		c.b.Write(p[:k])
	}
	return len(p), nil
}

// Project is what the composer needs to know about a directory.
type Project struct {
	Dir  string `json:"dir"`            // the main checkout (repository top level) or the directory itself
	Repo bool   `json:"repo"`           // a git repository with at least one commit
	From string `json:"from,omitempty"` // the ref a worktree's new branch starts from
}

// Inspect finds the repository containing dir.
func Inspect(dir string) Project {
	p := Project{Dir: dir}
	top, err := git(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return p
	}
	if _, err := git(dir, "rev-parse", "--verify", "-q", "HEAD"); err != nil {
		return p // no commits: nothing to branch from
	}
	p.Dir, p.Repo = filepath.Clean(strings.TrimSpace(top)), true
	// Claude Code branches from the remote's default branch when there is one
	if ref, err := git(p.Dir, "symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil && strings.TrimSpace(ref) != "" {
		p.From = strings.TrimSpace(ref)
	} else if b, err := git(p.Dir, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
		p.From = strings.TrimSpace(b)
	} else {
		p.From = "HEAD"
	}
	return p
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	wordRe   = regexp.MustCompile(`[A-Za-z0-9]+`)
	branchRe = regexp.MustCompile(`^worktree-[a-z0-9][a-z0-9-]{0,40}$`)
)

// ValidName reports whether a worktree name is one the hub could have made.
func ValidName(n string) bool { return nameRe.MatchString(n) }

// baseName derives a worktree name from the ASCII words of a title, or from
// the task id when it has none.
func baseName(title, id string) string {
	var b strings.Builder
	for _, w := range wordRe.FindAllString(title, -1) {
		w = strings.ToLower(w)
		if b.Len()+len(w)+1 > 30 {
			break
		}
		if b.Len() > 0 {
			b.WriteByte('-')
		}
		b.WriteString(w)
	}
	if b.Len() < 3 {
		id = strings.ToLower(id)
		if len(id) > 6 {
			id = id[:6]
		}
		return "task-" + id
	}
	return b.String()
}

// uniqueName makes base unique: not taken (by another task of this call, an
// existing worktree folder or a branch of either naming scheme).
func uniqueName(base string, taken func(string) bool) string {
	n := base
	for i := 2; taken(n) || !ValidName(n); i++ {
		suffix := "-" + strconv.Itoa(i)
		b := base
		if len(b)+len(suffix) > 41 {
			b = strings.TrimRight(b[:41-len(suffix)], "-")
		}
		n = b + suffix
		if i > 999 {
			break
		}
	}
	return n
}

// nameTaken reports whether a worktree name collides with what exists in repo.
func nameTaken(repo, n string) bool {
	if _, err := os.Lstat(filepath.Join(repo, ".claude", "worktrees", n)); err == nil {
		return true
	}
	for _, ref := range []string{"refs/heads/worktree-" + n, "refs/heads/" + n} {
		if _, err := git(repo, "rev-parse", "--verify", "-q", ref); err == nil {
			return true
		}
	}
	out, _ := git(repo, "worktree", "list", "--porcelain")
	for _, l := range strings.Split(out, "\n") {
		if p, ok := strings.CutPrefix(l, "worktree "); ok && filepath.Base(p) == n {
			return true
		}
	}
	return false
}

// ignoreWorktrees keeps the main checkout's changes view clean: Claude Code
// puts worktrees in <repo>/.claude/worktrees/, which git would list as
// untracked. A line in the repository's own .git/info/exclude (never
// committed) hides them; added once, only when they aren't ignored already.
func ignoreWorktrees(repo string) error {
	if _, err := git(repo, "check-ignore", "-q", ".claude/worktrees/x"); err == nil {
		return nil
	}
	common, err := git(repo, "rev-parse", "--git-common-dir")
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(common)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(repo, dir)
	}
	path := filepath.Join(dir, "info", "exclude")
	const line = "/.claude/worktrees/"
	if b, err := os.ReadFile(path); err == nil {
		for _, l := range strings.Split(string(b), "\n") {
			if strings.TrimSpace(l) == line {
				return nil
			}
		}
		if len(b) > 0 && b[len(b)-1] != '\n' {
			return appendFile(path, "\n# Claude Hub: Claude Code worktrees\n"+line+"\n")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return appendFile(path, "# Claude Hub: Claude Code worktrees\n"+line+"\n")
}

func appendFile(path, s string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(s)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Facts is what git says about a task's worktree.
type Facts struct {
	Exists bool   `json:"exists"`           // the worktree folder is still there
	Branch string `json:"branch,omitempty"` // checked out in the worktree
	Base   string `json:"base,omitempty"`   // checked out in the main checkout
	Dirty  int    `json:"dirty"`            // files with uncommitted changes
	Ahead  int    `json:"ahead"`            // commits not in Base
	Clean  bool   `json:"clean"`            // nothing left to merge
	At     int64  `json:"at"`               // unix seconds
}

// readFacts asks git about the worktree at wt of the repository at repo.
func readFacts(repo, wt string) Facts {
	f := Facts{At: time.Now().Unix()}
	if st, err := os.Stat(wt); err != nil || !st.IsDir() {
		return f
	}
	f.Exists = true
	if b, err := git(wt, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
		f.Branch = strings.TrimSpace(b)
	}
	if out, err := git(wt, "status", "--porcelain=v1", "-z", "--untracked-files=all"); err == nil {
		f.Dirty = countStatus(out)
	}
	baseRef := ""
	if b, err := git(repo, "symbolic-ref", "-q", "--short", "HEAD"); err == nil && strings.TrimSpace(b) != "" {
		f.Base = strings.TrimSpace(b)
		baseRef = "refs/heads/" + f.Base
	} else if b, err := git(repo, "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		f.Base, baseRef = "HEAD", strings.TrimSpace(b) // detached: its commit
	}
	if baseRef != "" {
		if b, err := git(wt, "rev-list", "--count", baseRef+"..HEAD"); err == nil {
			f.Ahead, _ = strconv.Atoi(strings.TrimSpace(b))
		}
	}
	f.Clean = f.Dirty == 0 && f.Ahead == 0
	return f
}

// countStatus counts the entries of `git status --porcelain=v1 -z`.
func countStatus(out string) int {
	parts := strings.Split(out, "\x00")
	n := 0
	for i := 0; i < len(parts); i++ {
		p := parts[i]
		if len(p) < 4 {
			continue
		}
		n++
		if p[0] == 'R' || p[0] == 'C' {
			i++ // the original path
		}
	}
	return n
}

// worktreeEntry is one block of `git worktree list --porcelain`.
type worktreeEntry struct {
	path, branch, lock string
	locked             bool
}

func listWorktrees(repo string) ([]worktreeEntry, error) {
	out, err := git(repo, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var list []worktreeEntry
	var cur *worktreeEntry
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(l, "worktree "):
			list = append(list, worktreeEntry{path: strings.TrimPrefix(l, "worktree ")})
			cur = &list[len(list)-1]
		case cur == nil:
		case strings.HasPrefix(l, "branch "):
			cur.branch = strings.TrimPrefix(strings.TrimPrefix(l, "branch "), "refs/heads/")
		case l == "locked":
			cur.locked = true
		case strings.HasPrefix(l, "locked "):
			cur.locked, cur.lock = true, strings.TrimPrefix(l, "locked ")
		}
	}
	return list, nil
}

func samePath(a, b string) bool {
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 != nil || err2 != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// lockRe is the lock reason Claude Code leaves on a worktree it runs in.
var lockRe = regexp.MustCompile(`^claude session \S+ \(pid (\d+) start (\d+)\)$`)

// Proc is where /proc is; tests point it elsewhere.
var Proc = "/proc"

// lockHolderAlive reports whether the Claude process named in a lock reason
// still runs (same pid and start time, so a reused pid doesn't count).
func lockHolderAlive(reason string) (alive, ours bool) {
	m := lockRe.FindStringSubmatch(strings.TrimSpace(reason))
	if m == nil {
		return false, false
	}
	stat, err := os.ReadFile(filepath.Join(Proc, m[1], "stat"))
	if err != nil {
		return false, true
	}
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return false, true
	}
	f := strings.Fields(string(stat[i+1:]))
	// fields after "(comm)": state is f[0], starttime is field 22 of stat
	if len(f) > 19 && f[19] == m[2] && f[0] != "Z" {
		return true, true
	}
	return false, true
}
