// Terminal look for the kild CLI: the visual language of docs/22-terminal-ui.md,
// shared with scripts/install.sh.
//
// Researched before designing (cited in the commit too):
//   - @clack/prompts, packages/prompts/src/common.ts and spinner.ts
//     (github.com/bombshell-dev/clack): the ◆ active / ◇ answered / ▲ warn / ■ cancel
//     glyphs with an ASCII set (* o ! x |), a vertical rail joining steps, spinners that
//     resolve in place to a final glyph line.
//   - create-astro, packages/create-astro/src/messages.ts (github.com/withastro/astro):
//     a short lowercase label right-aligned in a fixed left gutter for each step
//     (title = align(label(text), 'end', 7)), dim secondary text, a "next steps" block.
//   - OpenAI Codex CLI, codex-rs/tui/styles.md (github.com/openai/codex): bold headers,
//     muted secondary text, colour only for state (green success, red error), rounded
//     panels for summaries, compact one-line status rows.
//   - clig.dev and no-color.org: human output by default, --json for machines, messages on
//     stderr, colour only on a TTY with NO_COLOR unset, prompts only when stdin is a TTY.
package main

import (
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
)

// colour profiles, from none to truecolor.
const (
	profNone = iota
	prof16
	prof256
	profTrue
)

// tw writes the CLI's visual language to one stream.
type tw struct {
	w     io.Writer
	prof  int  // colour profile
	uni   bool // Unicode glyphs and borders
	width int  // wrap width, 40..100
	tty   bool // spinner frames and cursor movement allowed
	mu    sync.Mutex
}

// newTW detects colour, Unicode and width for f (docs/22-terminal-ui.md "Rules").
func newTW(f *os.File) *tw {
	tty := term.IsTerminal(f.Fd())
	t := &tw{w: f, tty: tty && os.Getenv("TERM") != "dumb", uni: detectUnicode(), width: 80}
	t.prof = detectProfile(t.tty)
	if t.prof > profNone && runtime.GOOS == "windows" && !enableVT(f) && !forcedColor() {
		t.prof = profNone // an old console that cannot show escape codes
	}
	if tty {
		if w, _, err := term.GetSize(f.Fd()); err == nil && w > 0 {
			t.width = w
		}
	} else if n, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil {
		t.width = n
	}
	t.width = min(max(t.width, 40), 100)
	return t
}

func forcedColor() bool {
	return os.Getenv("CLICOLOR_FORCE") == "1" || (os.Getenv("FORCE_COLOR") != "" && os.Getenv("FORCE_COLOR") != "0")
}

func detectProfile(tty bool) int {
	switch {
	case forcedColor():
	case os.Getenv("NO_COLOR") != "", !tty:
		return profNone
	}
	switch ct := strings.ToLower(os.Getenv("COLORTERM")); {
	case os.Getenv("FORCE_COLOR") == "2":
		return prof256
	case ct == "truecolor" || ct == "24bit", os.Getenv("FORCE_COLOR") == "3", runtime.GOOS == "windows", os.Getenv("WT_SESSION") != "":
		return profTrue // Windows 10+ consoles take 24-bit colour once VT processing is on
	case strings.Contains(os.Getenv("TERM"), "256"):
		return prof256
	}
	return prof16
}

func detectUnicode() bool {
	if v := os.Getenv("KILD_ASCII"); v != "" && v != "0" {
		return false
	}
	if runtime.GOOS == "windows" {
		return true // Windows Terminal and conhost both draw these glyphs
	}
	if os.Getenv("TERM") == "linux" {
		return false // the kernel console's font has none of them
	}
	for _, k := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if v := strings.ToLower(os.Getenv(k)); v != "" {
			return strings.Contains(v, "utf-8") || strings.Contains(v, "utf8")
		}
	}
	return false
}

// ---- colour ----

type role int

const (
	rPlain role = iota
	rAccent
	rDim
	rBold
	rGreen
	rYellow
	rRed
	rChip
	rWhite
)

// palette per profile: truecolor, 256, 16. The accent is #4d94f5.
var palette = map[role][3]string{
	rAccent: {"#4d94f5", "75", "4"},
	rGreen:  {"#30d158", "42", "2"},
	rYellow: {"#ffd60a", "220", "3"},
	rRed:    {"#ff453a", "203", "1"},
	rWhite:  {"#ffffff", "231", "15"},
}

func (t *tw) paint(r role, s string) string {
	if t.prof == profNone || s == "" || r == rPlain {
		return s
	}
	st := lipgloss.NewStyle()
	switch r {
	case rDim:
		st = st.Faint(true)
	case rBold:
		st = st.Bold(true)
	case rChip:
		st = st.Bold(true).Foreground(t.col(rWhite)).Background(t.col(rAccent))
	default:
		st = st.Foreground(t.col(r))
	}
	return st.Render(s)
}

func (t *tw) col(r role) color.Color {
	c := palette[r]
	switch t.prof {
	case profTrue:
		return lipgloss.Color(c[0])
	case prof256:
		return lipgloss.Color(c[1])
	}
	return lipgloss.Color(c[2])
}

// ---- glyphs ----

