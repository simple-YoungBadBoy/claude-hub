package hooks

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The /dispatch custom command: a Claude Code command file that teaches the
// Claude it is typed into how to hand requirements to parallel workers with
// `claude-hub task`. It is loaded only when the user types /dispatch
// (disable-model-invocation keeps even its description out of other turns).

// commandMarker is the frontmatter line that marks the file as ours.
const commandMarker = "claude-hub: dispatch"

// CommandPath is <config dir>/commands/dispatch.md for a settings path.
func CommandPath(settingsPath string) string {
	return filepath.Join(filepath.Dir(settingsPath), "commands", "dispatch.md")
}

// ourCommand reports whether the file's frontmatter carries our marker.
func ourCommand(b []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(b))
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if first {
			if line != "---" {
				return false
			}
			first = false
			continue
		}
		if line == "---" {
			return false
		}
		if line == commandMarker {
			return true
		}
	}
	return false
}

// shellWord quotes a path for a shell line when it needs it.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// DispatchText is the command file for the binary at exe.
func DispatchText(exe string) string {
	t := strings.ReplaceAll(dispatchTemplate, "EXE_RAW", exe)
	return strings.ReplaceAll(t, "EXE", shellWord(exe))
}

const dispatchTemplate = `---
description: 把几个需求拆开，派给并行的 Claude 去做（Claude Hub 任务），等它们做完再汇总
argument-hint: <要并行做的需求>
allowed-tools: Bash(EXE_RAW task *)
disable-model-invocation: true
claude-hub: dispatch
---
用户要并行做的事（空的话，就是这段对话里用户刚提的需求）：

$ARGUMENTS

你是协调者：拆成任务，派给别的 Claude（worker）做，等结果，再向用户汇报。命令行是 ` + "`EXE task`" + `，` + "`EXE task --help`" + ` 有完整说明。

1. 拆分。只拆成能各自独立完成、不改同一批文件的需求，一个独立需求一个 worker，不要多拆。拆不开（互相依赖、要改同一处）就告诉用户原因，不派。要读代码才能判断时先读。
2. 写简报。worker 看不到这段对话，每份简报要自成一体：目标和原因；已经知道的文件、事实和做法；约束（不能动什么、项目的约定）；怎样算做完（要跑的检查、要看到的结果）；在自己的分支上提交，除非简报写明，不要合并、不要推送。
3. 派出。一条命令全部派出，长简报写进文件用 ` + "`--file`" + `（可写多次），或用 ` + "`-`" + ` 从标准输入（heredoc）：` + "`EXE task new --file /tmp/brief-1.md --file /tmp/brief-2.md`" + `。每个 worker 是一个普通会话，用户能在 Hub 里打开、看进度、回答它的问题。
4. 等待。用 Bash 的 run_in_background 运行 ` + "`task new`" + ` 最后打印的那条 ` + "`task wait …`" + `，然后结束这一轮，简单告诉用户派了哪些任务。不要轮询：都做完时命令退出，你会被自动唤醒。
5. 汇报。醒来后读每个任务的状态和最后的话，并亲自看每个任务的改动（` + "`task show ID`" + ` 里有 worktree 路径和分支：` + "`git -C <worktree> log`" + `、` + "`git -C <worktree> diff <主分支>...HEAD`" + `），再告诉用户做成了什么、有什么问题、哪些要用户决定。有 worker 在等用户回答或等到超时，如实说。

除非用户要求，不要合并、不要 ` + "`task finish`" + ` 清理、不要再派任务。
`

// InstallCommand writes the /dispatch command for the binary at exe. A
// dispatch.md the hub did not write is left alone. It says what it did.
func InstallCommand(path, exe string) (string, error) {
	old, err := os.ReadFile(path)
	switch {
	case err == nil && !ourCommand(old):
		return fmt.Sprintf("%s 已经存在，不是 Claude Hub 写的，没有动它（/dispatch 用的是它）", path), nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "", err
	}
	text := DispatchText(exe)
	if err == nil && string(old) == text {
		return "/dispatch 命令已是最新：" + path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	tmp := path + ".tmp-claude-hub"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return "", err
	}
	if old != nil {
		return "已更新 /dispatch 命令：" + path, nil
	}
	return "已安装 /dispatch 命令：" + path, nil
}

// UninstallCommand removes the /dispatch command if it is ours.
func UninstallCommand(path string) (string, error) {
	old, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !ourCommand(old) {
		return fmt.Sprintf("%s 不是 Claude Hub 写的，没有动它", path), nil
	}
	if err := os.Remove(path); err != nil {
		return "", err
	}
	return "已移除 /dispatch 命令：" + path, nil
}

// CommandInstalled reports whether our /dispatch command is in place.
func CommandInstalled(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && ourCommand(b)
}
