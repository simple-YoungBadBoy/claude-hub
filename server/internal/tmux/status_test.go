package tmux

import "testing"

func TestStatus(t *testing.T) {
	const rule = "────────────────────────────────────────"
	cases := []struct {
		name, screen, want string
	}{
		{"footer says busy", "⏺ Reading files\n\n✻ Cogitating… (3m 4s · ↓ 20k tokens)\n  ⎿  Tip: try /btw\n\n" + rule + "\n❯ \n" + rule + "\n  ⏵⏵ auto mode on (shift+tab to cycle) · esc to interrupt\n", "working"},
		{"old spinner line", "⏺ ok\n\n✻ Thinking… (12s · esc to interrupt)\n\n" + rule + "\n❯ \n" + rule + "\n  ? for shortcuts\n", "working"},
		{"boxed input, old spinner", "✶ Working… (esc to interrupt)\n╭─────────╮\n│ >       │\n╰─────────╯\n", "working"},
		{"idle", "⏺ Done.\n\n✻ Brewed for 39s\n\n" + rule + "\n❯ next idea\n" + rule + "\n  ⏵⏵ auto mode on (shift+tab to cycle)\n", "idle"},
		{"tool output mentions the phrase", "  ⎿  $ grep 'esc to interrupt' status.go\n     case strings.Contains(tail, \"esc to interrupt\"):\n\n" + rule + "\n❯ \n" + rule + "\n  ? for shortcuts\n", "idle"},
		{"reply asks do you want to", "⏺ Do you want to keep the old API?\n\n" + rule + "\n❯ \n" + rule + "\n", "idle"},
		{"draft after a no-break space, busy", "✻ Working… (5s)\n\n" + rule + "\n❯\u00a0fix the bug\n" + rule + "\n  ⏵⏵ auto mode on · esc to interrupt\n", "working"},
		{"draft, idle, old message above", "❯\u00a0old question\n⏺ Do you want to proceed?\n\n" + rule + "\n❯\u00a0next\n" + rule + "\n", "idle"},
		{"multi-line draft", "✻ Working… (5s · esc to interrupt)\n\n" + rule + "\n❯ line one\n  line two\n" + rule + "\n", "working"},
		{"permission dialog", rule + "\n Bash command\n touch x\n Do you want to proceed?\n ❯ 1. Yes\n   2. No\n\n Esc to cancel\n", "waiting"},
		{"no input box, busy", "got: work\n✻ Working… (esc to interrupt)\n", "working"},
		{"no input box, plain", "fake claude ready\n> ", "idle"},
	}
	for _, c := range cases {
		if got := Status(c.screen); got != c.want {
			t.Errorf("%s: Status = %q, want %q", c.name, got, c.want)
		}
	}
}
