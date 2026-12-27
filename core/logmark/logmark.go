// Package logmark reads and writes log line markers: a [kild:…] tag at the
// very start of a line that sets how the log view draws it (docs/logs.md
// "Line markers"). The server strips the tag from the text and keeps it in
// the line's marker field, so search, copy and export never see it.
//
//	[kild:blue] … [kild:gray]       the line's colour (Colors)
//	[kild:step]                     purple, spinner and stopwatch until the next line, then gray
//	[kild:estimated_wait:30]        countdown from 30 s, a spinner past 0, hidden by the next line
//	[kild:healthcheck:300]          yellow, a bar of the 300 s left, hidden by the next line
//	[kild:healthcheck:240/300]      the same, 240 s left of a 300 s budget
//	[kild:killed]                   dark red with a skull
//	[kild:done]                     green with a check mark; ends every timed line of its deployment that is still open
//	[kild:ci]                       a CI run a builder waits for (b/gl, b/fj): "label · status · run URL[ · job URL]"
//
// Like GitHub Actions' ::workflow commands:: and TeamCity's ##teamcity[…]
// service messages, a marker only counts at the start of the line.
package logmark

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const prefix = "[kild:"

// Colors are the colour markers, each a log palette colour of the web theme.
var Colors = []string{"blue", "red", "green", "yellow", "purple", "orange", "cyan", "pink", "gray"}

// Parse splits a line into its marker (without brackets, e.g. "step" or
// "estimated_wait:30") and the text after it, dropping one space that
// follows the tag. A line without a valid marker comes back unchanged with
// marker "": an unknown or malformed tag stays visible, so a typo shows.
func Parse(line string) (marker, text string) {
	if !strings.HasPrefix(line, prefix) {
		return "", line
	}
	end := strings.IndexByte(line, ']')
	if end < 0 {
		return "", line
	}
	m := line[len(prefix):end]
	if !valid(m) {
		return "", line
	}
	return m, strings.TrimPrefix(line[end+1:], " ")
}

func valid(m string) bool {
	name, arg, hasArg := strings.Cut(m, ":")
	switch name {
	case "step", "killed", "done", "ci":
		return !hasArg
	case "estimated_wait":
		return hasArg && seconds(arg)
	case "healthcheck":
		if !hasArg {
			return true
		}
		left, total, ok := strings.Cut(arg, "/")
		return seconds(left) && (!ok || seconds(total))
	}
	return !hasArg && slices.Contains(Colors, name)
}

// reSeconds is a marker's number of seconds (web/src/logs/markers.ts uses the same rule).
var reSeconds = regexp.MustCompile(`^\d{1,9}(?:\.\d+)?$`)

func seconds(s string) bool { return reSeconds.MatchString(s) }

// Has reports whether the line already starts with a valid marker.
func Has(line string) bool {
	m, _ := Parse(line)
	return m != ""
}

func mark(m, line string) string {
	if Has(line) {
		return line // never double-mark
	}
	return "[kild:" + m + "]" + line
}

func secs(d time.Duration) string {
	return strconv.FormatInt(int64(max(d, 0).Round(time.Second)/time.Second), 10)
}

// Step marks a line that starts a step (stopwatch until the next line).
func Step(line string) string { return mark("step", line) }

// CI marks a line naming the CI run a build waits for: the deployment page
// shows it as a card with the run's links (web/src/forgebuild).
func CI(label, status, runURL, jobURL string) string {
	line := label + " · " + status + " · " + runURL
	if jobURL != "" {
		line += " · " + jobURL
	}
	return mark("ci", line)
}

// Killed marks a line that reports a process killed or crashed.
func Killed(line string) string { return mark("killed", line) }

// Done marks the last line of finished work, such as a build: no step before it runs on.
func Done(line string) string { return mark("done", line) }

// Color marks a line with one of Colors.
func Color(color, line string) string { return mark(color, line) }

// Wait marks a line followed by a wait of about d (a countdown).
func Wait(d time.Duration, line string) string { return mark("estimated_wait:"+secs(d), line) }

// Health marks a health check line with left of total still to go (total 0: left is the whole budget).
func Health(left, total time.Duration, line string) string {
	if total > 0 && total != left {
		return mark(fmt.Sprintf("healthcheck:%s/%s", secs(left), secs(total)), line)
	}
	return mark("healthcheck:"+secs(left), line)
}
