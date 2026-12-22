package sqlapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/lu2000luk/kild/core/dataapi"
)

// problem is an answer that is not rows (RFC 9457).
type problem struct {
	Status    int    `json:"status"` // 0: the client is gone, nothing is sent
	Code      string `json:"code"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Statement int    `json:"statement,omitempty"` // in a batch, from 1
	Reason    string `json:"reason,omitempty"`    // the code it would have outside a batch
	SQLState  string `json:"sqlState,omitempty"`
	Number    uint16 `json:"number,omitempty"` // MySQL's own

	retry   int   // seconds, for Retry-After
	partial bool  // the rows read so far belong to it
	cause   error // for Kild's log, never for the function
}

func (p *problem) Error() string { return p.Title + ": " + p.Detail }

const (
	codeLeft = "client_left"
	pgDenied = "42501"
)

// unavailable is why the database could not be used at all. What the driver
// says names hosts and the administrator, so only Kild's log gets it.
func unavailable(ctx context.Context, err error) error {
	var refusal *dataapi.Refusal
	if errors.As(err, &refusal) {
		return &problem{Status: refusal.Status, Code: refusal.Code, Title: refusal.Title, Detail: refusal.Detail}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The database cannot be used right now", retry: 5, cause: err,
		Detail: "Kild could not connect to it, or could not make the function's role in it. Nothing was run. Retry in a moment. When it stays like this, look at the database's page (is it running, does it have free connections?) and at Kild's own log, which has the reason."}
}

// loginRefused: the role is gone, or its password is not the one we derive.
func loginRefused(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code == "28P01" || pe.Code == "28000"
	}
	var me *mysql.MySQLError
	return errors.As(err, &me) && slices.Contains([]uint16{1044, 1045, 1698}, me.Number)
}

// answered: the database itself said no, so nothing was kept. Otherwise the
// connection broke, and it may have been.
func answered(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Severity == "ERROR"
	}
	var me *mysql.MySQLError
	return errors.As(err, &me) && !slices.Contains(mysqlEnded, me.Number)
}

// mysqlEnded: 1053 the server stops, 1317 the statement was interrupted, 1927
// and 3169 the connection was killed.
var mysqlEnded = []uint16{1053, 1317, 1927, 3169}

// account is how MySQL names a login in its messages: with the address of
// Kild's server, which is not for the function.
var account = regexp.MustCompile(`'?kild_fn_[0-9a-f]+'?@'[^']*'`)