type glyph int

const (
	gOK glyph = iota
	gWarn
	gFail
	gInfo
	gActive
	gDone
	gCancel
	gNone
)

var glyphs = map[glyph][2]string{ // Unicode, ASCII
	gOK: {"✔", "+"}, gWarn: {"▲", "!"}, gFail: {"✖", "x"}, gInfo: {"●", "*"},
	gActive: {"◆", ">"}, gDone: {"◇", "o"}, gCancel: {"■", "x"}, gNone: {" ", " "},
}

var glyphRole = map[glyph]role{gOK: rGreen, gWarn: rYellow, gFail: rRed, gInfo: rDim, gActive: rAccent, gDone: rDim, gCancel: rRed}

func (t *tw) glyph(g glyph) string {
	s := glyphs[g][1]
	if t.uni {
		s = glyphs[g][0]
	}
	return t.paint(glyphRole[g], s)
}

func (t *tw) rail() string {
	if t.uni {
		return "│"
	}
	return "|"
}

func (t *tw) dot() string { // separator between facts on one line
	if t.uni {
		return " · "
	}
	return " - "
}

// ---- lines ----

const gutter = 6 // label column width; text starts at gutter+3

func (t *tw) printf(format string, a ...any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, _ = fmt.Fprintf(t.w, format, a...)
}

// brand prints the first line: the kild chip and a title.
func (t *tw) brand(title string) {
	chip := "[kild]"
	if t.prof != profNone {
		chip = t.paint(rChip, " kild ")
	}
	t.printf("%s %s\n\n", chip, t.paint(rBold, title))
}

// step prints "<label> <glyph> <text>", the label right-aligned in the gutter
// and the text wrapped under itself.
func (t *tw) step(label string, g glyph, text string) {
	t.printf("%s\n", t.stepLine(label, g, text))
}

func (t *tw) stepLine(label string, g glyph, text string) string {
	pad := strings.Repeat(" ", gutter+3)
	body := ansi.Wordwrap(text, t.width-len(pad), "")
	body = strings.ReplaceAll(body, "\n", "\n"+pad)
	return fmt.Sprintf("%s %s %s", t.label(label), t.glyph(g), body)
}

func (t *tw) label(s string) string {
	if n := gutter - ansi.StringWidth(s); n > 0 {
		s = strings.Repeat(" ", n) + s
	}
	return t.paint(rDim, s)
}

// note prints text under the previous step's text (no glyph).
func (t *tw) note(label, text string) {
	t.step(label, gNone, t.paint(rDim, text))
}

func (t *tw) blank() { t.printf("\n") }

// panel draws a rounded box with a title in its top border.
func (t *tw) panel(title string, lines []string) {
	tl, tr, bl, br, h, v := "╭", "╮", "╰", "╯", "─", "│"
	if !t.uni {
		tl, tr, bl, br, h, v = "+", "+", "+", "+", "-", "|"
	}
	inner := ansi.StringWidth(title) + 4
	for _, l := range lines {
		inner = max(inner, ansi.StringWidth(l)+2)
	}
	inner = min(inner, t.width-2)
	var b strings.Builder
	b.WriteString(t.paint(rDim, tl+h) + " " + t.paint(rBold, title) + " " + t.paint(rDim, strings.Repeat(h, max(inner-ansi.StringWidth(title)-3, 0))+tr) + "\n")
	for _, l := range lines {
		for _, w := range strings.Split(ansi.Wordwrap(l, inner-2, ""), "\n") {
			fill := max(inner-2-ansi.StringWidth(w), 0)
			b.WriteString(t.paint(rDim, v) + " " + w + strings.Repeat(" ", fill) + " " + t.paint(rDim, v) + "\n")
		}
	}
	b.WriteString(t.paint(rDim, bl+strings.Repeat(h, inner)+br) + "\n")
	t.printf("%s", b.String())
}

// cmdRow is one "command   what it does" line for next-steps panels.
func (t *tw) cmdRows(rows [][2]string) []string {
	w := 0
	for _, r := range rows {
		w = max(w, ansi.StringWidth(r[0]))
	}
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = t.paint(rAccent, r[0]) + strings.Repeat(" ", w-ansi.StringWidth(r[0])+3) + t.paint(rDim, r[1])
	}
	return out
}

// ---- errors ----

// cliError is every failure the CLI reports: what happened, why, and the fix.
type cliError struct {
	What string `json:"what"`
	Why  string `json:"why,omitempty"`
	Fix  string `json:"fix,omitempty"`     // prose
	Cmd  string `json:"command,omitempty"` // a copyable command, on its own line
	Code string `json:"code,omitempty"`    // stable id for scripts
	Docs string `json:"docs,omitempty"`    // the guide's place for it
	err  error
}

func (e *cliError) Error() string {
	s := e.What
	if e.Why != "" {
		s += ": " + e.Why
	}
	return s
}

func (e *cliError) Unwrap() error { return e.err }

