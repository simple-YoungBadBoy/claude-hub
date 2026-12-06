package tmux

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// fakeProcs stands in for /proc: pid → parent and start time.
type fakeProc struct {
	ppid  int
	start string
}

type fakeProcs map[int]fakeProc

func (f fakeProcs) stat(pid int) (int, string, bool) {
	p, ok := f[pid]
	return p.ppid, p.start, ok
}

type procEnv struct {
	t      *testing.T
	config string
	procs  fakeProcs
}

func newProcEnv(t *testing.T) *procEnv {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config) // never the real ~/.claude
	os.MkdirAll(filepath.Join(config, "sessions"), 0o700)
	return &procEnv{t: t, config: config, procs: fakeProcs{}}
}

func (e *procEnv) monitor() *Monitor {
	m := NewMonitor()
	m.procs.proc = e.procs.stat
	return m
}

// transcript writes a conversation of cwd titled title, modified at mod.
func (e *procEnv) transcript(cwd, id, title string, mod time.Time) string {
	dir := ProjectDir(filepath.Join(e.config, "projects"), cwd)
	os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, id+".jsonl")
	body := fmt.Sprintf(`{"type":"ai-title","aiTitle":%q}`+"\n"+`{"type":"assistant","message":{"content":[{"type":"text","text":"reply of %s"}],"usage":{"input_tokens":%d}}}`+"\n", title, title, 1000+len(title))
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
	os.Chtimes(p, mod, mod)
	return p
}

