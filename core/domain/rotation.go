package domain

import "time"

// Rotators a sealed variable can be rotated with (core/rotation, D205).
const (
	RotatorRandom   = "random"   // a new generated value
	RotatorDatabase = "database" // a new password set in the database first (alternating users)
	RotatorHook     = "hook"     // a function or a signed webhook makes and installs the value
)

// VariableRotation is a sealed variable's rotation settings, kept in the
// document so they are staged, versioned and copied like the value itself,
// plus what the last rotation left behind (core/rotation, D205). The
// schedule is an age: the value is rotated once it is EveryDays old.
type VariableRotation struct {
	Rotator   string `json:"rotator,omitempty" enum:"random,database,hook," doc:"How a new value is made. Empty: rotated by hand only (age warnings still apply)."`
	EveryDays int    `json:"everyDays,omitempty" doc:"Rotate once the value is this many days old. 0: only when asked (Rotate now)."`
	Length    int    `json:"length,omitempty" doc:"random, database: characters of a new password (0: rotation.password.length)."`
	// database
	Database string `json:"database,omitempty" doc:"database: the database resource whose login it is (default: the variable's own resource)."`
	UserVar  string `json:"userVar,omitempty" doc:"database: the variable next to this one that holds the login name (default: the name with PASSWORD changed to USER, e.g. POSTGRES_USER; root for *_ROOT_PASSWORD)."`
	// hook
	Hook       string `json:"hook,omitempty" doc:"hook: an https:// URL, or fn:<function resource id> for a function in this environment."`
	HookSecret string `json:"hookSecret,omitempty" doc:"hook: the Standard Webhooks signing secret, sealed. Never returned; the API shows whether it is set."`
	// What the last rotation left behind (written by the rotation itself).
	BaseLogin string     `json:"baseLogin,omitempty" doc:"database, alternating users: the original login."`
	Clone     string     `json:"clone,omitempty" doc:"database, alternating users: the second login Kild made. Only a login named here is reused."`
	RotatedAt *time.Time `json:"rotatedAt,omitempty" doc:"When Kild last rotated it."`
}
