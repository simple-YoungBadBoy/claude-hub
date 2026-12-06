package tmux

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ConfigDir is $CLAUDE_CONFIG_DIR or ~/.claude.
func ConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// procRecords reads the small record Claude Code keeps per running process
// in <config dir>/sessions/<pid>.json. It names the conversation the process
// is in (and follows /clear and --resume), so a pane's claude process tells
// which transcript is its own. The format is undocumented: it is only a
// hint, and anything unexpected makes a record count as absent.
//
// Not safe for concurrent use: the monitor calls it with pollMu held.
type procRecords struct {
	dirKey string    // the sessions directory's mtime at the last scan
	looked time.Time // last scan
	files  map[int]*procFile
	// proc reads a process's parent and start time (/proc/<pid>/stat);
	// ok=false when unknown (process gone, or no /proc).
	proc func(pid int) (ppid int, start string, ok bool)
}

type procFile struct {
	rec   *procRecord
	chain []int // the process and its ancestors, nearest first (nil: unknown)
	live  bool  // the process exists and its start time matches the record
}

type procRecord struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	CWD       string `json:"cwd"`
	ProcStart any    `json:"procStart"` // a string today; a number would do too
}

// procRescan is how often the records are re-read even if the directory
// looks unchanged (a record rewritten in place keeps the directory's mtime).
const procRescan = 10 * time.Second

func newProcRecords() *procRecords {
	return &procRecords{files: map[int]*procFile{}, proc: procStat}
}

// refresh rescans the records when the directory changed or procRescan has
// passed. Cheap otherwise: one stat of the directory. A scan re-reads every
// record (a few small files): a rewrite can keep a record's size and mtime.
func (p *procRecords) refresh(now time.Time) {
	dir := filepath.Join(ConfigDir(), "sessions")
	key := ""
	if fi, err := os.Stat(dir); err == nil {
		key = fi.ModTime().String()
	}
	if key == p.dirKey && now.Sub(p.looked) < procRescan {
		return
	}
	p.dirKey, p.looked = key, now
	ents, _ := os.ReadDir(dir)
	seen := map[int]bool{}
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".json")
		pid, err := strconv.Atoi(name)
		if !ok || err != nil || pid <= 0 || !e.Type().IsRegular() {
			continue
		}
		seen[pid] = true
		f := &procFile{rec: readProcRecord(filepath.Join(dir, e.Name()), pid)}
		// the process may have ended and its pid been reused: check each scan
		if f.rec != nil {
			f.chain, f.live = p.ancestry(pid, f.rec)
		}
		p.files[pid] = f
	}
	for pid := range p.files {
		if !seen[pid] {
			delete(p.files, pid)
		}
	}
}

// readProcRecord parses one record; nil if it is unusable.
func readProcRecord(path string, pid int) *procRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64*1024))
	if err != nil {
		return nil
	}
	var r procRecord
	if json.Unmarshal(data, &r) != nil || r.PID != pid || !SessionID.MatchString(r.SessionID) || !filepath.IsAbs(r.CWD) {
		return nil
	}
	r.CWD = filepath.Clean(r.CWD)
	return &r
}

// ancestry is the process chain of a record's pid. live=false when the
// process has gone or is another one than the record was written by.
func (p *procRecords) ancestry(pid int, r *procRecord) (chain []int, live bool) {
	ppid, start, ok := p.proc(pid)
	if !ok {
		return nil, false
	}
	want := ""
	switch v := r.ProcStart.(type) {
	case string:
		want = v
	case float64:
		want = strconv.FormatFloat(v, 'f', -1, 64)
	}
	if want != "" && start != "" && want != start {
		return nil, false // pid reused by a later process
	}
	chain = []int{pid}
	for i := 0; i < 16 && ppid > 1; i++ {
		chain = append(chain, ppid)
		if ppid, _, ok = p.proc(ppid); !ok {
			break
		}
	}
	return chain, true
}

// transcript is the conversation of the claude process running in a pane
// whose process is panePID and whose cwd is cwd. ok=false: no usable record.
// The transcript may not exist yet (a new conversation writes it with its
// first prompt).
func (p *procRecords) transcript(panePID int, cwd string) (path string, ok bool) {
	if panePID <= 0 {
		return "", false
	}
	cwd = filepath.Clean(cwd)
	best := -1
	for _, f := range p.files {
		if !f.live || f.rec.CWD != cwd {
			continue
		}
		// nearest to the pane wins: a `claude -p` that this claude runs
		// has a record too, further down the same chain
		for i, pid := range f.chain {
			if pid == panePID && (best < 0 || i < best) {
				best, path = i, filepath.Join(ProjectDir(ProjectsDir(), f.rec.CWD), f.rec.SessionID+".jsonl")
			}
		}
	}
	return path, best >= 0
}

// known is every transcript a live claude process is in, tmux or not.
func (p *procRecords) known(out map[string]bool) {
	for _, f := range p.files {
		if f.live {
			out[filepath.Join(ProjectDir(ProjectsDir(), f.rec.CWD), f.rec.SessionID+".jsonl")] = true
		}
	}
}

// procStat reads a process's parent pid and start time (clock ticks since
// boot, what Claude Code records as procStart) from /proc.
func procStat(pid int) (ppid int, start string, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, "", false
	}
	// "pid (comm) state ppid …": comm may hold spaces and parentheses
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, "", false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 20 {
		return 0, "", false
	}
	ppid, err = strconv.Atoi(f[1])
	if err != nil {
		return 0, "", false
	}
	return ppid, f[19], true
}
