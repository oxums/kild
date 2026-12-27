package fixes

import (
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The one line a card shows for an output (D399): what matters in it for the
// failure, or its first line. All of it reads text anybody may have written, a
// pasted one too, so nothing here trusts a format: what a function does not
// recognise is "", and the first line is shown.

const (
	// maxLine is how much of a line the card gets; the whole output is a click away.
	maxLine = 200
	// maxRead is how much of an output is looked at for it: more than any check prints.
	maxRead = 64 << 10
)

// Line is the line that matters in the output of a check. checkID may be ""
// for a command Kild has no check for. out is what Clean returned.
func Line(checkID, out string) string {
	c := checks[checkID]
	if strings.TrimSpace(out) == "" {
		return c.none
	}
	out, _ = Clip(out, maxRead, c.newest)
	line := ""
	if c.line != nil {
		line = c.line(out)
	}
	if line == "" {
		line = firstLine(out)
	}
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > maxLine {
		line = strings.TrimSpace(string(r[:maxLine-1])) + "…"
	}
	return line
}

var (
	// ansi is every escape sequence of a terminal: colours, cursor moves, titles, links.
	ansi = regexp.MustCompile("\x1b(?:\\[[0-?]*[ -/]*[@-~]|[\\]PX^_][^\x07\x1b]*(?:\x07|\x1b\\\\)?|[ -/]*[0-~])")
	// prompt is a shell's prompt with the command typed after it, which a copy from a terminal starts with.
	prompt = regexp.MustCompile(`^(\[?[\w.-]+@[^#$%>]*|[~/][^#$%>\s]*\s*)?[#$%>❯] \S`)
)

// Clean makes an output safe to show, store in a page and send to a model:
// valid text without a terminal's escape sequences, without control characters
// and without the marks that let text read in another order than it is written.
func Clean(out []byte) string {
	s := strings.ToValidUTF8(string(out), "\uFFFD")
	s = ansi.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimRight(strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return '\n' // a progress line written over itself
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == '\u2028', r == '\u2029':
			return -1
		}
		return r
	}, s), "\n\t ")
}

func firstLine(out string) string {
	for i, l := range nonEmpty(out) {
		if i == 0 && prompt.MatchString(l) {
			continue
		}
		return l
	}
	return ""
}

func nonEmpty(out string) []string {
	var ls []string
	for l := range strings.SplitSeq(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ls = append(ls, l)
		}
	}
	return ls
}

// keyed reads "Key: value" lines; a line that goes on (lscpu's flags in a
// narrow terminal) belongs to the key above it.
func keyed(out string) map[string]string {
	parts, last := map[string][]string{}, ""
	for l := range strings.SplitSeq(out, "\n") {
		k, v, ok := strings.Cut(l, ":")
		switch {
		case ok:
			last = strings.ToLower(strings.TrimSpace(k))
			if parts[last] != nil { // a machine with two kinds of cores names both: the first counts
				last = ""
				continue
			}
			parts[last] = []string{strings.TrimSpace(v)}
		case last != "" && strings.TrimSpace(l) != "" && strings.TrimLeft(l, " \t") != l:
			parts[last] = append(parts[last], strings.TrimSpace(l))
		default:
			last = ""
		}
	}
	m := make(map[string]string, len(parts))
	for k, v := range parts {
		m[k] = strings.Join(v, " ")
	}
	return m
}

// levels are the instruction sets each x86-64 level adds, as Linux names them:
// what a program built for that level needs (the x86-64 psABI).
var levels = [][]string{
	{"cx16", "lahf_lm", "popcnt", "sse4_1", "sse4_2", "ssse3"},
	{"avx", "avx2", "bmi1", "bmi2", "f16c", "fma", "abm", "movbe", "xsave"},
	{"avx512f", "avx512bw", "avx512cd", "avx512dq", "avx512vl"},
}

