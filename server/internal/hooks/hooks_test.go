package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const userSettings = `{
  "model": "opus",
  "permissions": {"allow": ["Bash(ls:*)"]},
  "hooks": {
    "Stop": [{"hooks": [{"type": "command", "command": "say done"}]}],
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "/usr/local/bin/guard.sh"}]}]
  },
  "statusLine": {"type": "command", "command": "~/status.sh"}
}`

func TestInstallKeepsUserSettingsAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(path, []byte(userSettings), 0o600)
	cmd := "/opt/claude-hub/bin/claude-hub hook"
	for i := 0; i < 2; i++ { // twice: must not duplicate
		backup, err := Install(path, cmd)
		if err != nil {
			t.Fatal(err)
		}
		if backup == "" {
			t.Fatal("no backup")
		}
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	for _, want := range []string{`"model": "opus"`, "Bash(ls:*)", "say done", "guard.sh", "~/status.sh"} {
		if !strings.Contains(s, want) {
			t.Fatalf("lost user setting %q:\n%s", want, s)
		}
	}
	if n := strings.Count(s, cmd); n != len(Events) {
		t.Fatalf("our hook appears %d times, want %d", n, len(Events))
	}
	if n, total := Installed(path); n != total {
		t.Fatalf("installed %d/%d", n, total)
	}
	var parsed map[string]any
	if err := json.Unmarshal(b, &parsed); err != nil {
		t.Fatal(err)
	}

	if _, err := Uninstall(path); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(path)
	s = string(b)
	if strings.Contains(s, cmd) {
		t.Fatal("uninstall left our hook")
	}
	for _, want := range []string{"say done", "guard.sh", "~/status.sh"} {
		if !strings.Contains(s, want) {
			t.Fatalf("uninstall lost %q", want)
		}
	}
}

func TestInstallRefusesBrokenJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(path, []byte(`{"model": "opus",`), 0o600)
	if _, err := Install(path, "x/claude-hub hook"); err == nil {
		t.Fatal("installed into broken JSON")
	}
	b, _ := os.ReadFile(path)
	if string(b) != `{"model": "opus",` {
		t.Fatal("broken file was modified")
	}
}

func TestInstallCreatesMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "settings.json")
	if _, err := Install(path, "/x/claude-hub hook"); err != nil {
		t.Fatal(err)
	}
	if n, total := Installed(path); n != total {
		t.Fatalf("installed %d/%d", n, total)
	}
}

func TestEventNeverForwardsPayloads(t *testing.T) {
	e := Event("%1", Input{Event: "PreToolUse", Tool: "Bash", Message: strings.Repeat("长", 500)})
	b, _ := json.Marshal(e)
	if len([]rune(e.Message)) > 121 {
		t.Fatal("message not clipped")
	}
	if strings.Contains(string(b), "tool_input") || strings.Contains(string(b), "prompt") {
		t.Fatal("payload leaked")
	}
}

func TestUninstallKeepsUnknownFieldsOfSharedEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	cmd := "/opt/claude-hub/bin/claude-hub hook"
	// the user's own hook shares an entry with ours and uses fields we don't model
	os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"matcher":"","hooks":[
	  {"type":"command","command":"`+cmd+`","timeout":5},
	  {"type":"prompt","prompt":"check the tests","async":true}
	]}]}}`), 0o600)
	if _, err := Uninstall(path); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	if strings.Contains(s, cmd) {
		t.Fatalf("our hook left behind:\n%s", s)
	}
	for _, want := range []string{`"prompt": "check the tests"`, `"async": true`, `"type": "prompt"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("lost %s:\n%s", want, s)
		}
	}
}

// Real payloads (trimmed) of a turn that ends with a background shell and
// subagent still running, and of the subagent's own tool call.
const (
	stopWithBackground = `{"session_id":"s1","transcript_path":"/t.jsonl","hook_event_name":"Stop","stop_hook_active":false,
	  "last_assistant_message":"started",
	  "background_tasks":[{"id":"b0kgi0l0l","type":"shell","status":"running","description":"Background sleep","command":"sleep 25"},
	    {"id":"a0fbd9bc8a29886f9","type":"subagent","status":"running","description":"Run sleep 8","agent_type":"general-purpose"}],
	  "session_crons":[{"id":"c1","cron":"0 9 * * *","prompt":"daily"}]}`
	subagentTool = `{"session_id":"s1","transcript_path":"/t.jsonl","agent_id":"a0fbd9bc8a29886f9","agent_type":"general-purpose",
	  "hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"sleep 8","description":"Sleep"}}`
)

