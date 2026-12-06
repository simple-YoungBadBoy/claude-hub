package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const ourStatus = "/opt/claude-hub/bin/claude-hub statusline"

func readJSON(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestStatusLineInstallKeepsAndRestoresAnotherTool(t *testing.T) {
	dir := t.TempDir()
	path, rec := filepath.Join(dir, "settings.json"), filepath.Join(dir, "data", recordName)
	other := `{"type": "command", "command": "bunx -y ccstatusline@latest", "padding": 0, "refreshInterval": 5}`
	orig := `{"model": "opus", "statusLine": ` + other + `, "env": {"A": "1"}}`
	os.WriteFile(path, []byte(orig), 0o600)
	for i := 0; i < 2; i++ { // twice: ours must never be recorded as the previous one
		if _, msg, err := InstallAll(path, "/opt/claude-hub/bin/claude-hub hook", ourStatus, rec); err != nil || msg == "" {
			t.Fatal(err, msg)
		}
	}
	m := readJSON(t, path)
	var sl map[string]any
	json.Unmarshal(m["statusLine"], &sl)
	if sl["command"] != ourStatus || sl["type"] != "command" || sl["padding"] != 0.0 || sl["refreshInterval"] != 5.0 {
		t.Fatalf("statusLine after install: %v", sl)
	}
	if compact(t, m["env"]) != `{"A":"1"}` || string(m["model"]) != `"opus"` {
		t.Fatalf("other settings changed: %s", m)
	}
	if got := PreviousStatusLine(path, rec); got != "bunx -y ccstatusline@latest" {
		t.Fatalf("previous %q", got)
	}
	if ours, _ := StatusLineInfo(path); !ours {
		t.Fatal("status says not ours")
	}

	if _, msg, err := UninstallAll(path, rec); err != nil || !strings.Contains(msg, "恢复") {
		t.Fatal(err, msg)
	}
	m = readJSON(t, path)
	if compact(t, m["statusLine"]) != compact(t, json.RawMessage(other)) {
		t.Fatalf("not restored exactly: %s", m["statusLine"])
	}
	if _, ok := m["hooks"]; ok || len(m) != 3 {
		t.Fatalf("uninstall left %s", m)
	}
	if PreviousStatusLine(path, rec) != "" {
		t.Fatal("record kept after uninstall")
	}
}

func TestStatusLineInstallWithoutOne(t *testing.T) {
	dir := t.TempDir()
	path, rec := filepath.Join(dir, "settings.json"), filepath.Join(dir, recordName)
	os.WriteFile(path, []byte(`{"model": "opus"}`), 0o600)
	if _, _, err := InstallAll(path, "x/claude-hub hook", ourStatus, rec); err != nil {
		t.Fatal(err)
	}
	if compact(t, readJSON(t, path)["statusLine"]) != `{"command":"`+ourStatus+`","type":"command"}` {
		t.Fatalf("statusLine %s", readJSON(t, path)["statusLine"])
	}
	if PreviousStatusLine(path, rec) != "" {
		t.Fatal("a previous command out of nothing")
	}
	if _, _, err := UninstallAll(path, rec); err != nil {
		t.Fatal(err)
	}
	m := readJSON(t, path)
	if _, ok := m["statusLine"]; ok || len(m) != 1 {
		t.Fatalf("after uninstall %s", m)
	}
}

func TestStatusLineAlreadyOursAndReplacedByUser(t *testing.T) {
	dir := t.TempDir()
	path, rec := filepath.Join(dir, "settings.json"), filepath.Join(dir, recordName)
	// ours from an older install whose record is gone: never recorded as previous
	os.WriteFile(path, []byte(`{"statusLine": {"type": "command", "command": "/old/claude-hub statusline", "padding": 2}}`), 0o600)
	if _, _, err := InstallAll(path, "x/claude-hub hook", ourStatus, rec); err != nil {
		t.Fatal(err)
	}
	if PreviousStatusLine(path, rec) != "" {
		t.Fatal("recorded ourselves")
	}
	if compact(t, readJSON(t, path)["statusLine"]) != `{"command":"`+ourStatus+`","padding":2,"type":"command"}` {
		t.Fatalf("statusLine %s", readJSON(t, path)["statusLine"])
	}
	// the user switches to another tool later: status says so, uninstall leaves it
	m := readJSON(t, path)
	m["statusLine"] = json.RawMessage(`{"type":"command","command":"my-line"}`)
	b, _ := json.Marshal(m)
	os.WriteFile(path, b, 0o600)
	if ours, other := StatusLineInfo(path); ours || other != "my-line" {
		t.Fatalf("info %v %q", ours, other)
	}
	if _, _, err := UninstallAll(path, rec); err != nil {
		t.Fatal(err)
	}
	if compact(t, readJSON(t, path)["statusLine"]) != `{"type":"command","command":"my-line"}` {
		t.Fatal("uninstall touched the user's new status line")
	}
}

func TestStatusLineRecordsPerSettingsFile(t *testing.T) {
	dir := t.TempDir()
	rec := filepath.Join(dir, recordName)
	a, b := filepath.Join(dir, "a", "settings.json"), filepath.Join(dir, "b", "settings.json")
	os.MkdirAll(filepath.Dir(a), 0o700)
	os.MkdirAll(filepath.Dir(b), 0o700)
	os.WriteFile(a, []byte(`{"statusLine":{"type":"command","command":"line-a"}}`), 0o600)
	os.WriteFile(b, []byte(`{"statusLine":{"type":"command","command":"line-b"}}`), 0o600)
	InstallAll(a, "x/claude-hub hook", ourStatus, rec)
	InstallAll(b, "x/claude-hub hook", ourStatus, rec)
	if PreviousStatusLine(a, rec) != "line-a" || PreviousStatusLine(b, rec) != "line-b" {
		t.Fatal("records mixed up")
	}
}

func TestRunPreviousPassesThrough(t *testing.T) {
	var out, errOut bytes.Buffer
	// the payload reaches stdin only; a payload that looks like shell code stays data
	payload := []byte(`{"model":{"display_name":"$(touch /tmp/pwned-claude-hub)"}}`)
	code := runPrevious(payload, `cat; printf '\nline two'; echo oops >&2; exit 3`, &out, &errOut)
	if code != 3 || out.String() != string(payload)+"\nline two" || errOut.String() != "oops\n" {
		t.Fatalf("code %d out %q err %q", code, out.String(), errOut.String())
	}
	if _, err := os.Stat("/tmp/pwned-claude-hub"); err == nil {
		t.Fatal("payload was run by a shell")
	}
	out.Reset()
	if code := runPrevious(payload, "", &out, &errOut); code != 0 || out.Len() != 0 {
		t.Fatalf("no previous: %d %q", code, out.String())
	}
	if code := runPrevious(payload, "/x/claude-hub statusline", &out, &errOut); code != 0 || out.Len() != 0 {
		t.Fatalf("ourselves as previous: %d %q", code, out.String())
	}
	if code := runPrevious(payload, "printf ok", &out, &errOut); code != 0 || out.String() != "ok" {
		t.Fatalf("plain: %d %q", code, out.String())
	}
}

func TestRunStatuslineForwardsLimits(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0o700)
	os.WriteFile(filepath.Join(data, "token"), []byte("tok\n"), 0o600)
	got := make(chan string, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- r.URL.Path + " " + r.Header.Get("Authorization") + " " + r.Header.Get("X-Hub") + " " + string(b)
	}))
	defer hub.Close()
	t.Setenv("CLAUDE_HUB_DATA", data)
	t.Setenv("CLAUDE_HUB_URL", hub.URL)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")
	os.WriteFile(path, []byte(`{"statusLine":{"type":"command","command":"printf 'my line'; exit 0"}}`), 0o600)
	if _, _, err := InstallAll(path, "x/claude-hub hook", ourStatus, RecordPath(data)); err != nil {
		t.Fatal(err)
	}
	reset := time.Now().Unix() + 3600
	in := fmt.Sprintf(`{"session_id":"s","rate_limits":{"five_hour":{"used_percentage":42,"resets_at":%d}}}`, reset)
	var out bytes.Buffer
	if code := RunStatusline(strings.NewReader(in), &out, io.Discard); code != 0 || out.String() != "my line" {
		t.Fatalf("code %d out %q", code, out.String())
	}
	want := fmt.Sprintf(`/api/statusline Bearer tok 1 {"fiveHour":{"pct":42,"resetsAt":%d}}`, reset)
	select {
	case g := <-got:
		if g != want {
			t.Fatalf("posted %q", g)
		}
	case <-time.After(time.Second):
		t.Fatal("nothing posted")
	}

	// no limits in the payload: nothing posted; the hub down: still quick and quiet
	hub.Close()
	start := time.Now()
	out.Reset()
	if code := RunStatusline(strings.NewReader(in), &out, io.Discard); code != 0 || out.String() != "my line" {
		t.Fatalf("hub down: %d %q", code, out.String())
	}
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("hub down took %v", d)
	}
}

func TestRunStatuslineHubHangs(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "token"), []byte("tok"), 0o600)
	stuck := make(chan struct{})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-stuck }))
	defer hub.Close()
	defer close(stuck)
	t.Setenv("CLAUDE_HUB_DATA", dir)
	t.Setenv("CLAUDE_HUB_URL", hub.URL)
	t.Setenv("CLAUDE_CONFIG_DIR", dir) // no settings, no record: prints nothing
	in := fmt.Sprintf(`{"rate_limits":{"seven_day":{"used_percentage":1,"resets_at":%d}}}`, time.Now().Unix()+86400)
	start := time.Now()
	var out bytes.Buffer
	if code := RunStatusline(strings.NewReader(in), &out, io.Discard); code != 0 || out.Len() != 0 {
		t.Fatalf("code %d out %q", code, out.String())
	}
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("a hanging hub held the status line for %v", d)
	}
}
