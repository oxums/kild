// Package waf runs the managed rule set (D217, D295 to D298): Coraza with
// the OWASP Core Rule Set as the edge gate's waf check. Only n/caddy links
// it (the check needs the request body, which the template routers'
// decision service never sees). The rule set is the CRS release embedded by
// github.com/corazawaf/coraza-coreruleset/crs/v4, pinned in go.mod and
// checksummed in go.sum; nothing is downloaded at runtime.
//
// One compiled engine serves every route with the same paranoia level,
// threshold, body limit and methods (EngineKey); detect-only and the
// per-path exclusions are applied per request, so they cost no engine.
// References: coraza-caddy (https://github.com/corazawaf/coraza-caddy), the
// CRS Coraza image (https://github.com/coreruleset/coraza-crs-docker), the
// CRS docs on paranoia levels, anomaly scoring and false positives
// (https://coreruleset.org/docs/).
package waf

import (
	"bufio"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	crs "github.com/corazawaf/coraza-coreruleset/crs/v4"
)

// Version is the Core Rule Set release in the binary.
const Version = crs.Version

// WAFRule is one Core Rule Set detection rule: one an exclusion can name.
type WAFRule struct {
	ID       int    `json:"id"`
	Message  string `json:"message"`
	Category string `json:"category" doc:"What it detects, such as SQL injection."`
	Severity string `json:"severity,omitempty"`
	Paranoia int    `json:"paranoia" doc:"The paranoia level it runs from (1 to 4)."`
	File     string `json:"file" doc:"Its file in the Core Rule Set, for its docs."`
	Line     int    `json:"line"`
}

// categories name the request rule files by their number.
var categories = map[string]string{
	"911": "Method enforcement", "913": "Scanner detection", "920": "Protocol enforcement", "921": "Protocol attack",
	"922": "Multipart attack", "930": "Local file inclusion", "931": "Remote file inclusion", "932": "Remote code execution",
	"933": "PHP injection", "934": "Generic attack", "941": "Cross-site scripting", "942": "SQL injection",
	"943": "Session fixation", "944": "Java attack",
}

var (
	reID       = regexp.MustCompile(`\bid:(\d+)`)
	reMsg      = regexp.MustCompile(`\bmsg:'((?:[^'\\]|\\.)*)'`)
	reParanoia = regexp.MustCompile(`tag:'paranoia-level/(\d)'`)
	reSeverity = regexp.MustCompile(`severity:'([A-Z]+)'`)
)

// Detection is whether a rule id is in the request detection range an
// exclusion may name: 911000 to 944999. The blocking evaluation (949) and
// the setup rules (901, 905) are not detections.
func Detection(id int) bool { return id >= 911000 && id <= 944999 }

var catalog = sync.OnceValues(func() ([]WAFRule, map[int]int) {
	var out []WAFRule
	files, _ := fs.Glob(crs.FS, "@owasp_crs/REQUEST-9*.conf")
	for _, f := range files {
		name := strings.TrimPrefix(f, "@owasp_crs/")
		cat := categories[strings.TrimPrefix(name, "REQUEST-")[:3]]
		if cat == "" {
			continue
		}
		b, err := fs.ReadFile(crs.FS, f)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(strings.NewReader(string(b)))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var dir strings.Builder
		start, n := 0, 0
		for sc.Scan() {
			n++
			line := sc.Text()
			t := strings.TrimSpace(line)
			if dir.Len() == 0 && (t == "" || strings.HasPrefix(t, "#")) {
				continue
			}
			if dir.Len() == 0 {
				start = n
			}
			dir.WriteString(strings.TrimSuffix(t, "\\"))
			dir.WriteByte(' ')
			if strings.HasSuffix(t, "\\") {
				continue
			}
			d := dir.String()
			dir.Reset()
			m := reID.FindStringSubmatch(d)
			msg := reMsg.FindStringSubmatch(d)
			if m == nil || msg == nil {
				continue // chained conditions, markers, skips: nothing to exclude
			}
			id, _ := strconv.Atoi(m[1])
			if !Detection(id) {
				continue
			}
			r := WAFRule{ID: id, Message: strings.ReplaceAll(msg[1], `\'`, "'"), Category: cat, Paranoia: 1, File: name, Line: start}
			if p := reParanoia.FindStringSubmatch(d); p != nil {
				r.Paranoia, _ = strconv.Atoi(p[1])
			}
			if s := reSeverity.FindStringSubmatch(d); s != nil {
				r.Severity = strings.ToLower(s[1])
			}
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b WAFRule) int { return a.ID - b.ID })
	out = slices.CompactFunc(out, func(a, b WAFRule) bool { return a.ID == b.ID })
	idx := make(map[int]int, len(out))
	for i, r := range out {
		idx[r.ID] = i
	}
	return out, idx
})

// Rules lists the detection rules, by id.
func Rules() []WAFRule {
	r, _ := catalog()
	return r
}

// Lookup finds a detection rule.
func Lookup(id int) (WAFRule, bool) {
	r, idx := catalog()
	i, ok := idx[id]
	if !ok {
		return WAFRule{}, false
	}
	return r[i], true
}