// problem renders an error in the what/why/fix layout.
func (t *tw) problem(label string, e *cliError) {
	t.step(label, gFail, t.paint(rBold, e.What))
	if e.Why != "" {
		t.step("why", gNone, e.Why)
	}
	if e.Fix != "" || e.Cmd != "" {
		lbl := "fix"
		if e.Fix != "" {
			t.step(lbl, gNone, e.Fix)
			lbl = ""
		}
		for _, c := range strings.Split(e.Cmd, "\n") {
			if c != "" {
				t.printf("%s   %s\n", t.label(lbl), t.paint(rAccent, c)) // never wrapped: stays copyable
				lbl = ""
			}
		}
	}
	if e.Docs != "" {
		t.printf("%s   %s\n", t.label("guide"), t.paint(rDim, e.Docs)) // never wrapped, like a command
	}
}

// problemJSON is the --json form of an error, on stderr.
func problemJSON(w io.Writer, e *cliError) {
	_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
}

// ---- spinner ----

type spinner struct {
	t     *tw
	label string
	mu    sync.Mutex
	text  string
	stop  chan struct{}
	done  chan struct{}
}

var spinFrames = [2][]string{{"◐", "◓", "◑", "◒"}, {"|", "/", "-", "\\"}}

// spin shows a spinner on a TTY; elsewhere nothing until it ends in one line.
func (t *tw) spin(label, text string) *spinner {
	s := &spinner{t: t, label: label, text: text, stop: make(chan struct{}), done: make(chan struct{})}
	if !t.tty || flagJSON {
		close(s.done)
		return s
	}
	frames := spinFrames[1]
	if t.uni {
		frames = spinFrames[0]
	}
	go func() {
		defer close(s.done)
		tick := time.NewTicker(120 * time.Millisecond)
		defer tick.Stop()
		for i := 0; ; i++ {
			s.mu.Lock()
			line := fmt.Sprintf("%s %s %s", t.label(label), t.paint(rAccent, frames[i%len(frames)]), s.text)
			s.mu.Unlock()
			t.printf("\r\x1b[2K%s", ansi.Truncate(line, t.width, "…"))
			select {
			case <-s.stop:
				t.printf("\r\x1b[2K")
				return
			case <-tick.C:
			}
		}
	}()
	return s
}

// set changes the spinner's text.
func (s *spinner) set(text string) {
	s.mu.Lock()
	s.text = text
	s.mu.Unlock()
}

// end stops the spinner and prints its final line (none when text is "").
func (s *spinner) end(g glyph, text string) {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	<-s.done
	if text != "" && !flagJSON {
		s.t.step(s.label, g, text)
	}
}

// ---- prompts (huh) ----

// huhTheme dresses huh's prompts in the same language: the field sits in the
// text column with an accent rail while active.
func (t *tw) huhTheme() huh.Theme {
	return huh.ThemeFunc(func(isDark bool) *huh.Styles {
		s := huh.ThemeBase(isDark)
		rail := lipgloss.Border{Left: t.rail()}
		accent, dim := lipgloss.NewStyle(), lipgloss.NewStyle()
		if t.prof != profNone {
			accent, dim = accent.Foreground(t.col(rAccent)), dim.Faint(true)
		}
		s.Form.Base = lipgloss.NewStyle().MarginLeft(gutter + 1)
		s.Focused.Base = lipgloss.NewStyle().PaddingLeft(1).BorderStyle(rail).BorderLeft(true).BorderForeground(t.col(rAccent))
		if t.prof == profNone {
			s.Focused.Base = s.Focused.Base.UnsetBorderForeground()
		}
		s.Focused.Card = s.Focused.Base
		s.Focused.Title = lipgloss.NewStyle().Bold(t.prof != profNone)
		s.Focused.Description = dim
		s.Focused.ErrorIndicator = lipgloss.NewStyle().SetString(" " + t.glyph(gFail))
		s.Focused.ErrorMessage = lipgloss.NewStyle().Foreground(t.col(rRed))
		sel := "› "
		if !t.uni {
			sel = "> "
		}
		s.Focused.SelectSelector = accent.SetString(sel)
		s.Focused.SelectedOption = accent
		s.Focused.UnselectedOption = lipgloss.NewStyle()
		s.Focused.TextInput.Cursor = accent
		s.Focused.TextInput.Prompt = accent
		s.Focused.TextInput.Placeholder = dim
		s.Focused.FocusedButton = lipgloss.NewStyle().Padding(0, 2).MarginRight(1).Bold(true).Foreground(t.col(rWhite)).Background(t.col(rAccent))
		s.Focused.BlurredButton = lipgloss.NewStyle().Padding(0, 2).MarginRight(1)
		if t.prof == profNone { // NO_COLOR forbids colour, not reverse video
			s.Focused.FocusedButton = lipgloss.NewStyle().Padding(0, 2).MarginRight(1).Reverse(true)
			s.Focused.ErrorMessage = lipgloss.NewStyle()
		}
		s.Blurred = s.Focused
		s.Blurred.Base = s.Blurred.Base.BorderStyle(lipgloss.HiddenBorder())
		s.Help.ShortKey, s.Help.ShortDesc, s.Help.ShortSeparator = dim, dim, dim
		return s
	})
}

func isTTY(f *os.File) bool { return term.IsTerminal(f.Fd()) }
