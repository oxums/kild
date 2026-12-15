package dbx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// Error codes.
const (
	CodeUnreachable        = "unreachable"
	CodeAuthFailed         = "auth_failed"
	CodeTimeout            = "timeout"
	CodeReadOnly           = "read_only"
	CodeSyntax             = "syntax"
	CodeNotFound           = "not_found"
	CodeMultipleStatements = "multiple_statements"
	CodeUnsupported        = "unsupported"
	CodeQueryFailed        = "query_failed"
)

// Error is every failure Open, Objects, Browse and Query return.
type Error struct {
	Code   string
	Title  string // what happened, short
	Detail string // why (includes the driver's message)
	Fix    string // how to fix it
	Err    error
}

func (e *Error) Error() string {
	s := e.Title
	if e.Detail != "" {
		s += ": " + e.Detail
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// passwordVar names the variable that seeds each engine's password on first start.
var passwordVar = map[Engine]string{
	Postgres: "POSTGRES_PASSWORD",
	MySQL:    "MYSQL_PASSWORD (or MARIADB_PASSWORD / MYSQL_ROOT_PASSWORD)",
	Redis:    "REDIS_PASSWORD",
	Mongo:    "MONGO_INITDB_ROOT_PASSWORD",
}

var passwordSQL = map[Engine]string{
	Postgres: "ALTER USER <user> PASSWORD '<new>'",
	MySQL:    "ALTER USER '<user>'@'%' IDENTIFIED BY '<new>'",
	Redis:    "CONFIG SET requirepass <new> (or ACL SETUSER)",
	Mongo:    "db.changeUserPassword('<user>', '<new>') in the admin database",
}

// redact removes the password from driver messages.
func (t *target) redact(s string) string {
	if t.password != "" && len(t.password) > 2 {
		s = strings.ReplaceAll(s, t.password, "xxxxx")
	}
	return s
}

func (t *target) wrap(code, title, detail, fix string, err error) *Error {
	return &Error{Code: code, Title: title, Detail: t.redact(detail), Fix: fix, Err: err}
}

func msg(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func (t *target) unreachable(err error) *Error {
	return t.wrap(CodeUnreachable, fmt.Sprintf("Couldn't reach the database at %s", t.host), msg(err),
		"Check the database is running (its node shows Running) and redeploy it if it crashed. If it is running, check its private hostname and port in the connection URL.", err)
}

// startVar names the variable CouchDB and Qdrant read on every start (not only the first).
var startVar = map[Engine]string{
	CouchDB: "COUCHDB_USER / COUCHDB_PASSWORD",
	Qdrant:  "QDRANT__SERVICE__API_KEY",
}

func (t *target) authFailed(err error) *Error {
	if v := startVar[t.engine]; v != "" {
		return t.wrap(CodeAuthFailed, fmt.Sprintf("The database at %s refused Kild's credentials", t.host), msg(err),
			fmt.Sprintf("The explorer logs in with %s from the database's variables, and the running server reads them only when it starts. If you changed them since, redeploy the database so it picks them up; otherwise check nobody changed them inside the server.", v), err)
	}
	who := t.user
	if who == "" {
		who = "default"
	}
	return t.wrap(CodeAuthFailed, fmt.Sprintf("The database at %s refused the credentials of user %q", t.host, who), msg(err),
		fmt.Sprintf("The password in the connection URL doesn't match the one stored in the database. This usually means %s was changed after the data directory was created: the image reads it only on first start. Set the variable back to its old value, or change the password inside the database (%s) to match it.", passwordVar[t.engine], passwordSQL[t.engine]), err)
}

func (t *target) connectTimeout(err error) *Error {
	return t.wrap(CodeTimeout, fmt.Sprintf("Connecting to %s took longer than %s", t.host, t.o.ConnectTimeout), msg(err),
		"Check the database is running and not overloaded (its node shows Running and its CPU isn't pinned). If it is slow to accept connections, raise the config entry db.explorer.connect_timeout.", err)
}

func (t *target) timeout(err error) *Error {
	return t.wrap(CodeTimeout, fmt.Sprintf("The statement ran longer than %s and was stopped", t.o.StatementTimeout), msg(err),
		"Make it cheaper (add a WHERE or LIMIT, or an index on the filtered columns), or raise the config entry db.explorer.statement_timeout.", err)
}

func (t *target) readOnly(reason string, err error) *Error {
	if reason == "" {
		reason = "The database refused it because the explorer runs statements read-only unless Write mode is on."
	}
	return t.wrap(CodeReadOnly, "This statement writes", reason, "Turn on Write mode and confirm to run it.", err)
}

func (t *target) syntax(err error) *Error {
	return t.wrap(CodeSyntax, "The database couldn't parse the statement", msg(err),
		"Fix the statement near the place the message points to, then run it again.", err)
}

func (t *target) multiple(err error) *Error {
	return t.wrap(CodeMultipleStatements, "Only one statement can run at a time", "The text holds more than one statement. "+msg(err),
		"Run the statements one by one, or select only the statement you want to run.", err)
}

func (t *target) notFound(title, detail, fix string, err error) *Error {
	return t.wrap(CodeNotFound, title, detail, fix, err)
}

func (t *target) failed(err error, fix string) *Error {
	if fix == "" {
		fix = "Read the database's message above, fix the statement and run it again."
	}
	return t.wrap(CodeQueryFailed, "The database returned an error", msg(err), fix, err)
}

func (t *target) unsupported(title, detail, fix string) *Error {
	return t.wrap(CodeUnsupported, title, detail, fix, nil)
}

func (t *target) canceled(err error) *Error {
	return t.wrap(CodeQueryFailed, "The request was cancelled before the database answered", msg(err),
		"Run it again. If you closed the page or lost the connection, nothing more is needed.", err)
}

func (t *target) permission(err error) *Error {
	return t.wrap(CodeQueryFailed, fmt.Sprintf("User %q isn't allowed to do this", t.user), msg(err),
		"Connect with a user that has the privilege (for example the database owner), or grant it to this user.", err)
}

// generic maps errors every driver shares: deadlines, cancellation, network.
func (t *target) generic(err error, connecting bool) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	var ne net.Error
	switch {
	case isCtxTimeout(err) || (errors.As(err, &ne) && ne.Timeout()):
		if connecting {
			return t.connectTimeout(err), true
		}
		return t.timeout(err), true
	case errors.Is(err, context.Canceled):
		return t.canceled(err), true
	}
	var op *net.OpError
	var dns *net.DNSError
	if errors.As(err, &op) || errors.As(err, &dns) {
		return t.unreachable(err), true
	}
	return nil, false
}
