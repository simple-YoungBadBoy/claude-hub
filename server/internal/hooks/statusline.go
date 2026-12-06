package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"claudehub/internal/limits"
)

// The status line: Claude Code runs the configured command after each reply
// with a JSON document on stdin, and for subscribers that document carries
// the 5-hour and weekly rate limits. `claude-hub statusline` takes the
// user's place as that command, forwards the limits to the hub, and runs the
// status line the user had before so what they see does not change.

// recordName is the file under the hub's data directory that remembers the
// status line each settings.json had before ours, keyed by settings path.
const recordName = "statusline-previous.json"

// RecordPath is the record file in a data directory.
func RecordPath(dataDir string) string { return filepath.Join(dataDir, recordName) }

// DataDir is $CLAUDE_HUB_DATA, else <binary dir>/../data.
func DataDir() string {
	if d := os.Getenv("CLAUDE_HUB_DATA"); d != "" {
		return d
	}
	return DefaultDataDir()
}

type statusRecord struct {
	Had        bool            `json:"had"`                  // a status line was configured
	StatusLine json.RawMessage `json:"statusLine,omitempty"` // exactly as it was
}

func oursStatus(cmd string) bool {
	return strings.Contains(cmd, marker) && strings.HasSuffix(strings.TrimSpace(cmd), " statusline")
}

// StatusCommand is the status line command for this binary.
func StatusCommand() (string, error) {
	exe, err := Executable()
	if err != nil {
		return "", err
	}
	return shellWord(exe) + " statusline", nil
}

