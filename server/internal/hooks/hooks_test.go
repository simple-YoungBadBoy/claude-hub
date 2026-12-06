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