func TestEventForwardsBackgroundWorkOnly(t *testing.T) {
	var in Input
	if err := json.Unmarshal([]byte(stopWithBackground), &in); err != nil {
		t.Fatal(err)
	}
	e := Event("%1", in)
	if e.Agent || e.BgAgents != 1 || len(e.BgShells) != 1 || e.BgShells[0] != "b0kgi0l0l" {
		t.Fatalf("background work: %+v", e)
	}
	b, _ := json.Marshal(e)
	for _, leak := range []string{"sleep", "Background", "started", "general-purpose", "daily", "0 9"} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("forwarded %q: %s", leak, b)
		}
	}

	in = Input{}
	json.Unmarshal([]byte(subagentTool), &in)
	if e := Event("%1", in); !e.Agent || e.Tool != "Bash" || e.BgAgents != 0 || e.BgShells != nil {
		t.Fatalf("subagent event: %+v", e)
	}

	// older Claude Code: no background_tasks; finished tasks don't count
	in = Input{}
	json.Unmarshal([]byte(`{"hook_event_name":"Stop","background_tasks":[{"id":"x","type":"shell","status":"completed"}]}`), &in)
	if e := Event("%1", in); e.Agent || e.BgAgents != 0 || e.BgShells != nil {
		t.Fatalf("nothing running: %+v", e)
	}
}

func TestDispatchCommandInstall(t *testing.T) {
	dir := t.TempDir()
	path := CommandPath(filepath.Join(dir, "settings.json"))
	if path != filepath.Join(dir, "commands", "dispatch.md") {
		t.Fatalf("path %s", path)
	}
	exe := "/opt/claude hub/bin/claude-hub"
	msg, err := InstallCommand(path, exe)
	if err != nil || !strings.Contains(msg, "已安装") {
		t.Fatalf("install: %q %v", msg, err)
	}
	b, _ := os.ReadFile(path)
	s := string(b)
	for _, want := range []string{"---\ndescription: ", "\nclaude-hub: dispatch\n", "disable-model-invocation: true",
		"allowed-tools: Bash(/opt/claude hub/bin/claude-hub task *)", "'/opt/claude hub/bin/claude-hub' task new", "$ARGUMENTS", "run_in_background"} {
		if !strings.Contains(s, want) {
			t.Errorf("command lacks %q:\n%s", want, s)
		}
	}
	if !strings.HasPrefix(s, "---\n") || !CommandInstalled(path) {
		t.Error("frontmatter must open the file")
	}
	if n := len([]rune(s)); n > 1600 {
		t.Errorf("the command is loaded on every use: keep it short (%d chars)", n)
	}
	msg, err = InstallCommand(path, exe)
	if err != nil || !strings.Contains(msg, "已是最新") {
		t.Fatalf("again: %q %v", msg, err)
	}
	msg, err = InstallCommand(path, "/new/claude-hub")
	if b, _ := os.ReadFile(path); err != nil || !strings.Contains(msg, "已更新") || !strings.Contains(string(b), "/new/claude-hub task") {
		t.Fatalf("update: %q %v", msg, err)
	}
	msg, err = UninstallCommand(path)
	if _, serr := os.Stat(path); err != nil || !strings.Contains(msg, "已移除") || !os.IsNotExist(serr) {
		t.Fatalf("uninstall: %q %v %v", msg, err, serr)
	}
	if msg, err := UninstallCommand(path); err != nil || msg != "" {
		t.Fatalf("uninstall twice: %q %v", msg, err)
	}
}

func TestForeignDispatchCommandIsLeftAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "commands", "dispatch.md")
	os.MkdirAll(filepath.Dir(path), 0o700)
	mine := "---\ndescription: my own dispatch\n---\nclaude-hub: dispatch (in the body, not ours)\n"
	os.WriteFile(path, []byte(mine), 0o644)
	msg, err := InstallCommand(path, "/x/claude-hub")
	if err != nil || !strings.Contains(msg, "没有动它") {
		t.Fatalf("install: %q %v", msg, err)
	}
	msg, err = UninstallCommand(path)
	if err != nil || !strings.Contains(msg, "没有动它") {
		t.Fatalf("uninstall: %q %v", msg, err)
	}
	if b, _ := os.ReadFile(path); string(b) != mine || CommandInstalled(path) {
		t.Fatalf("foreign file changed:\n%s", b)
	}
}
