package agents

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Loomux/server/registry"
)

// opencode's TUI (2.5.1) draws a prompt in a box at the bottom of the
// pane, every line behind a "┃" gutter, the keys on its last line
// (LOOM-301; testdata/opencode-*.txt, captured from a real TUI):
//
//	┃  △ Permission required
//	┃
//	┃  $ echo hi
//	┃
//	┃   Allow once   Always allow   Reject        ctrl+f fullscreen  ⇆ select  enter confirm
//
//	┃  Questions
//	┃
//	┃  Do you prefer red or blue?
//	┃
//	┃  1. Red
//	┃     You prefer red
//	┃  2. Blue
//	┃  3. Type your own answer
//	┃
//	┃  ↑↓ select  enter submit  esc dismiss
//
// Which option is selected shows only as a background colour, which a
// plain capture doesn't keep; a fresh prompt has its first one selected.
var (
	// openCodeNumbered is a question's option ("1. Red").
	openCodeNumbered = regexp.MustCompile(`^(\s*)(\d+)\.\s+(.*\S)\s*$`)
	// openCodeSidebar is where opencode's session sidebar, beside the
	// main column on a wide pane, starts on a line: a long run of spaces.
	openCodeSidebar = regexp.MustCompile(`\s{8,}\S.*$`)
	// openCodeColumns splits the permission choices, which are set apart
	// by runs of spaces.
	openCodeColumns = regexp.MustCompile(`\s{2,}`)
)

// openCodeFooterLines is how far up from the pane's last line a prompt's
// key line may be: under it there is only the box's bottom line.
const openCodeFooterLines = 3

// DetectOpenCodePrompt reads the prompt opencode is stopped at off its
// pane (LOOM-301): a permission request or a question (opencode's
// question tool). nil means none is showing. It is opencode's
// DetectPrompt: opencode draws its prompts unlike Claude Code and Codex,
// so it has its own reader.
func DetectOpenCodePrompt(screen string) *registry.Attention {
	lines := bottomLines(screen, promptRegionLines)
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-openCodeFooterLines; i-- {
		footer, ok := openCodeBody(lines[i])
		if !ok {
			continue
		}
		lower := strings.ToLower(footer)
		var read func([]string, int) *registry.Attention
		switch {
		case strings.Contains(lower, "enter confirm"):
			read = openCodePermission
		case strings.Contains(lower, "enter submit"):
			read = openCodeQuestion
		default:
			continue
		}
		// The prompt is the box the key line ends: the unbroken run of
		// gutter lines above it. Text outside it (an agent's reply
		// quoting a prompt's words) is never read as one.
		start := i
		for start > 0 {
			if _, ok := openCodeBody(lines[start-1]); !ok {
				break
			}
			start--
		}
		box := make([]string, 0, i-start+1)
		for _, l := range lines[start : i+1] {
			b, _ := openCodeBody(l)
			box = append(box, b)
		}
		return read(box, len(box)-1)
	}
	return nil
}

// openCodeBody is a line's text behind opencode's "┃" gutter, and
// whether it has one.
func openCodeBody(line string) (string, bool) {
	t := strings.TrimLeft(line, " ")
	if r, size := utf8.DecodeRuneInString(t); r == '┃' {
		return t[size:], true
	}
	return line, false
}

// openCodeText is a body line's own text: trimmed, without the sidebar.
func openCodeText(line string) string {
	return strings.TrimSpace(openCodeSidebar.ReplaceAllString(line, ""))
}

// openCodePermission reads a permission request whose choices and keys
// are on body[footer].
func openCodePermission(body []string, footer int) *registry.Attention {
	row := body[footer]
	for _, keys := range []string{"ctrl+f", "⇆", "enter confirm"} {
		if i := strings.Index(row, keys); i >= 0 {
			row = row[:i]
		}
	}
	var options []registry.AttentionOption
	for _, label := range openCodeColumns.Split(strings.TrimSpace(row), -1) {
		if label != "" {
			options = append(options, registry.AttentionOption{Label: label})
		}
	}
	if len(options) == 0 {
		return nil
	}
	head := -1
	for i := footer - 1; i >= 0; i-- {
		if strings.Contains(body[i], "Permission required") {
			head = i
			break
		}
	}
	if head < 0 {
		return nil
	}
	a := &registry.Attention{Kind: registry.AttentionPermission, Options: options,
		Title: strings.TrimSpace(strings.TrimLeft(openCodeText(body[head]), "△⚠!")), Question: "Allow this?"}
	var detail []string
	for _, l := range body[head+1 : footer] {
		if t := openCodeText(l); t != "" {
			detail = append(detail, t)
		}
	}
	a.Detail = strings.Join(detail, "\n")
	return a
}

// openCodeQuestion reads a question whose keys are on body[footer]: its
// numbered options, each perhaps with an indented description, and the
// heading and question above them.
func openCodeQuestion(body []string, footer int) *registry.Attention {
	first, last := -1, -1
	for i := footer - 1; i >= 0; i-- {
		if openCodeNumbered.MatchString(openCodeText(body[i])) {
			if last < 0 {
				last = i
			}
			first = i
			continue
		}
		if last >= 0 && strings.TrimSpace(body[i]) == "" {
			break
		}
	}
	if first < 0 {
		return nil
	}
	col := -1
	var options []registry.AttentionOption
	for _, l := range body[first : last+1] {
		text := openCodeSidebar.ReplaceAllString(l, "")
		if m := openCodeNumbered.FindStringSubmatch(text); m != nil && (col < 0 || len(m[1]) == col) {
			col = len(m[1])
			options = append(options, registry.AttentionOption{Label: m[3]})
			continue
		}
		if t := strings.TrimSpace(text); t != "" && len(options) > 0 {
			o := &options[len(options)-1]
			o.Description = strings.TrimSpace(o.Description + " " + t)
		}
	}
	a := &registry.Attention{Kind: registry.AttentionQuestion, Options: options}
	// Above the options: the question, a paragraph, under the heading
	// ("Questions").
	var above []string
	for i := first - 1; i >= 0 && len(above) < 6; i-- {
		t := openCodeText(body[i])
		if t == "" {
			if len(above) > 0 && above[0] != "" {
				above = append([]string{""}, above...)
			}
			continue
		}
		if t == "Questions" {
			a.Title = t
			break
		}
		above = append([]string{t}, above...)
	}
	// Without a heading, only the paragraph nearest the options.
	if a.Title == "" {
		for i := len(above) - 1; i >= 0; i-- {
			if above[i] == "" {
				above = above[i+1:]
				break
			}
		}
	}
	for len(above) > 0 && above[0] == "" {
		above = above[1:]
	}
	a.Question = strings.Join(above, "\n")
	return a
}
