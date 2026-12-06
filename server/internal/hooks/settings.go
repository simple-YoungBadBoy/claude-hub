package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Events we subscribe to. Tool events get matcher "*".
var Events = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
	"PermissionRequest", "Notification", "PreCompact", "Stop", "StopFailure", "SessionEnd",
}

var toolEvents = map[string]bool{"PreToolUse": true, "PostToolUse": true, "PostToolUseFailure": true, "PermissionRequest": true}

// marker identifies our entries: the command always ends with " hook" and
// contains this binary name.
const marker = "claude-hub"

func ours(cmd string) bool {
	return strings.Contains(cmd, marker) && strings.HasSuffix(strings.TrimSpace(cmd), " hook")
}

// SettingsPath is ~/.claude/settings.json (or $CLAUDE_CONFIG_DIR/settings.json).
func SettingsPath() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return filepath.Join(d, "settings.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "settings.json")
}

// Executable is the absolute path of this binary, symlinks resolved.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// Command is the hook command for this binary.
func Command() (string, error) {
	exe, err := Executable()
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(exe, " '\"") {
		return fmt.Sprintf("%q hook", exe), nil
	}
	return exe + " hook", nil
}

type entry struct {
	Matcher string `json:"matcher,omitempty"`
	Hooks   []hook `json:"hooks"`
}

type hook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout,omitempty"`
}

func load(path string) (map[string]json.RawMessage, error) {
	settings := map[string]json.RawMessage{}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return settings, nil
	}
	if err := json.Unmarshal(b, &settings); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON，未做修改: %w", path, err)
	}
	return settings, nil
}

// strip removes our entries from a hooks object, keeping everything else.
func strip(hooksRaw json.RawMessage) (map[string][]json.RawMessage, error) {
	out := map[string][]json.RawMessage{}
	if len(hooksRaw) == 0 {
		return out, nil
	}
	var byEvent map[string][]json.RawMessage
	if err := json.Unmarshal(hooksRaw, &byEvent); err != nil {
		return nil, fmt.Errorf("settings.json 里的 hooks 格式不认识，未做修改: %w", err)
	}
	for ev, list := range byEvent {
		for _, raw := range list {
			if raw, keep := stripEntry(raw); keep {
				out[ev] = append(out[ev], raw)
			}
		}
	}
	return out, nil
}

// stripEntry removes our hooks from one matcher entry. Everything else in it
// — the user's own hooks and any field we don't know (prompt, async, …) — is
// passed through byte for byte. keep=false when nothing but ours was in it.
func stripEntry(raw json.RawMessage) (_ json.RawMessage, keep bool) {
	var e map[string]json.RawMessage
	var hooks []json.RawMessage
	if json.Unmarshal(raw, &e) != nil || json.Unmarshal(e["hooks"], &hooks) != nil || len(hooks) == 0 {
		return raw, true
	}
	left := hooks[:0]
	for _, h := range hooks {
		var c struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(h, &c) == nil && ours(c.Command) {
			continue
		}
		left = append(left, h)
	}
	switch len(left) {
	case 0:
		return nil, false
	case len(hooks):
		return raw, true
	}
	e["hooks"], _ = json.Marshal(left)
	b, err := json.Marshal(e)
	if err != nil {
		return raw, true
	}
	return b, true
}

func save(path string, settings map[string]json.RawMessage) (backup string, err error) {
	if old, err := os.ReadFile(path); err == nil {
		backup = fmt.Sprintf("%s.bak-claude-hub-%s", path, time.Now().Format("20060102-150405"))
		if err := os.WriteFile(backup, old, 0o600); err != nil {
			return "", err
		}
	}
	b, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp-claude-hub"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return "", err
	}
	return backup, os.Rename(tmp, path)
}

// Install adds our hook to every event (replacing older copies of ours).
func Install(path, command string) (backup string, err error) {
	backup, _, err = InstallAll(path, command, "", "")
	return backup, err
}

// InstallAll adds our hooks and, when statusCommand is set, makes it the
// status line, recording the previous one in recordFile first.
func InstallAll(path, command, statusCommand, recordFile string) (backup, status string, err error) {
	settings, err := load(path)
	if err != nil {
		return "", "", err
	}
	byEvent, err := strip(settings["hooks"])
	if err != nil {
		return "", "", err
	}
	for _, ev := range Events {
		e := entry{Hooks: []hook{{Type: "command", Command: command, Timeout: 5}}}
		if toolEvents[ev] {
			e.Matcher = "*"
		}
		raw, _ := json.Marshal(e)
		byEvent[ev] = append(byEvent[ev], raw)
	}
	h, _ := json.Marshal(byEvent)
	settings["hooks"] = h
	if statusCommand != "" {
		if status, err = setStatusLine(settings, path, statusCommand, recordFile); err != nil {
			return "", "", err
		}
	}
	backup, err = save(path, settings)
	return backup, status, err
}

// Uninstall removes only our entries.
func Uninstall(path string) (backup string, err error) {
	backup, _, err = UninstallAll(path, "")
	return backup, err
}

// UninstallAll removes our hooks and, with a recordFile, puts the status
// line recorded at install time back (exactly as it was).
func UninstallAll(path, recordFile string) (backup, status string, err error) {
	settings, err := load(path)
	if err != nil {
		return "", "", err
	}
	changed := false
	if _, ok := settings["hooks"]; ok {
		byEvent, err := strip(settings["hooks"])
		if err != nil {
			return "", "", err
		}
		if len(byEvent) == 0 {
			delete(settings, "hooks")
		} else {
			h, _ := json.Marshal(byEvent)
			settings["hooks"] = h
		}
		changed = true
	}
	if recordFile != "" {
		c, msg, err := restoreStatusLine(settings, path, recordFile)
		if err != nil {
			return "", "", err
		}
		changed, status = changed || c, msg
	}
	if changed {
		if backup, err = save(path, settings); err != nil {
			return "", "", err
		}
	}
	if recordFile != "" {
		if err := forgetStatusLine(path, recordFile); err != nil {
			return backup, status, err
		}
	}
	return backup, status, nil
}

// Installed reports which of our events are present.
func Installed(path string) (n int, total int) {
	settings, err := load(path)
	if err != nil {
		return 0, len(Events)
	}
	var byEvent map[string][]entry
	json.Unmarshal(settings["hooks"], &byEvent)
	for _, ev := range Events {
		for _, e := range byEvent[ev] {
			found := false
			for _, h := range e.Hooks {
				if ours(h.Command) {
					found = true
				}
			}
			if found {
				n++
				break
			}
		}
	}
	return n, len(Events)
}