// fromDatabase is an error of the statement in words for the function. The
// database's own message is useful and is passed on, and so is Postgres's HINT,
// which has the same author. DETAIL and CONTEXT can hold other rows' data and
// are not.
func fromDatabase(err error, t target) *problem {
	var pe *pgconn.PgError
	var me *mysql.MySQLError
	no := &problem{Status: http.StatusUnprocessableEntity, Code: "sql_failed", Title: "The database refused the statement"}
	said, fix := "", "Correct the statement or the values in params, and send it again."
	switch {
	case errors.As(err, &pe):
		no.SQLState = pe.Code
		said = pe.Message
		if pe.Position > 0 {
			said += fmt.Sprintf(" (at character %d)", pe.Position)
		}
		said = sentence(said)
		if pe.Hint != "" {
			said += " " + sentence(pe.Hint)
		}
		switch pe.Code {
		case pgDenied:
			no.denied()
			fix = fmt.Sprintf("The function has a role of its own here, which may read and change the tables of the schemas in dataapi.sql.schemas (%s). Add the schema of a table elsewhere to that setting. A table that was just made is there after dataapi.sql.grant_interval (%s). A view shows what its owner may see, so Kild leaves that one to you: GRANT SELECT ON <view> TO %s.", t.schemas, t.regrant, t.role)
		case "40001", "40P01":
			no.conflict()
			fix = insteadRetry
		case "57014", "25P03", "25P04":
			no.stopped()
			fix = insteadWait
		case "55P03": // NOWAIT, lock_timeout
			no.conflict()
			fix = insteadRetry
		case "57P01", "57P02", "57P03", "53300":
			return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The database is busy or restarting", SQLState: pe.Code, retry: 5,
				Detail: said + " Nothing of this request was kept. Retry in a moment."}
		case "42P01", "42703", "42883", "3F000":
			fix = fmt.Sprintf("Check the name. One that is not in %s needs its schema before it.", t.schemas)
		case "08P01", "42P02":
			fix = "Give params one value for each $1, $2 in the statement."
		case "42P18", "42804", "22P02":
			fix = "Say the type of a parameter with a cast: $1::int4."
		case "25006":
			fix = `Either the request says "readOnly": true (leave it out to change data), or the project's databases have used up their storage and take no changes until there is room.`
		default:
			if c := pe.Code[:min(2, len(pe.Code))]; c == "53" || c == "58" || c == "XX" {
				return exhausted(said, pe.Code, 0)
			}
		}
	case errors.As(err, &me):
		no.SQLState, no.Number = strings.Trim(string(me.SQLState[:]), "\x00"), me.Number
		said = sentence(account.ReplaceAllString(me.Message, "the function's role"))
		switch me.Number {
		case 1044, 1045, 1142, 1143, 1227, 1370:
			no.denied()
			fix = "The function has a user of its own here, which may read and change the tables of its database and nothing else, and Kild takes back what it is given beyond that. Keep what it needs in this database, or show it here with a view."
		case 1020, 1205, 1213, 3572: // the last: NOWAIT
			no.conflict()
			fix = insteadRetry
		case 1317, 1969, 3024:
			no.stopped()
			fix = insteadWait
		case 1040, 1053, 1203, 1226, 1927, 3169:
			return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The database is busy or restarting", SQLState: no.SQLState, Number: me.Number, retry: 5,
				Detail: said + " Nothing of this request was kept. Retry in a moment."}
		case 1021, 1037, 1038, 1041, 1114: // no disk or memory left
			return exhausted(said, no.SQLState, me.Number)
		case 1054, 1146, 1305:
			fix = "Check the name, and that it is in this database."
		case 1792:
			fix = `The request says "readOnly": true. Leave it out to change data.`
		}
	default:
		return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The connection to the database broke", retry: 1, cause: err,
			Detail: "It ended before the statement did (did the database restart?), so nothing of this request was kept. Retry in a moment."}
	}
	no.Detail = said + " " + fix
	return no
}

// exhausted is a failure that is the server's and not the statement's.
func exhausted(said, state string, number uint16) *problem {
	return &problem{Status: http.StatusServiceUnavailable, Code: "sql_unavailable", Title: "The database could not do it", SQLState: state, Number: number, retry: 5,
		Detail: said + " Nothing of this request was kept. Look at the database's page: is its disk full, or its memory? Its own log has more."}
}

const (
	insteadRetry = "Another transaction was in the way, and nothing of this request was kept. Send it again: it usually works the second time. When it keeps happening, change rows in the same order everywhere."
	insteadWait  = "It was ended, by a time limit or by the database's administrator, and nothing of this request was kept. Look at the statement with EXPLAIN, or split it into smaller ones."
)

func (p *problem) denied() {
	p.Status, p.Code, p.Title = http.StatusForbidden, "sql_permission", "The function may not do this in the database"
}

func (p *problem) conflict() {
	p.Status, p.Code, p.Title, p.retry = http.StatusConflict, "sql_retry", "Another transaction was in the way", 1
}

func (p *problem) stopped() {
	p.Status, p.Code, p.Title = http.StatusGatewayTimeout, "sql_timeout", "The statement was ended before it was done"
}

func sentence(s string) string {
	if s == "" || strings.HasSuffix(s, ".") {
		return s
	}
	return s + "."
}
