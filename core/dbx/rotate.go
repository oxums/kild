package dbx

// Credential rotation SQL (core/rotation, D205). Kild's database rotator
// changes a login's password in the database before any service gets it,
// and keeps the old one working until every service moved on. How depends on
// the engine and on whose login it is, after AWS Secrets Manager's
// alternating-users strategy
// (https://docs.aws.amazon.com/secretsmanager/latest/userguide/tutorials_rotation-alternating.html)
// and MySQL's dual passwords
// (https://dev.mysql.com/doc/refman/8.0/en/password-management.html#dual-passwords):
//
//   - alternate (Postgres, not the administrator): two login roles, the
//     original and a clone that is a member of it and becomes it on login
//     (ALTER ROLE clone SET role = 'base'), so objects keep their owner.
//     Each rotation sets a new password on the login not in use, and the
//     one left behind gets PASSWORD NULL once nothing uses it.
//   - dual (MySQL 8.0.14 and later): ALTER USER … RETAIN CURRENT PASSWORD
//     keeps the old password as the secondary one until DISCARD OLD PASSWORD.
//   - copy (MariaDB, older MySQL, not the administrator): like alternate,
//     the clone a second user with the grants of the original copied from
//     SHOW GRANTS (MariaDB has no dual passwords); the login left behind
//     gets a random password nobody keeps.
//   - single (the administrator on Postgres and MariaDB): one login, the new
//     password set at once; connections opened with the old one keep working,
//     new ones need the new one (a short window).
//
// Postgres gets the password as a SCRAM-SHA-256 verifier (RFC 5802, RFC
// 7677), never in clear, so a server logging statements (log_statement =
// ddl) does not write it to its log; this needs Postgres 10 or later.
//
// Every statement is one statement (the clients refuse more) and every step
// can run twice. Login names are checked against a safe alphabet first and
// passwords come from rotation.password.alphabet (URL-safe characters), so
// quoting is belt and braces.

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Rotation strategies.
const (
	StrategyAlternate = "alternate"
	StrategyDual      = "dual"
	StrategyCopy      = "copy"
	StrategySingle    = "single"
)

// RotationStrategy picks how a login is rotated. version is the server's
// SELECT version() (Postgres: server_version) answer. "" means the engine
// cannot rotate logins (age warnings only).
func RotationStrategy(engine Engine, version string, admin bool) string {
	switch engine {
	case Postgres:
		if admin {
			return StrategySingle
		}
		return StrategyAlternate
	case MySQL:
		if !IsMariaDB(version) && versionAtLeast(version, 8, 0, 14) {
			return StrategyDual // the administrator too: no window at all
		}
		if admin {
			return StrategySingle
		}
		return StrategyCopy
	}
	return ""
}

// IsMariaDB reports whether a MySQL-family version string is MariaDB's.
func IsMariaDB(version string) bool { return strings.Contains(strings.ToLower(version), "mariadb") }

var versionNumber = regexp.MustCompile(`(\d+)(?:\.(\d+))?(?:\.(\d+))?`)

// versionAtLeast compares the leading major.minor.patch of v.
func versionAtLeast(v string, want ...int) bool {
	m := versionNumber.FindStringSubmatch(v)
	if m == nil {
		return false
	}
	for i, w := range want {
		n, _ := strconv.Atoi(m[i+1])
		if n != w {
			return n > w
		}
	}
	return true
}

// MaxLoginLength is the longest login name an engine accepts (Postgres 63
// bytes, MySQL 32 characters; MariaDB allows 80, 32 suits both).
func MaxLoginLength(engine Engine) int {
	if engine == Postgres {
		return 63
	}
	return 32
}

// CloneName is the second login of base: base+suffix, base cut to fit.
func CloneName(engine Engine, base, suffix string) string {
	if max := MaxLoginLength(engine) - len(suffix); len(base) > max && max > 0 {
		base = base[:max]
	}
	return base + suffix
}

var safeLogin = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var safeHost = regexp.MustCompile(`^[A-Za-z0-9_.%:-]+$`)

// CheckLogin refuses a login name Kild will not put in SQL.
func CheckLogin(engine Engine, name string) error {
	if !safeLogin.MatchString(name) || len(name) > MaxLoginLength(engine) {
		return fmt.Errorf("the login %q can't be rotated: Kild rotates logins of at most %d letters, digits, _ . and - (rename the login, or rotate it with a hook)", name, MaxLoginLength(engine))
	}
	return nil
}

func pgIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func sqlString(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", "''") + "'"
}
func pgString(s string) string           { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func myAccount(user, host string) string { return sqlString(user) + "@" + sqlString(host) }

// LoginRotator runs the rotation SQL on an administrator's connection.
type LoginRotator struct {
	c      Client
	engine Engine
}

// NewLoginRotator wraps an open administrator connection (Postgres or MySQL family).
func NewLoginRotator(c Client, engine Engine) *LoginRotator {
	return &LoginRotator{c: c, engine: engine}
}

// exec runs one statement; the password is cut out of any error.
func (r *LoginRotator) exec(ctx context.Context, stmt string, secrets ...string) error {
	_, err := r.c.Query(ctx, stmt, true)
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "•••")
		}
	}
	return errors.New(msg)
}

func (r *LoginRotator) rows(ctx context.Context, q string) ([][]any, error) {
	res, err := r.c.Query(ctx, q, false)
	if err != nil {
		return nil, err
	}
	return res.Rows, nil
}

// Version is the server's version string.
func (r *LoginRotator) Version(ctx context.Context) (string, error) {
	rows, err := r.rows(ctx, "SELECT version()")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) == 0 {
		return "", errors.New("the server did not say its version")
	}
	return fmt.Sprint(rows[0][0]), nil
}

// hosts lists the MySQL host parts of user (none: it does not exist).
func (r *LoginRotator) hosts(ctx context.Context, user string) ([]string, error) {
	rows, err := r.rows(ctx, "SELECT Host FROM mysql.user WHERE User = "+sqlString(user)+" ORDER BY Host")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, row := range rows {
		h := fmt.Sprint(row[0])
		if !safeHost.MatchString(h) {
			return nil, fmt.Errorf("the account %s@%s has a host part Kild will not put in SQL; rotate it with a hook instead", user, h)
		}
		out = append(out, h)
	}
	return out, nil
}

// Exists reports whether a login exists.
func (r *LoginRotator) Exists(ctx context.Context, login string) (bool, error) {
	if err := CheckLogin(r.engine, login); err != nil {
		return false, err
	}
	if r.engine == Postgres {
		rows, err := r.rows(ctx, "SELECT 1 FROM pg_roles WHERE rolname = "+pgString(login))
		return len(rows) > 0, err
	}
	hs, err := r.hosts(ctx, login)
	return len(hs) > 0, err
}

// Set makes password the one of login. With alternate and copy, login is
// base or its clone; a clone is made (or completed) from base when needed.
func (r *LoginRotator) Set(ctx context.Context, strategy, base, login, password string) error {
	for _, n := range []string{base, login} {
		if err := CheckLogin(r.engine, n); err != nil {
			return err
		}
	}
	if r.engine == Postgres {
		switch {
		case strategy == StrategySingle || login == base:
			v, err := ScramVerifier(password)
			if err != nil {
				return err
			}
			return r.exec(ctx, "ALTER ROLE "+pgIdent(login)+" WITH LOGIN PASSWORD "+pgString(v), password, v)
		case strategy == StrategyAlternate:
			v, err := ScramVerifier(password)
			if err != nil {
				return err
			}
			ok, err := r.Exists(ctx, login)
			if err != nil {
				return err
			}
			if !ok {
				if err := r.exec(ctx, "CREATE ROLE "+pgIdent(login)+" WITH LOGIN PASSWORD "+pgString(v)+" IN ROLE "+pgIdent(base), password, v); err != nil {
					return err
				}
			} else if err := r.exec(ctx, "ALTER ROLE "+pgIdent(login)+" WITH LOGIN PASSWORD "+pgString(v), password, v); err != nil {
				return err
			}
			if err := r.exec(ctx, "GRANT "+pgIdent(base)+" TO "+pgIdent(login)); err != nil { // a clone made before keeps its membership
				return err
			}
			return r.exec(ctx, "ALTER ROLE "+pgIdent(login)+" SET role = "+pgString(base)) // objects it creates belong to base
		}
		return fmt.Errorf("postgres has no %q rotation", strategy)
	}
	hosts, err := r.hosts(ctx, base)
	if err != nil {
		return err
	}
	if len(hosts) == 0 {
		return fmt.Errorf("there is no account named %s in the database: check the login variable", base)
	}
	for _, h := range hosts {
		switch {
		case strategy == StrategyDual:
			err = r.exec(ctx, "ALTER USER "+myAccount(login, h)+" IDENTIFIED BY "+sqlString(password)+" RETAIN CURRENT PASSWORD", password)
		case strategy == StrategySingle || login == base:
			err = r.exec(ctx, "ALTER USER "+myAccount(login, h)+" IDENTIFIED BY "+sqlString(password), password)
		case strategy == StrategyCopy:
			err = r.copyUser(ctx, base, login, h, password)
		default:
			err = fmt.Errorf("mysql has no %q rotation", strategy)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// scramIterations is Postgres's own default (scram_iterations).
const scramIterations = 4096

// ScramVerifier is password as Postgres stores it under SCRAM-SHA-256:
// SCRAM-SHA-256$<iterations>:<salt>$<StoredKey>:<ServerKey>. The password
// is used as is (no SASLprep): generated passwords are ASCII.
func ScramVerifier(password string) (string, error) {
	return scramVerifier(password, rand.Text()[:16])
}

func scramVerifier(password, salt string) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, []byte(salt), scramIterations, sha256.Size)
	if err != nil {
		return "", err
	}
	mac := func(msg string) []byte { h := hmac.New(sha256.New, salted); h.Write([]byte(msg)); return h.Sum(nil) }
	stored := sha256.Sum256(mac("Client Key"))
	b := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, b([]byte(salt)), b(stored[:]), b(mac("Server Key"))), nil
}