// cpuLine says which programs the processor can run: "x86-64-v2, no AVX2 · Intel Xeon E5-2670".
func cpuLine(out string) string {
	m := keyed(out)
	arch, model := m["architecture"], strings.Join(strings.Fields(m["model name"]), " ")
	if arch == "" {
		return ""
	}
	has := map[string]bool{}
	for _, f := range strings.Fields(m["flags"]) {
		has[f] = true
	}
	line := arch
	switch {
	case arch == "x86_64" && len(has) > 0:
		level, missing := 1, []string{}
		for _, set := range levels {
			missing = slices.DeleteFunc(slices.Clone(set), func(f string) bool { return has[f] })
			if len(missing) > 0 {
				break
			}
			level++
		}
		line = "x86-64-v" + strconv.Itoa(level)
		switch {
		case !has["avx2"]:
			line += ", no AVX2"
		case level == 2:
			line += ", without " + strings.Join(missing, ", ")
		case level == 3:
			line += ", no AVX-512"
		}
	case arch == "aarch64" && len(has) > 0 && !has["atomics"]:
		line += ", ARMv8.0 without the newer atomics"
	}
	if model != "" && model != "-" {
		line += " · " + model
	}
	return line
}

// archLine adds what images call this processor.
func archLine(out string) string {
	l := firstLine(out)
	for k, v := range map[string]string{"x86_64": "amd64", "aarch64": "arm64", "riscv64": "riscv64", "armv7l": "arm/v7", "i686": "386"} {
		if l == k {
			return l + ", linux/" + v + " in images"
		}
	}
	return ""
}

func virtLine(out string) string {
	n, err := strconv.Atoi(firstLine(out))
	switch {
	case err != nil:
		return ""
	case n == 0:
		return "Neither vmx nor svm: off in the BIOS, not passed on to this virtual machine, or no x86 processor"
	}
	return fmt.Sprintf("The processor can virtualize (%d threads)", n)
}

var (
	memRe  = regexp.MustCompile(`(?m)^\s*Mem:\s+(\S+)\s+\S+\s+\S+\s+\S+\s+\S+\s+(\S+)`)
	swapRe = regexp.MustCompile(`(?m)^\s*Swap:\s+0B?\s`)
	topRe  = regexp.MustCompile(`(?m)^\s*\d+\s+(\S.*?)\s+(\d+)\s*$`)
	oomRe  = regexp.MustCompile(`Killed process \d+ \((.+?)\) total-vm`)
)

// memoryLine is how much memory is left, after what the kernel ended for want of it.
func memoryLine(out string) string {
	killed := ""
	if k := oomRe.FindAllStringSubmatch(out, -1); k != nil {
		killed = "The kernel ended " + k[len(k)-1][1] + " to free memory"
	}
	m := memRe.FindStringSubmatch(out)
	if m == nil {
		return killed
	}
	line := fmt.Sprintf("%s of %s available", m[2], m[1])
	if swapRe.MatchString(out) {
		line += ", no swap"
	}
	if t := topRe.FindStringSubmatch(out); t != nil && strings.Contains(out, "RSS") {
		if kib, err := strconv.ParseFloat(t[2], 64); err == nil {
			line += fmt.Sprintf(" · most: %s, %.1f GiB", t[1], kib/(1<<20))
		}
	}
	if killed != "" {
		line = killed + " · " + line
	}
	return line
}

var dfRe = regexp.MustCompile(`\s(\S+)\s+(\d{1,3})%\s+(/\S*)\s*$`)

// diskLine is the fullest disk; its files (inodes) when those run out first.
func diskLine(out string) string {
	line, most, files := "", -1, false
	for _, l := range nonEmpty(out) {
		if strings.Contains(l, "Use%") { // a table's head
			files = strings.Contains(l, "Inodes")
			continue
		}
		m := dfRe.FindStringSubmatch(" " + l)
		if m == nil {
			continue
		}
		n, _ := strconv.Atoi(m[2])
		if n <= most || files && n < 90 {
			continue
		}
		most = n
		if files {
			line = fmt.Sprintf("%s: %d%% of its files (inodes) used, %s free", m[3], n, m[1])
		} else {
			line = fmt.Sprintf("%s: %d%% full, %s free", m[3], n, m[1])
		}
	}
	return line
}

var mountRe = regexp.MustCompile(`(/\S*)\s+\S+\s+(nfs4?|ext4|xfs)\s`)

