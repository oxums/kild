package doctor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/component"
)

// ComponentChecks turns component instances into checks: one per instance.
func ComponentChecks(snaps []component.Snapshot) []Check {
	out := []Check{}
	for _, s := range snaps {
		c := Check{ID: "component." + s.ID, Group: GroupComponents, Title: s.Name, Value: string(s.State)}
		if s.Version != "" {
			c.Value += " · " + s.Component + " " + s.Version
		}
		switch {
		case !s.Enabled || s.State == component.StateStopped:
			c.Status, c.Detail = Skip, "Stopped or disabled."
			c.Fix = "Start it from Components › " + s.Name + " (or POST /v1/components/" + s.ID + "/start)."
		case s.State == component.StateDegraded || s.State == component.StateBackoff:
			c.Status = Fail
			c.Detail = firstNonEmpty(s.Reason, s.LastError, "It keeps crashing.")
			c.Fix = "Read its logs (Components › " + s.Name + " › Logs, or GET /v1/components/" + s.ID + "/logs), fix the configuration, then restart it."
		case !s.Healthy && (s.State == component.StateHealthy || s.State == component.StateServing):
			c.Status, c.Detail = Warn, firstNonEmpty(s.LastError, "Its health check is failing.")
			c.Fix = "Read its logs (Components › " + s.Name + " › Logs) and use Test connection on its settings."
		case s.State == component.StateHealthy || s.State == component.StateServing:
			c.Status = OK
			if s.Restarts > 0 {
				c.Detail = fmt.Sprintf("Restarted %d times since the server started; last error: %s", s.Restarts, firstNonEmpty(s.LastError, "none"))
			}
		default:
			c.Status, c.Detail = Warn, "Starting up: "+string(s.State)+"."
		}
		out = append(out, c)
	}
	return out
}

// SelfTestAttr is the fingerprint attribute a component reports its own check
// of the host in (c/gvisor's boot check, D143), as JSON:
// {"status":"ok|warn|skip","value":…,"detail":…,"fix":…,"command":…}.
const SelfTestAttr = "kild.selftest"

// SelfTest turns that attribute into the instance's check; false when the
// component reports none or it cannot be read.
func SelfTest(id, name, attr string) (Check, bool) {
	var v struct{ Status, Value, Detail, Fix, Command string }
	if attr == "" || json.Unmarshal([]byte(attr), &v) != nil {
		return Check{}, false
	}
	c := Check{ID: "component." + id + ".selftest", Group: GroupComponents, Title: name + ": boot check", Status: Status(v.Status), Value: v.Value, Detail: v.Detail, Fix: v.Fix, Command: v.Command}
	if c.Status != OK && c.Status != Skip {
		c.Status = Warn // a component's own check never fails the doctor: its workloads may still run
	}
	return c, true
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// Section is one titled part of a bundle.
type Section struct {
	Title string
	Body  string
}

// Bundle renders a report and extra sections as one plain-text document for
// support, with every secret-looking value redacted (Redact).
func Bundle(version string, r Report, sections ...Section) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "Kild diagnostic bundle\nversion:   %s\ngenerated: %s\nworst:     %s\n\nSecrets, tokens, passwords and keys are redacted. Read it before sharing.\n",
		version, r.At.Format(time.RFC3339), r.Worst())
	b.WriteString("\n== checks ==\n")
	for _, c := range r.Checks {
		fmt.Fprintf(&b, "[%-4s] %-28s %s\n", c.Status, c.ID, c.Value)
		if c.Detail != "" && c.Status != OK {
			fmt.Fprintf(&b, "       why: %s\n", c.Detail)
		}
		if c.Fix != "" && c.Status != OK {
			fmt.Fprintf(&b, "       fix: %s\n", c.Fix)
		}
		if c.Command != "" && c.Status != OK {
			fmt.Fprintf(&b, "       run: %s\n", c.Command)
		}
	}
	host, _ := json.MarshalIndent(r.Host, "", "  ")
	b.WriteString("\n== host ==\n")
	b.Write(host)
	b.WriteByte('\n')
	for _, s := range sections {
		fmt.Fprintf(&b, "\n== %s ==\n%s\n", s.Title, strings.TrimRight(s.Body, "\n"))
	}
	return []byte(Redact(b.String()))
}

const redacted = "[redacted]"

var redactions = []struct {
	re  *regexp.Regexp
	rep string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), "-----PRIVATE KEY " + redacted + "-----"},
	{regexp.MustCompile(`\bkild_([a-z]+)_[A-Za-z0-9_-]{6,}`), "kild_${1}_" + redacted},
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "$1 " + redacted},
	{regexp.MustCompile(`(://)[^/\s:@]+:[^/\s@]+@`), "${1}" + redacted + "@"},
	{regexp.MustCompile(`(?i)([?&](?:token|key|secret|password|sig|signature)=)[^&\s"']+`), "${1}" + redacted},
	// Recovery codes: 13 groups of 4 base32 characters (secrets.RecoveryCode).
	{regexp.MustCompile(`\b(?:[A-Z2-7]{4}-){12}[A-Z2-7]{1,4}\b`), redacted},
	// key = value, key: value, "key": "value" where the key names a secret.
	{regexp.MustCompile(`(?i)("?[A-Za-z0-9_.-]*(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|private[_-]?key|master[_-]?key|credential|authorization|cookie|dsn)[A-Za-z0-9_.-]*"?\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,}]+)`), "${1}\"" + redacted + "\""},
}

// Redact replaces secrets in s: Kild tokens, bearer credentials, passwords in
// URLs, recovery codes, private keys and values of secret-named keys.
func Redact(s string) string {
	for _, r := range redactions {
		s = r.re.ReplaceAllString(s, r.rep)
	}
	return s
}
