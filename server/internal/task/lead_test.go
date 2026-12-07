package task

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"claudehub/internal/tmux"
)

func TestLeadPromptNamesThisBinary(t *testing.T) {
	p := LeadPrompt("/opt/hub/bin/claude-hub")
	if strings.Contains(p, "HUB") || !strings.Contains(p, "/opt/hub/bin/claude-hub task next") || !strings.Contains(p, "主对话") {
		t.Fatalf("prompt:\n%s", p)
	}
	if q := LeadPrompt("/opt/my hub/claude-hub"); !strings.Contains(q, `'/opt/my hub/claude-hub' task next`) {
		t.Fatalf("a path with a space is quoted:\n%s", q)
	}
}

// The lead's command line, run by a shell as tmux does: the prompt comes
// from the file as one argument, every rule is its own argument, answer is
// not among them, and --allowedTools comes last.
func TestLeadFlags(t *testing.T) {
	dir := t.TempDir()
	got := filepath.Join(dir, "args")
	fake := filepath.Join(dir, "claude")
	os.WriteFile(fake, []byte("#!/bin/sh\nfor a; do printf '%s\\n--\\n' \"$a\" >> \""+got+"\"; done\n"), 0o755)
	file := filepath.Join(dir, "it's here", "lead.md")
	os.MkdirAll(filepath.Dir(file), 0o700)
	prompt := LeadPrompt("/opt/hub/bin/claude-hub")
	os.WriteFile(file, []byte(prompt), 0o600)
	line := fake + " --resume abc" + LeadFlags("/opt/hub/bin/claude-hub", file)
	if out, err := exec.Command("/bin/sh", "-c", line).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, _ := os.ReadFile(got)
	args := strings.Split(strings.TrimSuffix(string(b), "\n--\n"), "\n--\n")
	if len(args) < 6 || args[0] != "--resume" || args[1] != "abc" || args[2] != "--append-system-prompt" || args[3] != strings.TrimRight(prompt, "\n") || args[4] != "--allowedTools" {
		t.Fatalf("args: %q", args)
	}
	rules := args[5:]
	want := map[string]bool{}
	for _, sub := range []string{"new", "list", "ls", "show", "next", "wait", "send", "finish", "--help"} {
		want["Bash(/opt/hub/bin/claude-hub task "+sub+")"] = true
		want["Bash(/opt/hub/bin/claude-hub task "+sub+" *)"] = true
	}
	if len(rules) != len(want) {
		t.Fatalf("rules: %q", rules)
	}
	for _, r := range rules {
		if !want[r] || strings.Contains(r, "answer") {
			t.Errorf("rule %q", r)
		}
	}
}

// Rev counts results (into review, waiting or ended); Told is what the
// parent was told. Pending and live follow from them.
func TestResultsForTheParent(t *testing.T) {
	m, _ := fakeManager(t)
	now := time.Now()
	old := now.Add(-time.Minute).Unix()
	m.tasks = []*Task{
		{ID: "a", Session: "cc-a", Parent: "cc-main", Created: old, State: Starting},
		{ID: "b", Session: "cc-b", Parent: "cc-main", Created: old, State: Starting},
		{ID: "c", Session: "cc-c", Parent: "cc-other", Created: old, State: Starting},
		{ID: "orphan", Session: "cc-o", Created: old, State: Starting},
		// from before Rev existed: finished, never counted
		{ID: "legacy", Session: "cc-l", Parent: "cc-main", Created: old, State: Review, Active: true},
	}
	sync := func(st map[string]string) {
		var l []tmux.Session
		for name, s := range st {
			l = append(l, tmux.Session{Name: name, Status: s})
		}
		m.SyncAt(l, now)
	}
	inbox := func(parent string) (ids string, live int) {
		p, n := m.Inbox(parent)
		var s []string
		for _, t := range p {
			s = append(s, t.ID+":"+t.State)
		}
		return strings.Join(s, ","), n
	}
	sync(map[string]string{"cc-a": "working", "cc-b": "working", "cc-c": "working", "cc-o": "working", "cc-l": "idle"})
	if ids, live := inbox("cc-main"); ids != "" || live != 2 {
		t.Fatalf("working: %q live %d", ids, live)
	}
	if m.find("legacy").Pending() || m.find("legacy").Live() {
		t.Fatal("an old finished task became pending by itself")
	}
	// a finishes, b asks
	sync(map[string]string{"cc-a": "idle", "cc-b": "waiting", "cc-c": "working", "cc-o": "idle", "cc-l": "idle"})
	if ids, live := inbox("cc-main"); ids != "a:review,b:waiting" || live != 0 {
		t.Fatalf("results: %q live %d", ids, live)
	}
	if a := m.find("a"); a.Rev != 1 || a.Told != 0 {
		t.Fatalf("a: %+v", a)
	}
	// the same state again is no new result
	sync(map[string]string{"cc-a": "idle", "cc-b": "waiting", "cc-c": "working", "cc-o": "idle", "cc-l": "idle"})
	if m.find("a").Rev != 1 {
		t.Fatal("rev bumped without a change")
	}
	// told: only the parent's own tasks, only forward, never past Rev
	if n := m.Told("cc-other", []Ack{{"a", 1}}); n != 0 {
		t.Fatal("another session acknowledged a's result")
	}
	if n := m.Told("cc-main", []Ack{{"a", 2}, {"b", 0}, {"nope", 1}}); n != 0 {
		t.Fatal("acks past Rev or behind Told taken")
	}
	if n := m.Told("cc-main", []Ack{{"a", 1}, {"b", 1}}); n != 2 {
		t.Fatalf("told %d", n)
	}
	// b, asked and told, is still live: answered, it works on and reports
	if ids, live := inbox("cc-main"); ids != "" || live != 1 {
		t.Fatalf("after told: %q live %d", ids, live)
	}
	// b answered, works, finishes; a is sent more work and finishes again
	sync(map[string]string{"cc-a": "working", "cc-b": "working", "cc-c": "working", "cc-o": "idle", "cc-l": "idle"})
	sync(map[string]string{"cc-a": "idle", "cc-b": "idle", "cc-c": "working", "cc-o": "idle", "cc-l": "idle"})
	if ids, _ := inbox("cc-main"); ids != "a:review,b:review" {
		t.Fatalf("second round: %q", ids)
	}
	m.Told("cc-main", []Ack{{"a", 2}, {"b", 2}})
	// b's session is gone: ended is a result too
	sync(map[string]string{"cc-a": "idle", "cc-c": "working", "cc-o": "idle", "cc-l": "idle"})
	if ids, live := inbox("cc-main"); ids != "b:ended" || live != 0 {
		t.Fatalf("ended: %q live %d", ids, live)
	}
	// persisted
	if re := Open(m.dir); re.find("b").Rev != 3 || re.find("b").Told != 2 {
		t.Fatalf("not saved: %+v", re.find("b"))
	}
	// finishing a task (the parent's own doing) is no result
	m.Told("cc-main", []Ack{{"b", 3}})
	if _, _, err := m.Finish("a", false); err != nil {
		t.Fatal(err)
	}
	if ids, live := inbox("cc-main"); ids != "" || live != 0 {
		t.Fatalf("after finish: %q live %d", ids, live)
	}
	if ids, _ := inbox(""); ids != "" {
		t.Fatal("no parent, no inbox")
	}
}