func mountsLine(out string) string {
	var ms []string
	for _, l := range nonEmpty(out) {
		if m := mountRe.FindStringSubmatch(l + " "); m != nil {
			ms = append(ms, m[1]+" ("+m[2]+")")
		}
	}
	switch len(ms) {
	case 0:
		return ""
	case 1:
		return "Mounted: " + ms[0]
	}
	return fmt.Sprintf("%d mounted: %s", len(ms), strings.Join(ms, ", "))
}

var sysctlRe = regexp.MustCompile(`(?m)^\s*(?:[\w-]+\.)+([\w-]+)\s*=\s*(\S+)\s*$`)

func sysctls(out string) map[string]string {
	m := map[string]string{}
	for _, x := range sysctlRe.FindAllStringSubmatch(out, -1) {
		m[x[1]] = x[2]
	}
	return m
}

func limitsLine(out string) string {
	m := sysctls(out)
	if m["pid_max"] == "" || m["threads-max"] == "" {
		return ""
	}
	return "At most " + m["pid_max"] + " processes and " + m["threads-max"] + " threads"
}

func usernsLine(out string) string {
	m := sysctls(out)
	switch {
	case m["max_user_namespaces"] == "0":
		return "User namespaces are off (user.max_user_namespaces = 0)"
	case m["apparmor_restrict_unprivileged_userns"] == "1":
		return "AppArmor keeps programs without root from making user namespaces"
	case m["max_user_namespaces"] != "":
		return "User namespaces are allowed, at most " + m["max_user_namespaces"]
	}
	return ""
}

func cgroupVersionLine(out string) string {
	switch firstLine(out) {
	case "cgroup2fs":
		return "cgroup v2"
	case "tmpfs":
		return "cgroup v1, and Kild needs v2"
	case "UNKNOWN": // BusyBox
		return "Most likely cgroup v2, which the stat of this machine has no name for"
	}
	return ""
}

func controllersLine(out string) string {
	have := strings.Fields(firstLine(out))
	var missing []string
	for _, c := range []string{"memory", "cpu", "pids", "io"} {
		if !slices.Contains(have, c) {
			missing = append(missing, c)
		}
	}
	switch {
	case len(missing) == 4: // not a list of controllers
		return ""
	case len(missing) > 0:
		return "Missing: " + strings.Join(missing, ", ")
	}
	return "Everything Kild needs is on: " + strings.Join(have, " ")
}

func clockLine(out string) string {
	m := keyed(out)
	synced := m["system clock synchronized"]
	if synced == "" {
		synced = m["ntp synchronized"] // systemd before 239
	}
	now := m["universal time"]
	switch {
	case synced == "yes":
		return strings.TrimSpace("The clock is synchronized: " + now)
	case synced == "no" && (m["ntp service"] == "inactive" || m["ntp service"] == "n/a"):
		return strings.TrimSpace("Not synchronized, and nothing does it (NTP service " + m["ntp service"] + "): " + now)
	case synced == "no":
		return strings.TrimSpace("Not synchronized: " + now)
	}
	return ""
}

func dnsLine(out string) string {
	asked := strings.LastIndex(out, "$ getent hosts") // what comes before it says nothing about the lookup
	for _, l := range nonEmpty(out[max(asked, 0):]) {
		f := strings.Fields(l)
		if len(f) >= 2 && net.ParseIP(f[0]) != nil && slices.Contains(f[1:], "registry-1.docker.io") {
			return "registry-1.docker.io is " + f[0]
		}
	}
	if asked >= 0 || strings.Contains(out, "DNS Servers:") || strings.Contains(out, "Link ") {
		return "registry-1.docker.io could not be looked up"
	}
	return ""
}

var (
	noPingRe = regexp.MustCompile(`(?i)permission denied|not permitted`)
	pingRe   = regexp.MustCompile(`(\d+) packets transmitted, (\d+) (?:packets )?received`)
	rttRe    = regexp.MustCompile(`= [\d.]+/([\d.]+)/`)
	httpRe   = regexp.MustCompile(`(?m)^HTTP/[\d.]+ (\d{3})`)
)