// copyUser makes (or updates) login@host with password and base@host's grants.
func (r *LoginRotator) copyUser(ctx context.Context, base, login, host, password string) error {
	if err := r.exec(ctx, "CREATE USER IF NOT EXISTS "+myAccount(login, host)+" IDENTIFIED BY "+sqlString(password), password); err != nil {
		return err
	}
	if err := r.exec(ctx, "ALTER USER "+myAccount(login, host)+" IDENTIFIED BY "+sqlString(password), password); err != nil {
		return err
	}
	rows, err := r.rows(ctx, "SHOW GRANTS FOR "+myAccount(base, host))
	if err != nil {
		return err
	}
	for _, row := range rows {
		g, ok := CopyGrant(fmt.Sprint(row[0]), base, host, login)
		if !ok {
			continue
		}
		if err := r.exec(ctx, g); err != nil {
			return fmt.Errorf("copying the grant %q to %s: %w", g, login, err)
		}
	}
	return nil
}

var grantee = regexp.MustCompile(`\s+TO\s+(['"` + "`" + `])([^'"` + "`" + `]*)['"` + "`" + `]@(['"` + "`" + `])([^'"` + "`" + `]*)['"` + "`" + `]`)

// CopyGrant rewrites one SHOW GRANTS line of base@host for login: the
// grantee replaced, any IDENTIFIED … clause (MariaDB prints the password
// hash there) dropped. ok is false for a line that is not a grant to base.
func CopyGrant(line, base, host, login string) (string, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(strings.ToUpper(line), "GRANT ") {
		return "", false
	}
	m := grantee.FindStringSubmatchIndex(line)
	if m == nil || line[m[4]:m[5]] != base || line[m[8]:m[9]] != host {
		return "", false
	}
	rest := line[m[1]:]
	if i := strings.Index(strings.ToUpper(rest), " IDENTIFIED "); i >= 0 {
		after := rest[i+len(" IDENTIFIED "):]
		if j := strings.Index(strings.ToUpper(after), " WITH "); j >= 0 {
			rest = rest[:i] + after[j:]
		} else {
			rest = rest[:i]
		}
	}
	return line[:m[0]] + " TO " + myAccount(login, host) + rest, true
}

// Restore makes old the working password of login again: single sets it
// back; dual makes it the primary one (the new one stays secondary until the
// next rotation or Retire). alternate and copy need nothing: the old login
// was never changed.
func (r *LoginRotator) Restore(ctx context.Context, strategy, login, old string) error {
	switch strategy {
	case StrategySingle:
		return r.Set(ctx, strategy, login, login, old)
	case StrategyDual:
		return r.Set(ctx, strategy, login, login, old)
	}
	return nil
}

// Retire ends a password nobody uses any more: alternate gives the login
// PASSWORD NULL, copy a random password nobody keeps, dual discards the
// secondary password. single has nothing left to retire.
func (r *LoginRotator) Retire(ctx context.Context, strategy, login string) error {
	if err := CheckLogin(r.engine, login); err != nil {
		return err
	}
	switch strategy {
	case StrategyAlternate:
		return r.exec(ctx, "ALTER ROLE "+pgIdent(login)+" WITH PASSWORD NULL")
	case StrategyDual, StrategyCopy:
		hosts, err := r.hosts(ctx, login)
		if err != nil {
			return err
		}
		for _, h := range hosts {
			if strategy == StrategyDual {
				err = r.exec(ctx, "ALTER USER "+myAccount(login, h)+" DISCARD OLD PASSWORD")
			} else {
				throwaway := rand.Text()
				err = r.exec(ctx, "ALTER USER "+myAccount(login, h)+" IDENTIFIED BY "+sqlString(throwaway), throwaway)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// CurrentUser is the role a fresh session acts as (Postgres: current_user,
// which a role's SET role changes; MySQL: CURRENT_USER() without the host).
func CurrentUser(ctx context.Context, c Client) (string, error) {
	res, err := c.Query(ctx, "SELECT current_user", false)
	if err != nil {
		return "", err
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return "", errors.New("the server did not say who is logged in")
	}
	u, _, _ := strings.Cut(fmt.Sprint(res.Rows[0][0]), "@")
	return u, nil
}
