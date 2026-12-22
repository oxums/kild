package sqlapi

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// The second wall (the first is the role's rights): check reads a statement as
// the server's own lexer would and lets only those through that read or change
// rows. What it relies on, the first word, stands before every text and quoted
// name, so no setting that changes how those are read (standard_conforming_strings,
// sql_mode) can move it. Where it cannot tell, it refuses.

var (
	postgresVerbs = []string{"SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "WITH", "VALUES", "TABLE", "EXPLAIN"}
	mysqlVerbs    = []string{"SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "WITH", "VALUES", "TABLE", "EXPLAIN", "SHOW", "DESCRIBE", "DESC"}
)

// instead says what to do in place of a statement that is refused.
var instead = map[string]string{
	"BEGIN": insteadTx, "START": insteadTx, "COMMIT": insteadTx, "END": insteadTx, "ROLLBACK": insteadTx, "ABORT": insteadTx,
	"SAVEPOINT": insteadTx, "RELEASE": insteadTx, "XA": insteadTx,
	"SET": insteadSet, "RESET": insteadSet, "DISCARD": insteadSet, "USE": insteadSet,
	"COPY": insteadFile, "LOAD": insteadFile, "IMPORT": insteadFile,
	"CREATE": insteadDDL, "ALTER": insteadDDL, "DROP": insteadDDL, "TRUNCATE": insteadDDL, "RENAME": insteadDDL, "COMMENT": insteadDDL,
	"GRANT": insteadDDL, "REVOKE": insteadDDL, "VACUUM": insteadDDL, "ANALYZE": insteadDDL, "REINDEX": insteadDDL, "REFRESH": insteadDDL,
	"DO": insteadCall, "CALL": insteadCall, "PREPARE": insteadCall, "EXECUTE": insteadCall, "DEALLOCATE": insteadCall, "HANDLER": insteadCall,
	"DECLARE": insteadCall, "FETCH": insteadCall,
	"LOCK": "Lock the rows with SELECT ... FOR UPDATE at the start of a batch.", "UNLOCK": "Locks end with the request.",
	"LISTEN": insteadListen, "NOTIFY": insteadListen, "UNLISTEN": insteadListen,
	"SHOW": "Use SELECT current_setting('name').",
}

const (
	insteadTx     = "A request is a transaction already: put the statements that belong together in one, POST /v1/data/sql/{database}/batch."
	insteadSet    = "Every request starts with a clean session, so write what you need into the statement itself."
	insteadFile   = "Read with SELECT and write with INSERT, which takes many rows at once. The database's files cannot be reached from here."
	insteadDDL    = "The function's role may not change tables or rights. Do it as the database's owner: in the Data view, or in your migrations."
	insteadCall   = "Send the statement itself, with its values in params; a function can be called with SELECT."
	insteadListen = "Use a queue, or a key-value store's watch, to be told about changes."
)

// check returns the word that says what q does, or why it may not run.
func check(mysql bool, q string) (verb string, no *problem) {
	verbs := postgresVerbs
	if mysql {
		verbs = mysqlVerbs
		// These comments are code to the server. Looked for in the raw text, because
		// what is inside quotes depends on sql_mode.
		if strings.Contains(q, "/*!") || strings.Contains(q, "/*M!") {
			return "", refused("the comment /*! ... */", "MySQL runs what is in it. Write it without the comment, and a text that has these characters as a parameter.")
		}
	}
	if strings.Contains(q, "\x00") {
		return "", unreadable("there is a zero byte in it, where the text ends for the server")
	}
	l := lexer{s: q, mysql: mysql}
	first, last, ended, depth, top := "", "", false, 0, 0
	explained := false // the statement that EXPLAIN is about has begun
	for {
		t, err := l.next()
		if err != nil {
			return "", unreadable(err.Error())
		}
		if t == (token{}) {
			break
		}
		switch {
		case t.other == ';':
			ended = true
		case ended:
			return "", &problem{Status: http.StatusBadRequest, Code: "sql_one_statement", Title: "More than one statement",
				Detail: "Something follows the semicolon, and one query is one statement. Nothing was run. Send several as a batch, which is one transaction: POST /v1/data/sql/{database}/batch with {\"queries\": [...]}. A value with a semicolon in it goes into params."}
		case first == "":
			if t.other == '(' {
				break
			}
			if !slices.Contains(verbs, t.word) {
				word := t.word
				if word == "" {
					word = fmt.Sprintf("a statement that starts with %c", t.other)
				}
				return "", refused(word, instead[word])
			}
			first, verb, top = t.word, t.word, depth
		case verb == "WITH" && depth == top && slices.Contains([]string{"SELECT", "INSERT", "UPDATE", "DELETE", "MERGE", "VALUES", "TABLE"}, t.word):
			verb = t.word
		case t.word == "INTO" && !mysql && last != "INSERT" && last != "MERGE":
			return "", refused("SELECT ... INTO", "It makes a table, which the function's role may not. INSERT INTO ... SELECT fills one that exists. A column named into needs quotes.")
		case (t.word == "OUTFILE" || t.word == "DUMPFILE") && mysql:
			return "", refused("INTO "+t.word, insteadFile)
		case (t.word == "ANALYZE" || t.word == "ANALYSE") && (first == "EXPLAIN" || strings.HasPrefix(first, "DESC")):
			return "", refused(first+" ANALYZE", "It runs the statement. Send EXPLAIN without ANALYZE, or the statement itself.")
		case first == "EXPLAIN" && !mysql && !explained:
			switch {
			case slices.Contains(postgresVerbs, t.word) && t.word != "EXPLAIN":
				explained = true
			case t.other == '"': // ("analyze") is ANALYZE too
				return "", refused("EXPLAIN with a quoted option", "An option's name needs no quotes.")
			case depth == top && t.word != "" && t.word != "VERBOSE": // CREATE TABLE AS, EXECUTE
				return "", refused("EXPLAIN "+t.word, instead[t.word])
			}
		}
		switch t.other {
		case '(':
			depth++
		case ')':
			depth--
		}
		last = t.word
	}
	if first == "" {
		return "", &problem{Status: http.StatusBadRequest, Code: "invalid", Title: "No statement", Detail: `"query" is missing, or has only spaces and comments in it. Send {"query": "select 1"}.`}
	}
	return verb, nil
}

func unreadable(why string) *problem {
	return &problem{Status: http.StatusBadRequest, Code: "sql_unreadable", Title: "Kild cannot tell where this statement ends",
		Detail: "It was not sent to the database: " + why + ". Send texts as parameters instead of quoting them in the statement."}
}

func refused(what, instead string) *problem {
	if instead == "" {
		instead = "Statements that read or change rows are: SELECT, INSERT, UPDATE, DELETE, WITH, VALUES, TABLE, MERGE (Postgres), REPLACE (MySQL), and EXPLAIN."
	}
	return &problem{Status: http.StatusForbidden, Code: "sql_not_allowed", Title: "SQL over HTTP does not run " + what, Detail: "Nothing was run. " + instead}
}

// token is a bare word in capitals, or another character: a quote stands for
// all that is quoted. The zero token is the end.
type token struct {
	word  string
	other byte
}

type lexer struct {
	s      string
	i      int
	mysql  bool
	escape bool // the next '...' takes backslashes: E'...' in Postgres, and what continues it on another line
}

var dollarTag = regexp.MustCompile(`^\$(?:[A-Za-z_\x{80}-\x{10FFFF}][A-Za-z0-9_\x{80}-\x{10FFFF}]*)?\$`)

func (l *lexer) at(i int) byte {
	if l.i+i < len(l.s) {
		return l.s[l.i+i]
	}
	return 0
}

func (l *lexer) next() (token, error) {
	for l.i < len(l.s) {
		c := l.at(0)
		switch {
		case c == ' ' || c >= '\t' && c <= '\r':
			l.i++
		// MySQL's -- needs a space or a control character after it.
		case c == '-' && l.at(1) == '-' && (!l.mysql || l.at(2) <= ' ' || l.at(2) == 0x7f), c == '#' && l.mysql:
			ends := "\n\r"
			if l.mysql {
				ends = "\n"
			}
			n := strings.IndexAny(l.s[l.i:], ends)
			if n < 0 {
				n = len(l.s) - l.i
			}
			l.i += n
		case c == '/' && l.at(1) == '*':
			if !l.comment() {
				return token{}, errors.New("a comment has no */")
			}
		case c == '\'' || c == '"' || c == '`' && l.mysql:
			if !l.quoted(c, l.mysql && c != '`' || l.escape && c == '\'') {
				return token{}, fmt.Errorf("a %c is not closed", c)
			}
			if c != '\'' {
				l.escape = false
			}
			return token{other: c}, nil
		case c == '$' && !l.mysql && dollarTag.MatchString(l.s[l.i:]):
			tag := dollarTag.FindString(l.s[l.i:])
			n := strings.Index(l.s[l.i+len(tag):], tag)
			if n < 0 {
				return token{}, fmt.Errorf("a %s is not closed", tag)
			}
			l.i += n + 2*len(tag)
			l.escape = false
			return token{other: '$'}, nil
		case wordByte(c) || c == '$' && l.mysql:
			start := l.i
			number := c >= '0' && c <= '9'
			for wordByte(l.at(0)) || l.at(0) == '$' && (l.mysql || !number) || l.at(0) == '.' && number {
				l.i++
			}
			if number && l.at(0) == '$' {
				return token{}, errors.New("a $ follows a number directly (put a space between them)")
			}
			word := strings.ToUpper(l.s[start:l.i])
			if l.escape = word == "E" && !l.mysql && l.at(0) == '\''; l.escape {
				continue
			}
			return token{word: word}, nil
		default:
			l.i++
			l.escape = false
			return token{other: c}, nil
		}
	}
	return token{}, nil
}

func wordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

// comment skips /* ... */, which Postgres nests and MySQL does not. false: it has no end.
func (l *lexer) comment() bool {
	l.i += 2
	for depth := 1; l.i < len(l.s); {
		switch {
		case l.at(0) == '*' && l.at(1) == '/':
			l.i += 2
			if depth--; depth == 0 {
				return true
			}
		case l.at(0) == '/' && l.at(1) == '*' && !l.mysql:
			l.i += 2
			depth++
		default:
			l.i++
		}
	}
	return false
}

// quoted skips what is between two q; a doubled one, or one behind a backslash, is part of it.
func (l *lexer) quoted(q byte, backslash bool) bool {
	for l.i++; l.i < len(l.s); l.i++ {
		switch {
		case l.at(0) == '\\' && backslash:
			l.i++
		case l.at(0) == q && l.at(1) == q:
			l.i++
		case l.at(0) == q:
			l.i++
			return true
		}
	}
	return false
}
