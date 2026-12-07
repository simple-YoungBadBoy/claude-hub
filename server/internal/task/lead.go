package task

import (
	_ "embed"
	"strings"
)

// The main conversation ("主对话", a lead): a Claude session the user always
// talks to, which confirms requirements, dispatches them as tasks, verifies
// the results and reports, and does no work itself. It is an ordinary
// session started with a fixed system prompt appended and the task
// commands pre-allowed.

//go:embed lead.md
var leadText string

// ShellArg quotes s for a POSIX shell, leaving plain paths and words as they
// are (so a command reads the way a Claude would type it).
func ShellArg(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:%") == "" {
		return s
	}
	return shellQuote(s)
}

// LeadPrompt is the system prompt appended to a lead session: lead.md with
// HUB replaced by this binary's path, written the way the commands it names
// are typed.
func LeadPrompt(exe string) string {
	return strings.ReplaceAll(leadText, "HUB", ShellArg(exe))
}

// LeadAllowed are the `task` subcommands a lead may run without asking.
// `answer` is deliberately not among them: answering a worker's question is
// one Claude approving another, so it goes through the lead's own
// permission mode.
var LeadAllowed = []string{"new", "list", "ls", "show", "next", "wait", "send", "finish", "--help"}

// LeadRules are the permission rules for LeadAllowed, each exact and with
// arguments.
func LeadRules(exe string) []string {
	cmd := ShellArg(exe) + " task "
	var out []string
	for _, sub := range LeadAllowed {
		out = append(out, "Bash("+cmd+sub+")", "Bash("+cmd+sub+" *)")
	}
	return out
}

// LeadFlags is what a lead's claude command line gets on top of the usual:
// the system prompt read from promptFile (which the hub wrote; nothing in
// the line is user text) and the pre-allowed commands. --allowedTools takes
// every following word, so it comes last: nothing positional may follow.
func LeadFlags(exe, promptFile string) string {
	var b strings.Builder
	b.WriteString(` --append-system-prompt "$(cat -- ` + shellQuote(promptFile) + `)"`)
	b.WriteString(" --allowedTools")
	for _, r := range LeadRules(exe) {
		b.WriteString(" " + shellQuote(r))
	}
	return b.String()
}