func pingLine(out string) string {
	m := pingRe.FindStringSubmatch(out)
	switch {
	case m == nil && noPingRe.MatchString(out):
		return "This machine lets only root ping, so this says nothing about its internet"
	case m == nil:
		return ""
	case m[2] == "0":
		return "No answer from 1.1.1.1: this machine does not reach the internet, or it blocks ping"
	}
	line := fmt.Sprintf("%s of %s answers from 1.1.1.1", m[2], m[1])
	if t := rttRe.FindStringSubmatch(out); t != nil {
		line += ", " + t[1] + " ms"
	}
	return line
}

func httpLine(out string) string {
	all := httpRe.FindAllStringSubmatch(out, -1)
	if len(all) == 0 {
		return ""
	}
	switch code := all[len(all)-1][1]; code { // a proxy's own answer comes first
	case "401", "200":
		return "Docker Hub answers"
	default:
		return "Docker Hub answers with HTTP " + code
	}
}

var (
	userRe   = regexp.MustCompile(`\("([^"]+)",pid=(\d+)`)
	listenRe = regexp.MustCompile(`:(\d+)\s+\S+:\*`)
)

func listenersLine(out string) string {
	var all []string
	for _, l := range nonEmpty(out) {
		m := listenRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		who := m[1]
		if u := userRe.FindStringSubmatch(l); u != nil {
			who = u[1] + " " + m[1]
		}
		if !slices.Contains(all, who) {
			all = append(all, who)
		}
	}
	if len(all) == 0 {
		return ""
	}
	return fmt.Sprintf("%d in use: %s", len(all), strings.Join(all, ", "))
}

func listenerLine(out string) string {
	var who []string
	for _, u := range userRe.FindAllStringSubmatch(out, -1) {
		if w := u[1] + " (process " + u[2] + ")"; !slices.Contains(who, w) {
			who = append(who, w)
		}
	}
	switch {
	case len(who) > 0:
		return "Used by " + strings.Join(who, ", ")
	case listenRe.MatchString(out):
		return "In use, by the kernel or a program ss does not name"
	case strings.Contains(out, "Netid") || strings.Contains(out, "Local Address"):
		return "Nothing listens on it now"
	}
	return ""
}

var (
	stampRe = regexp.MustCompile(`^\[\s*[\d.]+\]\s*`)
	unitRe  = regexp.MustCompile(`^\w{3}\s+\d+ [\d:]+ \S+ [^\s:]+: `)
	badRe   = regexp.MustCompile(`(?i)\b(error|fatal|failed|failure|panic|denied|cannot)\b`)
)

// lastLine is the newest line of the kernel's log, without its clock.
func lastLine(out string) string {
	ls := nonEmpty(out)
	if len(ls) == 0 {
		return ""
	}
	return stampRe.ReplaceAllString(ls[len(ls)-1], "")
}

// logLine is the newest line of a log that sounds like the reason, else the newest.
func logLine(out string) string {
	ls := nonEmpty(out)
	for _, l := range slices.Backward(ls) {
		if badRe.MatchString(l) {
			return unitRe.ReplaceAllString(l, "")
		}
	}
	if len(ls) == 0 {
		return ""
	}
	return unitRe.ReplaceAllString(ls[len(ls)-1], "")
}

// lsof names the program and its number, BusyBox' lsof the number and the program's file.
var lsofRe = regexp.MustCompile(`(?m)^(?:(\S+)\s+(\d+)\s+\S+\s.*|(\d+)\s+\S*?([^\s/]+)\s+\S*)kild\.db`)

func lsofLine(out string) string {
	var who []string
	for _, m := range lsofRe.FindAllStringSubmatch(out, -1) {
		if w := m[1] + m[4] + " (process " + m[2] + m[3] + ")"; !slices.Contains(who, w) {
			who = append(who, w)
		}
	}
	if len(who) == 0 {
		return ""
	}
	return "Open in " + strings.Join(who, ", ")
}

// Clip keeps at most n bytes of s, never half a character. tail keeps the end instead of the beginning.
func Clip(s string, n int, tail bool) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	if tail {
		s = s[len(s)-n:]
		for len(s) > 0 && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
		return s, true
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