// statusCommandOf is the command of a statusLine object ("" if none).
func statusCommandOf(raw json.RawMessage) string {
	var sl struct {
		Command string `json:"command"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &sl) != nil {
		return ""
	}
	return sl.Command
}

func key(settingsPath string) string {
	if abs, err := filepath.Abs(settingsPath); err == nil {
		return abs
	}
	return settingsPath
}

func loadRecords(file string) (map[string]statusRecord, error) {
	recs := map[string]statusRecord{}
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return recs, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("%s 不是合法 JSON，未做修改: %w", file, err)
	}
	return recs, nil
}

func saveRecords(file string, recs map[string]statusRecord) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// previous is the status line recorded for a settings file.
func previous(file, settingsPath string) (statusRecord, bool) {
	recs, err := loadRecords(file)
	if err != nil {
		return statusRecord{}, false
	}
	r, ok := recs[key(settingsPath)]
	return r, ok
}

// setStatusLine points settings at our command. What was there before is
// recorded first (unless it is already ours: installing twice must not
// record ourselves). The other keys of the user's statusLine object
// (padding, refreshInterval, …) are kept: they shape how the output we pass
// through is shown.
func setStatusLine(settings map[string]json.RawMessage, settingsPath, command, recordFile string) (string, error) {
	cur := settings["statusLine"]
	var msg string
	if !oursStatus(statusCommandOf(cur)) {
		recs, err := loadRecords(recordFile)
		if err != nil {
			return "", err
		}
		rec := statusRecord{Had: len(cur) > 0}
		if rec.Had {
			var c bytes.Buffer
			if json.Compact(&c, cur) == nil {
				rec.StatusLine = c.Bytes()
			} else {
				rec.StatusLine = cur
			}
			msg = fmt.Sprintf("状态栏：原来的命令（%s）照常显示，记录在 %s", statusCommandOf(cur), recordFile)
		} else {
			msg = "状态栏：已接入（原来没有状态栏，所以什么也不显示）"
		}
		recs[key(settingsPath)] = rec
		if err := saveRecords(recordFile, recs); err != nil {
			return "", err
		}
	} else {
		msg = "状态栏：已接入"
	}
	obj := map[string]json.RawMessage{}
	if len(cur) > 0 && json.Unmarshal(cur, &obj) != nil {
		obj = map[string]json.RawMessage{}
	}
	obj["type"] = json.RawMessage(`"command"`)
	obj["command"], _ = json.Marshal(command)
	b, err := json.Marshal(obj)
	if err != nil {
		return "", err
	}
	settings["statusLine"] = b
	return msg, nil
}

// restoreStatusLine puts the recorded status line back if ours is in place.
// A status line the user has since set to something else is left alone.
// It returns whether settings changed and what to tell the user.
func restoreStatusLine(settings map[string]json.RawMessage, settingsPath, recordFile string) (bool, string, error) {
	recs, err := loadRecords(recordFile)
	if err != nil {
		return false, "", err
	}
	rec, recorded := recs[key(settingsPath)]
	cur := settings["statusLine"]
	if !oursStatus(statusCommandOf(cur)) {
		if recorded {
			return false, "状态栏：已经不是 Claude Hub 的了，没有动它", nil
		}
		return false, "", nil
	}
	if recorded && rec.Had {
		settings["statusLine"] = rec.StatusLine
		return true, fmt.Sprintf("状态栏：已恢复原来的（%s）", statusCommandOf(rec.StatusLine)), nil
	}
	delete(settings, "statusLine")
	return true, "状态栏：已移除（原来没有）", nil
}

func forgetStatusLine(settingsPath, recordFile string) error {
	recs, err := loadRecords(recordFile)
	if err != nil {
		return err
	}
	if _, ok := recs[key(settingsPath)]; !ok {
		return nil
	}
	delete(recs, key(settingsPath))
	return saveRecords(recordFile, recs)
}

// StatusLineInfo says whether our status line is in place, and the command
// that is configured otherwise ("" when there is none).
func StatusLineInfo(settingsPath string) (ours bool, other string) {
	settings, err := load(settingsPath)
	if err != nil {
		return false, ""
	}
	cmd := statusCommandOf(settings["statusLine"])
	return oursStatus(cmd), cmd
}

// PreviousStatusLine is the command we pass through ("" when none).
func PreviousStatusLine(settingsPath, recordFile string) string {
	rec, ok := previous(recordFile, settingsPath)
	if !ok || !rec.Had {
		return ""
	}
	return statusCommandOf(rec.StatusLine)
}

// ---- the `claude-hub statusline` client ----

// postTimeout bounds how long the hub may take; the previous status line
// runs meanwhile, so this only adds when it is faster.
const postTimeout = 400 * time.Millisecond

// RunStatusline is `claude-hub statusline`. It forwards the rate limits to
// the hub and runs the previous status line command with the same stdin,
// passing its output and exit status through. With no previous command it
// prints nothing. It returns the exit status.
func RunStatusline(stdin io.Reader, stdout, stderr io.Writer) int {
	raw, _ := io.ReadAll(io.LimitReader(stdin, 4<<20))
	posted := make(chan struct{})
	go func() {
		defer close(posted)
		postLimits(raw)
	}()
	code := runPrevious(raw, PreviousStatusLine(SettingsPath(), RecordPath(DataDir())), stdout, stderr)
	<-posted // bounded by postTimeout
	return code
}

// postLimits sends the hub the limit windows, if the payload has any.
func postLimits(raw []byte) {
	r, ok := limits.Parse(raw, time.Now())
	if !ok {
		return
	}
	tok, err := os.ReadFile(filepath.Join(DataDir(), "token"))
	if err != nil {
		return
	}
	url := os.Getenv("CLAUDE_HUB_URL")
	if url == "" {
		url = "http://127.0.0.1:7788"
	}
	body, _ := json.Marshal(r)
	req, err := http.NewRequest("POST", strings.TrimRight(url, "/")+"/api/statusline", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	req.Header.Set("X-Hub", "1")
	req.Header.Set("Content-Type", "application/json")
	c := http.Client{Timeout: postTimeout}
	if resp, err := c.Do(req); err == nil {
		resp.Body.Close()
	}
}

// runPrevious runs the user's own status line command the way Claude Code
// does (through the shell, from their own settings); the payload only ever
// goes to its stdin. Claude Code cancels a status line that is overtaken by
// a newer one: the signal is passed on to the command's process group.
func runPrevious(raw []byte, command string, stdout, stderr io.Writer) int {
	if strings.TrimSpace(command) == "" || oursStatus(command) {
		return 0
	}
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Stdin = bytes.NewReader(raw)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(sig)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "claude-hub statusline:", err)
		return 127
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var err error
	select {
	case err = <-done:
	case s := <-sig:
		syscall.Kill(-cmd.Process.Pid, s.(syscall.Signal))
		err = <-done
	}
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		return exit.ExitCode()
	}
	return 1
}