// record writes what Claude Code keeps for a running process.
func (e *procEnv) record(pid int, id, cwd, start string) {
	body := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"procStart":%q,"kind":"interactive","future":{"x":1}}`, pid, id, cwd, start)
	e.raw(pid, body)
}

func (e *procEnv) raw(pid int, body string) {
	if err := os.WriteFile(filepath.Join(e.config, "sessions", fmt.Sprintf("%d.json", pid)), []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func uuid(n int) string { return fmt.Sprintf("%08x-0000-4000-8000-000000000000", n) }

func title(s Session) string {
	if s.Summary == nil {
		return ""
	}
	return s.Summary.Title
}

// Sessions in one directory each show their own conversation, found through
// the records of their claude processes, even though the newest transcript
// of that directory belongs to only one of them (or none).
func TestRecordsTellSessionsInOneDirApart(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	now := time.Now()
	ta := e.transcript(dir, uuid(1), "task A", now.Add(-time.Hour))
	tb := e.transcript(dir, uuid(2), "task B", now.Add(-time.Minute))
	e.transcript(dir, uuid(3), "outside", now) // newest: a claude outside tmux
	// a: claude is the pane's process; b: claude runs under the pane's shell
	e.procs[100] = fakeProc{1, "500"}
	e.procs[200] = fakeProc{1, "600"}
	e.procs[201] = fakeProc{200, "601"}
	e.procs[300] = fakeProc{1, "700"}
	e.record(100, uuid(1), dir, "500")
	e.record(201, uuid(2), dir, "601")
	e.record(300, uuid(3), dir, "700")

	m := e.monitor()
	list := []Session{
		{Name: "a", Claude: true, Path: dir, PaneID: "%1", PanePID: 100},
		{Name: "b", Claude: true, Path: dir, PaneID: "%2", PanePID: 200},
	}
	m.summarize(list, now)
	if title(list[0]) != "task A" || list[0].Transcript != ta || !list[0].Exact {
		t.Fatalf("a: %+v %+v", list[0], list[0].Summary)
	}
	if title(list[1]) != "task B" || list[1].Transcript != tb || list[1].Summary.Last != "reply of task B" {
		t.Fatalf("b: %+v %+v", list[1], list[1].Summary)
	}
	if list[1].Context == nil || list[1].Context.Tokens != 1006 {
		t.Fatalf("b context %+v", list[1].Context)
	}
	m.sessions = list
	if _, tr, _ := m.Locate("a"); tr != ta {
		t.Fatalf("Locate(a) = %q", tr)
	}
	if open := m.OpenTranscripts(); open[ta] != "a" || open[tb] != "b" {
		t.Fatalf("open transcripts %v", open)
	}

	// /clear: the record names a new conversation, not written yet. No
	// summary rather than the old one or a guess.
	e.record(100, uuid(4), dir, "500")
	m.summarize(list, now.Add(procRescan+time.Second))
	if list[0].Summary != nil || list[0].Transcript != filepath.Join(ProjectDir(ProjectsDir(), dir), uuid(4)+".jsonl") {
		t.Fatalf("after /clear: %+v %+v", list[0], list[0].Summary)
	}
}

// Without records, two sessions in one directory can't be told apart: no
// summary and no conversation for either, rather than the same one twice.
func TestAmbiguousDirShowsNothing(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	e.transcript(dir, uuid(1), "only one of them", time.Now())
	m := e.monitor()
	list := []Session{
		{Name: "a", Claude: true, Path: dir, PanePID: 100},
		{Name: "b", Claude: true, Path: dir, PanePID: 200},
		{Name: "sh", Path: dir, PanePID: 300}, // not claude: doesn't count
	}
	m.summarize(list, time.Now())
	for _, s := range list {
		if s.Summary != nil || s.Transcript != "" {
			t.Fatalf("%s: %+v %+v", s.Name, s, s.Summary)
		}
	}
	m.sessions = list
	if _, tr, ok := m.Locate("a"); !ok || tr != "" {
		t.Fatalf("Locate = %q %v", tr, ok)
	}
}

// One session alone in its directory still gets the newest transcript as a
// guess, unless a live claude process is known to be in that one.
func TestSingleSessionGuess(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	now := time.Now()
	e.transcript(dir, uuid(1), "older", now.Add(-time.Hour))
	newest := e.transcript(dir, uuid(2), "newest", now)
	m := e.monitor()
	list := []Session{{Name: "a", Claude: true, Path: dir, PanePID: 100}}
	m.summarize(list, now)
	if title(list[0]) != "newest" || list[0].Transcript != newest || list[0].Exact {
		t.Fatalf("guess: %+v %+v", list[0], list[0].Summary)
	}
	m.sessions = list
	if open := m.OpenTranscripts(); len(open) != 0 {
		t.Fatalf("a guess counted as open: %v", open)
	}

	// a claude outside tmux turns out to be in the newest conversation
	e.procs[900] = fakeProc{1, "9"}
	e.record(900, uuid(2), dir, "9")
	m.summarize(list, now.Add(procRescan+time.Second))
	if list[0].Summary != nil || list[0].Transcript != "" {
		t.Fatalf("guessed another process's conversation: %+v", list[0].Summary)
	}
}

// Records that are malformed, stale (the pid now belongs to another
// process, or the process is gone), or for another directory are ignored.
func TestBadRecordsIgnored(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	now := time.Now()
	e.transcript(dir, uuid(1), "not mine", now.Add(-time.Hour))
	e.transcript(dir, uuid(2), "newest", now)
	e.procs[100] = fakeProc{1, "500"}
	m := e.monitor()
	list := []Session{{Name: "a", Claude: true, Path: dir, PanePID: 100}}
	for _, rec := range []string{
		`{"pid":100,"sessionId":"` + uuid(1) + `","cwd":"` + dir + `","procStart":"499"}`, // pid reused
		`{"pid":100,"sessionId":"` + uuid(1) + `","cwd":"/elsewhere"}`,                    // another cwd
		`{"pid":101,"sessionId":"` + uuid(1) + `","cwd":"` + dir + `"}`,                   // another pid
		`{"pid":100,"sessionId":"../../etc/passwd","cwd":"` + dir + `"}`,                  // not an id
		`{"pid":100,"sessionId":"` + uuid(1) + `","cwd":"relative"}`,
		`{"pid":100,"sessionId":`, // truncated
		``,
		`[1,2]`,
	} {
		e.raw(100, rec)
		now = now.Add(procRescan + time.Second)
		m.summarize(list, now)
		if title(list[0]) != "newest" || list[0].Exact {
			t.Fatalf("record %s: %+v %+v", rec, list[0], list[0].Summary)
		}
	}
	// the process is gone: its leftover record says nothing
	delete(e.procs, 100)
	e.record(100, uuid(1), dir, "500")
	m.summarize(list, now.Add(procRescan+time.Second))
	if title(list[0]) != "newest" || list[0].Exact {
		t.Fatalf("dead record used: %+v", list[0].Summary)
	}
}

// Hooks know best; a record disagreeing with them doesn't matter.
func TestHookTranscriptWins(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	now := time.Now()
	hooked := e.transcript(dir, uuid(1), "from hooks", now.Add(-time.Hour))
	e.transcript(dir, uuid(2), "from record", now)
	e.procs[100] = fakeProc{1, "500"}
	e.record(100, uuid(2), dir, "500")
	m := e.monitor()
	m.Hooks = NewHookTracker()
	m.Hooks.Apply(HookEvent{Pane: "%1", Event: "Stop", Session: uuid(1), Transcript: hooked})
	m.Hooks.resolve("%1", "idle") // reads the summary, as poll does
	list := []Session{{Name: "a", Claude: true, Path: dir, PaneID: "%1", PanePID: 100, Hooked: true}}
	m.summarize(list, now)
	if title(list[0]) != "from hooks" || list[0].Transcript != hooked {
		t.Fatalf("%+v %+v", list[0], list[0].Summary)
	}
}

// Polls come every second: between rescans, records cost one stat of the
// directory, and a transcript is parsed again only when it changed.
func TestRecordsCachedBetweenPolls(t *testing.T) {
	e := newProcEnv(t)
	dir := "/work/proj"
	now := time.Now()
	e.transcript(dir, uuid(1), "task", now)
	e.procs[100] = fakeProc{1, "500"}
	e.record(100, uuid(1), dir, "500")
	calls := 0
	m := e.monitor()
	m.procs.proc = func(pid int) (int, string, bool) { calls++; return e.procs.stat(pid) }
	list := []Session{{Name: "a", Claude: true, Path: dir, PanePID: 100}}
	m.summarize(list, now)
	first := calls
	if first == 0 || title(list[0]) != "task" {
		t.Fatalf("first poll: calls %d, %+v", calls, list[0].Summary)
	}
	for i := 1; i < 5; i++ {
		m.summarize(list, now.Add(time.Duration(i)*time.Second))
	}
	if calls != first || title(list[0]) != "task" {
		t.Fatalf("records rescanned between polls: %d calls after %d", calls, first)
	}
	m.summarize(list, now.Add(procRescan+time.Second))
	if calls == first {
		t.Fatal("never rescanned")
	}
}

func TestProcStat(t *testing.T) {
	ppid, start, ok := procStat(os.Getpid())
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc")
	}
	if !ok || ppid != os.Getppid() || start == "" {
		t.Fatalf("procStat = %d %q %v", ppid, start, ok)
	}
}
