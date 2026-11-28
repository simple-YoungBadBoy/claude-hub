package tmux

import (
	"regexp"
	"strconv"
	"strings"
)

// Status classifies a Claude Code screen:
//
//	working — Claude's own busy indicator shows "esc to interrupt"
//	waiting — a permission / choice prompt is open
//	idle    — anything else
//
// When the input box is on screen, only Claude Code's own UI around it is
// read: the footer under the box (current versions say "esc to interrupt"
// there) and the spinner line just above it (older versions). Text in the
// conversation that merely mentions the phrase — a reply, tool output, this
// very file — must not keep a session "working" forever.
func Status(screen string) string {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	if top, bottom := inputBox(lines); top >= 0 {
		for _, l := range lines[bottom+1:] {
			if strings.Contains(strings.ToLower(l), "esc to interrupt") {
				return "working"
			}
		}
		for _, l := range lines[max(0, top-6):top] {
			if spinnerRe.MatchString(strings.ToLower(l)) {
				return "working"
			}
		}
		return "idle" // the input box is showing, so no dialog is open
	}
	if len(lines) > 25 {
		lines = lines[len(lines)-25:]
	}
	tail := strings.ToLower(strings.Join(lines, "\n"))
	switch {
	case strings.Contains(tail, "esc to interrupt"):
		return "working"
	case strings.Contains(tail, "do you want to"),
		strings.Contains(tail, "❯ 1. yes"),
		strings.Contains(tail, "esc to cancel"):
		return "waiting"
	default:
		return "idle"
	}
}

// spinnerRe is Claude Code's busy line: a glyph, a verb with "…", then the
// counters in parentheses, e.g. "✻ Thinking… (12s · esc to interrupt)".
var spinnerRe = regexp.MustCompile(`^\s*[^\s⏺⎿│>❯]\s+[^(]*…\s*\(.*esc to interrupt`)

// inputBox finds Claude Code's input box at the bottom of the screen: a "❯"
// (or "> ") prompt line between two horizontal rules. It returns the indexes
// of the two rules, or -1, -1.
func inputBox(lines []string) (top, bottom int) {
	rule := func(l string) bool {
		t := strings.TrimSpace(l)
		return strings.HasPrefix(t, "──") || strings.HasPrefix(t, "╭─") || strings.HasPrefix(t, "╰─")
	}
	for i := len(lines) - 1; i > 0; i-- {
		// Claude Code puts a no-break space after "❯" once there is a draft
		t := strings.ReplaceAll(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), "│")), "\u00a0", " ")
		if !(t == "❯" || t == ">" || strings.HasPrefix(t, "❯ ") || strings.HasPrefix(t, "> ")) || !rule(lines[i-1]) ||
			optionRe.MatchString(lines[i]) { // "❯ 1. Yes" is a dialog's option, not the input
			continue
		}
		for j := i + 1; j < len(lines) && j <= i+20; j++ { // a draft can span lines
			if rule(lines[j]) {
				return i - 1, j
			}
		}
	}
	return -1, -1
}

// Prompt is an open choice in Claude Code (permission request, question):
// pressing an option's number picks it.
type Prompt struct {
	Question string   `json:"question"`
	Detail   []string `json:"detail,omitempty"` // e.g. the command to approve
	Options  []Option `json:"options"`
}

type Option struct {
	Key   string `json:"key"` // "1".."9"
	Label string `json:"label"`
}

var optionRe = regexp.MustCompile(`^(\s*)(?:[❯>›]\s*)?([1-9])\.\s+(\S.*)$`)

// ParsePrompt finds a numbered choice at the bottom of a Claude Code screen.
func ParsePrompt(screen string) *Prompt {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	for i, l := range lines {
		l = strings.TrimRight(l, " ")
		if t := strings.TrimLeft(l, " "); strings.HasPrefix(t, "│") { // boxed prompts
			l = strings.Repeat(" ", len(l)-len(t)) + " " + strings.TrimRight(strings.TrimSuffix(strings.TrimPrefix(t, "│"), "│"), " ")
		}
		lines[i] = l
	}
	var best *Prompt
	bestEnd := -1
	for i := 0; i < len(lines); i++ {
		m := optionRe.FindStringSubmatch(lines[i])
		if m == nil || m[2] != "1" {
			continue
		}
		p := &Prompt{}
		indent := len(m[1])
		j := i
		for ; j < len(lines); j++ {
			l := lines[j]
			if strings.TrimSpace(l) == "" {
				break
			}
			if m := optionRe.FindStringSubmatch(l); m != nil && len(m[1]) <= indent+2 {
				if m[2] != strconv.Itoa(len(p.Options)+1) {
					break
				}
				p.Options = append(p.Options, Option{Key: m[2], Label: strings.TrimSpace(m[3])})
				continue
			}
			lead := len(l) - len(strings.TrimLeft(l, " "))
			if len(p.Options) > 0 && lead > indent+2 { // a wrapped label
				o := &p.Options[len(p.Options)-1]
				o.Label += " " + strings.TrimSpace(l)
				continue
			}
			break
		}
		if len(p.Options) < 2 {
			continue
		}
		// question: the nearest line above; detail: what's above that, up to a rule
		k := i - 1
		for k >= 0 && strings.TrimSpace(lines[k]) == "" {
			k--
		}
		if k < 0 {
			continue
		}
		p.Question = strings.TrimSpace(lines[k])
		var detail []string
		for k--; k >= 0 && len(detail) < 6; k-- {
			t := strings.TrimSpace(lines[k])
			if strings.HasPrefix(t, "──") || strings.HasPrefix(t, "╭") || strings.HasPrefix(t, "❯ ") {
				break
			}
			if t == "" || strings.HasPrefix(t, "╌") || strings.HasPrefix(t, "Tip:") {
				continue
			}
			detail = append([]string{t}, detail...)
		}
		p.Detail = detail
		best, bestEnd = p, j
		i = j
	}
	if best == nil {
		return nil
	}
	// must be the last thing on screen (only a footer like "Esc to cancel" below)
	rest := 0
	for _, l := range lines[bestEnd:] {
		if strings.TrimSpace(l) != "" {
			rest++
		}
	}
	if rest > 3 {
		return nil
	}
	return best
}
