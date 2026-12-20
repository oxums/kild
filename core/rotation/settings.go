package rotation

import (
	"fmt"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

var envScopes = config.In(config.ScopeInstance, config.ScopeProject, config.ScopeEnvironment)

// Flag turns secret rotation on or off (features.rotation in the plan).
var Flag = flags.Define("rotation", true, flags.Beta, "Secret rotation",
	"Rotate now, rotation schedules and secret age warnings for sealed variables (D205). Off: no rotations start; ones already running finish.")

var (
	SetGrace = config.NewDuration("rotation.grace", time.Hour,
		config.Desc("Grace period", "How long the old value keeps working after every dependent runs with the new one, before it is retired."),
		config.UnitOf("ms"), config.Range(0, 30*24*3_600_000), envScopes, config.GroupOf("Secret rotation"))
	SetGraceMaxWait = config.NewDuration("rotation.grace.max_wait", 7*24*time.Hour,
		config.Desc("Longest wait for old users", "A deployment still running with the old value (a paused one, say) holds the retirement. Past this you are warned; the old value is never retired while something uses it."),
		config.UnitOf("ms"), config.Range(60_000, 90*24*3_600_000), envScopes, config.GroupOf("Secret rotation"))
	SetVerifyTimeout = config.NewDuration("rotation.verify.timeout", 10*time.Minute,
		config.Desc("Health check timeout", "How long the dependents of one wave may take to run healthy with the new value. Past it the old value is put back."),
		config.UnitOf("ms"), config.Range(30_000, 24*3_600_000), envScopes, config.GroupOf("Secret rotation"))
	SetHookTimeout = config.NewDuration("rotation.hook.timeout", 30*time.Second,
		config.Desc("Hook timeout", "How long one call of a rotation hook (function or webhook) may take."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), envScopes, config.GroupOf("Secret rotation"))
	SetHookAttempts = config.NewInt("rotation.hook.attempts", 3,
		config.Desc("Hook attempts", "Calls per step before a hook counts as failed (errors, timeouts and empty answers retry)."),
		config.Range(1, 10), envScopes, config.GroupOf("Secret rotation"))
	SetAgeWarn = config.NewDuration("secrets.age.warn", 180*24*time.Hour,
		config.Desc("Secret age warning", "Warn about a sealed variable older than this that has no rotation schedule. 0: never."),
		config.UnitOf("ms"), config.Range(0, 3650*24*3_600_000), config.ZeroMeans("never"), envScopes, config.GroupOf("Secret rotation"))
	SetPasswordLength = config.NewInt("rotation.password.length", 32,
		config.Desc("Password length", "Characters of a generated value (random and database rotators), unless the variable sets its own."),
		config.Range(16, 256), envScopes, config.GroupOf("Secret rotation"))
	SetAlphabet = config.NewString("rotation.password.alphabet", "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789",
		config.Desc("Password characters", "The characters a generated value is drawn from. Only letters, digits and - . _ ~ are allowed, so a value never needs escaping inside a URL or SQL."),
		config.CheckedBy(CheckAlphabet), config.IsAdvanced(), envScopes, config.GroupOf("Secret rotation"))
	SetCloneSuffix = config.NewString("rotation.database.clone_suffix", "_kild",
		config.Desc("Second login suffix", "Alternating users: the second login is the first one's name plus this."),
		config.CheckedBy(func(s string) error {
			if s == "" || strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
				return fmt.Errorf("use lowercase letters, digits and _")
			}
			return nil
		}), config.IsAdvanced(), envScopes, config.GroupOf("Secret rotation"))
	SetPoll = config.NewDuration("rotation.poll", 15*time.Second,
		config.Desc("Progress check interval", "How often a running rotation looks at its deployments, and a waiting one checks whether it may go on."),
		config.UnitOf("ms"), config.Range(1_000, 600_000), config.IsAdvanced(), config.GroupOf("Secret rotation"))
	SetTick = config.NewDuration("rotation.tick", 5*time.Minute,
		config.Desc("Schedule check interval", "How often schedules and secret ages are checked."),
		config.UnitOf("ms"), config.Range(10_000, 24*3_600_000), config.IsAdvanced(), config.GroupOf("Secret rotation"))
	SetRevisionScan = config.NewInt("rotation.age.revision_scan", 300,
		config.Desc("Revisions read for ages", "How far back the history is read to find when a sealed value last changed. Older than that shows as \"at least\"."),
		config.Range(10, 100_000), config.IsAdvanced(), config.GroupOf("Secret rotation"))
)

// CheckAlphabet accepts only URL-unreserved characters (RFC 3986 2.3), at least 16 of them.
func CheckAlphabet(s string) error {
	seen := map[rune]bool{}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~", c)
		if !ok {
			return fmt.Errorf("%q is not allowed: use letters, digits and - . _ ~ only", c)
		}
		seen[c] = true
	}
	if len(seen) < 16 {
		return fmt.Errorf("use at least 16 different characters (got %d)", len(seen))
	}
	return nil
}
