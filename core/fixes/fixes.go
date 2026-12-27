// Package fixes is Kild's one catalog of known failures (D146): a pattern on an
// error's raw text, and what it means, why it happens and the steps that fix
// it, with the exact commands. The API attaches the matching hint to problem
// documents, serves the catalog (GET /v1/fixes) so the dashboard and apps can
// explain any message they show, and explains a text on request
// (POST /v1/fixes/explain). The raw error is always kept beside the hint.
//
// Patterns are written in the part of regular-expression syntax RE2 (Go) and
// JavaScript share, and always match case-insensitively, so the dashboard runs
// the very same patterns on messages that reach it over the live socket.
package fixes

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// Step is one thing to do: prose, a command to run as is, or both.
type Step struct {
	Text    string `json:"text,omitempty" doc:"What to do, or for whom the command is (\"Debian / Ubuntu\")."`
	Command string `json:"command,omitempty" doc:"A command to run as is (copy button in the dashboard)."`
	Check   string `json:"check,omitempty" doc:"The id of the check that does what this command does, when Kild can run it itself (POST /v1/fixes/checks/{id}/run): it only reads, is quick and changes nothing."`
	Root    bool   `json:"root,omitempty" doc:"The check needs root. The kild agent of the machine runs it, without a password."`
	Port    string `json:"port,omitempty" doc:"The port the check looks at: its run needs it."`
	Manual  string `json:"manual,omitempty" doc:"Why Kild does not run this command itself, as the end of a sentence: it installs packages."`
}

// Hint says what a failure is, why it happens and how to fix it.
type Hint struct {
	Code  string `json:"code" doc:"Stable id of the failure, e.g. disk_full, exec_format, port_in_use."`
	Title string `json:"title" doc:"What happened, in a few words."`
	Why   string `json:"why" doc:"The likely causes."`
	Steps []Step `json:"steps" doc:"How to fix it, in order; commands are exact."`
	Docs  string `json:"docs,omitempty" doc:"Where to read more."`
}

// Pattern is a Hint and the raw error text it explains. {1}…{9} in the hint
// are replaced by the pattern's capture groups.
type Pattern struct {
	Hint
	Match string `json:"match" doc:"Regular expression in the syntax RE2 and JavaScript share; matched case-insensitively against the raw error text."`
	re    *regexp.Regexp
}

var (
	mu       sync.RWMutex
	patterns []Pattern // registered ones first, then builtin
)

func init() { mustAdd(false, builtin...) }

// Register adds patterns ahead of the built-in ones, so a plugin's own, more
// specific pattern wins over a generic one. It panics on a pattern that is not
// valid or not portable (call it from init).
func Register(ps ...Pattern) { mustAdd(true, ps...) }

func mustAdd(front bool, ps ...Pattern) {
	out := make([]Pattern, 0, len(ps))
	for _, p := range ps {
		if err := check(p); err != nil {
			panic(err)
		}
		p.re = regexp.MustCompile("(?i)" + p.Match)
		decide(&p)
		out = append(out, p)
	}
	mu.Lock()
	defer mu.Unlock()
	if front {
		patterns = append(out, patterns...)
	} else {
		patterns = append(patterns, out...)
	}
}

// unportable is syntax RE2 and JavaScript read differently (or one lacks).
var unportable = []string{`(?i`, `(?s`, `(?m`, `(?U`, `(?P`, `(?<`, `\A`, `\z`, `\Q`, `\C`, `\p{`, `\P{`, `[[:`, `(?=`, `(?!`}

func check(p Pattern) error {
	if p.Code == "" || p.Title == "" || p.Match == "" || len(p.Steps) == 0 {
		return fmt.Errorf("fixes: pattern %q needs a code, title, match and steps", p.Code)
	}
	for _, u := range unportable {
		if strings.Contains(p.Match, u) {
			return fmt.Errorf("fixes: pattern %q uses %s, which JavaScript reads differently", p.Code, u)
		}
	}
	if _, err := regexp.Compile(p.Match); err != nil {
		return fmt.Errorf("fixes: pattern %q: %w", p.Code, err)
	}
	return nil
}

// Catalog is every pattern, in the order they are tried.
func Catalog() []Pattern {
	mu.RLock()
	defer mu.RUnlock()
	return append([]Pattern(nil), patterns...)
}

// Explain is the hint for the first pattern that matches text, or nil.
func Explain(text string) *Hint {
	if text == "" {
		return nil
	}
	mu.RLock()
	defer mu.RUnlock()
	for _, p := range patterns {
		if m := p.re.FindStringSubmatch(text); m != nil {
			h := fill(p.Hint, m)
			return &h
		}
	}
	return nil
}

// fill puts the capture groups into the hint's {1}…{9}.
func fill(h Hint, m []string) Hint {
	if len(m) < 2 {
		return h
	}
	pairs := make([]string, 0, 2*(len(m)-1))
	for i := 1; i < len(m) && i <= 9; i++ {
		pairs = append(pairs, "{"+strconv.Itoa(i)+"}", m[i])
	}
	r := strings.NewReplacer(pairs...)
	h.Title, h.Why = r.Replace(h.Title), r.Replace(h.Why)
	steps := make([]Step, len(h.Steps))
	for i, s := range h.Steps {
		s.Text, s.Command, s.Port = r.Replace(s.Text), r.Replace(s.Command), r.Replace(s.Port)
		if s.Port != "" && !validPort(s.Port) { // the error's text is not to be trusted
			s.Check, s.Root, s.Port = "", false, ""
		}
		steps[i] = s
	}
	h.Steps = steps
	return h
}
