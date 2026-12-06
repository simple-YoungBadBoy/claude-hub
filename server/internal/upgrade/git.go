package upgrade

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

// gitTimeout caps local git calls; fetchTimeout the one that goes online.
const (
	gitTimeout   = 10 * time.Second
	fetchTimeout = 90 * time.Second
)

// git runs git in dir with a timeout and capped output. Repository config
// that would run programs (fsmonitor, hooks, pagers, external diff) is
// switched off and nothing may prompt for input.
func git(timeout time.Duration, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	base := []string{"-C", dir,
		"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		"-c", "core.hooksPath=/dev/null", "-c", "diff.external=",
		"-c", "core.pager=cat", "-c", "color.ui=false"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.WaitDelay = time.Second
	cmd.Stdin = nil
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_PAGER=cat", "LC_ALL=C", "GIT_ASKPASS=true", "SSH_ASKPASS=true")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		// ssh would otherwise ask about an unknown host key or a passphrase
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	var out, errb capped
	out.n, errb.n = 256<<10, 4<<10
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.b.String())
		if ctx.Err() != nil {
			msg = "git " + args[0] + " 超时"
		} else if msg == "" {
			msg = err.Error()
		}
		return out.b.String(), errors.New(msg)
	}
	return out.b.String(), nil
}

func gitLocal(dir string, args ...string) (string, error) { return git(gitTimeout, dir, args...) }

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

var (
	shaRe    = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	remoteRe = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)
	// git describe --tags --always --dirty: v0.1.0-12-gabc1234[-dirty]
	describeRe = regexp.MustCompile(`-g([0-9a-f]{7,40})(-dirty)?$`)
	tagRe      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	abbrevRe   = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// FindRepo finds the git checkout a binary at exe was built in: the layout
// is <repo>/bin/claude-hub, and it counts only with <repo>/.git and
// <repo>/deploy/install.sh. reason says why not.
func FindRepo(exe string) (repo, reason string) {
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	dir := filepath.Dir(exe)
	if filepath.Base(dir) != "bin" {
		return "", "不是从 git 仓库部署的（程序不在 <仓库>/bin/ 里），不能一键升级"
	}
	return CheckRepo(filepath.Dir(dir))
}

// CheckRepo accepts repo when it has .git and deploy/install.sh.
func CheckRepo(repo string) (string, string) {
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		return "", "不是从 git 仓库部署的（" + repo + " 没有 .git），不能一键升级"
	}
	if st, err := os.Stat(filepath.Join(repo, "deploy", "install.sh")); err != nil || st.IsDir() {
		return "", "不是从 git 仓库部署的（" + repo + " 没有 deploy/install.sh），不能一键升级"
	}
	return repo, ""
}

// Commit is one commit the checkout is behind by.
type Commit struct {
	Hash    string `json:"hash"` // abbreviated
	Subject string `json:"subject"`
}

// Facts is what git says about the checkout.
type Facts struct {
	Branch      string   `json:"branch,omitempty"`
	Upstream    string   `json:"upstream,omitempty"` // e.g. origin/main
	Head        string   `json:"head,omitempty"`     // full hash
	UpstreamSHA string   `json:"-"`
	Behind      int      `json:"behind"`
	Ahead       int      `json:"ahead"`
	Dirty       bool     `json:"dirty"`
	Commits     []Commit `json:"commits,omitempty"` // newest first, at most maxCommits
	Tag         string   `json:"tag,omitempty"`     // the newest tag among them
	Err         string   `json:"-"`                 // the checkout couldn't be read
}

const maxCommits = 20

// readFacts reads the checkout's state without going online.
func readFacts(repo string) Facts {
	var f Facts
	head, err := gitLocal(repo, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	if err != nil {
		f.Err = "读不了仓库：" + err.Error()
		return f
	}
	f.Head = strings.TrimSpace(head)
	if b, err := gitLocal(repo, "symbolic-ref", "-q", "--short", "HEAD"); err == nil {
		f.Branch = strings.TrimSpace(b)
	}
	if out, err := gitLocal(repo, "status", "--porcelain=v1", "-z", "--untracked-files=no"); err == nil {
		f.Dirty = strings.TrimSpace(out) != ""
	} else {
		f.Dirty = true // unknown: don't pretend it is clean
	}
	if f.Branch == "" {
		return f
	}
	up, err := gitLocal(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		return f
	}
	sha, err := gitLocal(repo, "rev-parse", "--verify", "-q", "@{upstream}^{commit}")
	if err != nil || !shaRe.MatchString(strings.TrimSpace(sha)) {
		return f
	}
	f.Upstream, f.UpstreamSHA = strings.TrimSpace(up), strings.TrimSpace(sha)
	if out, err := gitLocal(repo, "rev-list", "--left-right", "--count", "HEAD..."+f.UpstreamSHA); err == nil {
		if p := strings.Fields(out); len(p) == 2 {
			f.Ahead, _ = strconv.Atoi(p[0])
			f.Behind, _ = strconv.Atoi(p[1])
		}
	}
	if f.Behind > 0 {
		out, _ := gitLocal(repo, "log", "--no-decorate", "--format=%h%x00%s", "-n", strconv.Itoa(maxCommits), "HEAD.."+f.UpstreamSHA)
		for _, l := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if h, s, ok := strings.Cut(l, "\x00"); ok {
				f.Commits = append(f.Commits, Commit{Hash: h, Subject: clip(s, 200)})
			}
		}
		if out, err := gitLocal(repo, "tag", "--list", "--merged", f.UpstreamSHA, "--no-merged", "HEAD", "--sort=-creatordate"); err == nil {
			if l := strings.SplitN(strings.TrimSpace(out), "\n", 2); l[0] != "" {
				f.Tag = clip(l[0], 80)
			}
		}
	}
	return f
}

// fetch updates the branch's upstream from its remote.
func fetch(repo, branch string) error {
	remote, err := gitLocal(repo, "config", "--get", "branch."+branch+".remote")
	remote = strings.TrimSpace(remote)
	if err != nil || remote == "" {
		return errors.New("当前分支没有上游")
	}
	if remote == "." {
		return nil // the upstream is a local branch: nothing to fetch
	}
	if !remoteRe.MatchString(remote) {
		return errors.New("上游的远程名不寻常（" + clip(remote, 40) + "），不去联网检查")
	}
	if _, err := git(fetchTimeout, repo, "fetch", "--quiet", "--no-write-fetch-head", "--", remote); err != nil {
		return errors.New("git fetch 失败：" + clip(err.Error(), 300))
	}
	return nil
}

// resolveCommit turns what the build recorded (a full or abbreviated hash,
// or else the `git describe` version) into a full commit hash of repo, or "".
func resolveCommit(repo, commit, version string) string {
	try := func(ref string) string {
		out, err := gitLocal(repo, "rev-parse", "--verify", "-q", ref+"^{commit}")
		if s := strings.TrimSpace(out); err == nil && shaRe.MatchString(s) {
			return s
		}
		return ""
	}
	if abbrevRe.MatchString(commit) {
		if c := try(commit); c != "" {
			return c
		}
		if shaRe.MatchString(commit) {
			return commit // built from a commit this checkout no longer has
		}
	}
	if m := describeRe.FindStringSubmatch(version); m != nil {
		return try(m[1])
	}
	v := strings.TrimSuffix(version, "-dirty")
	if tagRe.MatchString(v) && v != "dev" {
		return try("refs/tags/" + v)
	}
	return ""
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
