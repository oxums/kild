package dbx

import (
	"fmt"
	"strings"
)

// tok is one SQL token. Keywords and bare identifiers are upper-cased in word;
// quoted identifiers and literals are kept out of word so they never match a
// keyword.
type tok struct {
	word  string // upper-cased bare word, empty otherwise
	punct byte   // '(', ')', ',', … ; 0 for words and literals
	depth int    // parenthesis depth before this token
}

// splitSQL lexes text into statements, skipping comments and literals.
// mysql switches dialect: # comments, backslash escapes, "…" strings, `…`
// identifiers and /*! executable comments; otherwise Postgres: nested block
// comments, E'…' strings, $tag$…$tag$ bodies and "…" identifiers.
func splitSQL(text string, mysql bool) [][]tok {
	var stmts [][]tok
	var cur []tok
	depth, block := 0, 0 // block: BEGIN/CASE … END nesting inside CREATE bodies
	flush := func() {
		if len(cur) > 0 {
			stmts = append(stmts, cur)
		}
		cur, depth, block = nil, 0, 0
	}
	n := len(text)
	for i := 0; i < n; {
		ch := text[i]
		switch {
		case ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v':
			i++
		case ch == '-' && i+1 < n && text[i+1] == '-' && (!mysql || i+2 >= n || text[i+2] <= ' '):
			i = skipLine(text, i)
		case ch == '#' && mysql:
			i = skipLine(text, i)
		case ch == '/' && i+1 < n && text[i+1] == '*':
			if mysql && i+2 < n && (text[i+2] == '!' || text[i+2] == '+') {
				// Executable comment: its body runs, so it is lexed as code.
				i += 3
				for i < n && text[i] >= '0' && text[i] <= '9' {
					i++
				}
				continue
			}
			i = skipBlock(text, i, !mysql)
		case ch == '*' && mysql && i+1 < n && text[i+1] == '/':
			i += 2 // end of an executable comment
		case ch == '\'':
			backslash := mysql
			if !mysql && len(cur) > 0 && i > 0 && (text[i-1] == 'E' || text[i-1] == 'e') && cur[len(cur)-1].word == "E" {
				cur = cur[:len(cur)-1] // E'…' escape string prefix
				backslash = true
			}
			i = skipQuoted(text, i, '\'', backslash)
			cur = append(cur, tok{depth: depth})
		case ch == '"':
			i = skipQuoted(text, i, '"', mysql)
			cur = append(cur, tok{depth: depth})
		case ch == '`' && mysql:
			i = skipQuoted(text, i, '`', false)
			cur = append(cur, tok{depth: depth})
		case ch == '$' && !mysql && dollarTag(text, i) != "":
			tag := dollarTag(text, i)
			end := strings.Index(text[i+len(tag):], tag)
			if end < 0 {
				i = n
			} else {
				i += len(tag) + end + len(tag)
			}
			cur = append(cur, tok{depth: depth})
		case isWordStart(ch):
			j := i + 1
			for j < n && isWordPart(text[j]) {
				j++
			}
			w := strings.ToUpper(text[i:j])
			i = j
			if len(cur) > 0 && cur[0].word == "CREATE" {
				switch {
				case w == "CASE", w == "BEGIN" && nextWord(text, i) != "WORK" && (mysql || nextWord(text, i) == "ATOMIC"):
					block++
				case w == "END" && block > 0 && !contains([]string{"IF", "LOOP", "WHILE", "REPEAT"}, nextWord(text, i)):
					block--
				}
			}
			cur = append(cur, tok{word: w, depth: depth})
		case ch == ';':
			i++
			if block == 0 {
				flush()
			}
		case ch == '(':
			cur = append(cur, tok{punct: ch, depth: depth})
			depth++
			i++
		case ch == ')':
			if depth > 0 {
				depth--
			}
			cur = append(cur, tok{punct: ch, depth: depth})
			i++
		default:
			cur = append(cur, tok{punct: ch, depth: depth})
			i++
		}
	}
	flush()
	return stmts
}

func skipLine(s string, i int) int {
	for i < len(s) && s[i] != '\n' {
		i++
	}
	return i
}

func skipBlock(s string, i int, nested bool) int {
	level := 0
	for i < len(s) {
		switch {
		case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			if level == 0 || nested {
				level++
			}
			i += 2
		case s[i] == '*' && i+1 < len(s) && s[i+1] == '/':
			level--
			i += 2
			if level == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

// skipQuoted skips a quoted run starting at s[i]==q; doubled quotes escape,
// and so do backslashes when backslash is set.
func skipQuoted(s string, i int, q byte, backslash bool) int {
	i++
	for i < len(s) {
		switch {
		case backslash && s[i] == '\\':
			i += 2
		case s[i] == q && i+1 < len(s) && s[i+1] == q:
			i += 2
		case s[i] == q:
			return i + 1
		default:
			i++
		}
	}
	return i
}

// dollarTag returns "$tag$" when s[i:] starts a Postgres dollar quote.
func dollarTag(s string, i int) string {
	j := i + 1
	for j < len(s) && (isWordStart(s[j]) || (j > i+1 && s[j] >= '0' && s[j] <= '9')) {
		j++
	}
	if j < len(s) && s[j] == '$' {
		return s[i : j+1]
	}
	return ""
}

func isWordStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80 || (c >= '0' && c <= '9')
}

func isWordPart(c byte) bool { return isWordStart(c) || c == '$' }

// nextWord peeks at the next bare word after position i (comments not skipped).
func nextWord(s string, i int) string {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	j := i
	for j < len(s) && isWordPart(s[j]) {
		j++
	}
	return strings.ToUpper(s[i:j])
}

// statementCount is how many statements text holds (comments and blank
// statements don't count).
func statementCount(text string, mysql bool) int { return len(splitSQL(text, mysql)) }

func firstWord(t []tok) string {
	for _, x := range t {
		if x.word != "" {
			return x.word
		}
		if x.punct != '(' {
			return ""
		}
	}
	return ""
}

func classifySQL(text string, mysql bool) Classification {
	stmts := splitSQL(text, mysql)
	var out Classification
	for _, s := range stmts {
		c := classifyStmt(s)
		out.Write = out.Write || c.Write
		if c.Dangerous && !out.Dangerous {
			out.Dangerous, out.Reason = true, c.Reason
		}
		if out.Reason == "" {
			out.Reason = c.Reason
		}
	}
	return out
}

var readVerbs = map[string]bool{"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "DESCRIBE": true, "DESC": true, "HELP": true}

// Functions that change state even inside a SELECT (Postgres).
var sideEffectFuncs = map[string]bool{
	"PG_TERMINATE_BACKEND": true, "PG_CANCEL_BACKEND": true, "PG_RELOAD_CONF": true, "PG_ROTATE_LOGFILE": true,
	"SET_CONFIG": true, "SETVAL": true, "NEXTVAL": true, "LO_UNLINK": true, "LO_IMPORT": true, "LO_EXPORT": true,
	"DBLINK_EXEC": true, "PG_SWITCH_WAL": true, "PG_PROMOTE": true, "PG_DROP_REPLICATION_SLOT": true,
	"PG_CREATE_LOGICAL_REPLICATION_SLOT": true, "PG_CREATE_PHYSICAL_REPLICATION_SLOT": true,
	"PG_ADVISORY_LOCK": true, "PG_ADVISORY_XACT_LOCK": true, "GET_LOCK": true, "RELEASE_ALL_LOCKS": true,
}

var writeReasons = map[string]string{
	"INSERT": "INSERT adds rows.", "REPLACE": "REPLACE adds or overwrites rows.", "MERGE": "MERGE inserts, updates or deletes rows.",
	"UPDATE": "UPDATE changes rows.", "DELETE": "DELETE removes rows.", "CREATE": "CREATE adds a new object to the schema.",
	"ALTER": "ALTER changes the schema.", "COPY": "COPY moves data in or out of a table.", "CALL": "CALL runs a procedure, which may change data.",
	"DO": "DO runs a code block, which may change data.", "SET": "SET changes session or server settings.",
	"VACUUM": "VACUUM rewrites table storage.", "ANALYZE": "ANALYZE updates planner statistics.",
}

func classifyStmt(t []tok) Classification {
	kw := firstWord(t)
	if kw == "" {
		return Classification{Write: true, Reason: "Kild can't tell what this statement does, so it treats it as a write."}
	}
	start := 0
	for start < len(t) && t[start].word != kw {
		start++
	}
	switch {
	case readVerbs[kw]:
		return scanRead(t)
	case kw == "EXPLAIN":
		if !hasWord(t, "ANALYZE") {
			return Classification{} // EXPLAIN without ANALYZE plans but doesn't run
		}
		for i := start + 1; i < len(t); i++ {
			if t[i].depth == t[start].depth && contains([]string{"SELECT", "WITH", "VALUES", "TABLE", "INSERT", "UPDATE", "DELETE", "MERGE", "REPLACE", "EXECUTE", "CREATE", "DECLARE"}, t[i].word) {
				c := classifyStmt(t[i:])
				if c.Write && !c.Dangerous {
					c.Reason = "EXPLAIN ANALYZE runs the statement for real. " + c.Reason
				}
				return c
			}
		}
		return Classification{Write: true, Reason: "EXPLAIN ANALYZE runs the statement it explains."}
	case kw == "UPDATE" || kw == "DELETE":
		return classifyDML(t, start)
	case kw == "DROP":
		obj := "object"
		if start+1 < len(t) && t[start+1].word != "" {
			obj = strings.ToLower(t[start+1].word)
		}
		reason := fmt.Sprintf("DROP %s removes the %s permanently.", strings.ToUpper(obj), obj)
		switch obj {
		case "table":
			reason = "DROP TABLE removes the table and all its rows."
		case "database", "schema":
			reason = fmt.Sprintf("DROP %s removes the %s and everything in it.", strings.ToUpper(obj), obj)
		case "owned":
			reason = "DROP OWNED removes every object the role owns."
		}
		return Classification{Write: true, Dangerous: true, Reason: reason}
	case kw == "TRUNCATE":
		return Classification{Write: true, Dangerous: true, Reason: "TRUNCATE removes every row in the table at once."}
	case kw == "GRANT" || kw == "REVOKE":
		return Classification{Write: true, Dangerous: true, Reason: kw + " changes who can read or change data."}
	case kw == "ALTER":
		for _, x := range t[start:] {
			if x.depth == t[start].depth && (x.word == "DROP" || x.word == "DISCARD") {
				return Classification{Write: true, Dangerous: true, Reason: "ALTER … DROP removes part of the object (a column, constraint or partition) and the data in it."}
			}
		}
	}
	reason, ok := writeReasons[kw]
	if !ok {
		reason = kw + " changes data, schema or settings."
	}
	return Classification{Write: true, Reason: reason}
}

// classifyDML reads an UPDATE or DELETE starting at t[i]: dangerous without a
// WHERE at its own depth (a CTE body ends at the closing parenthesis).
func classifyDML(t []tok, i int) Classification {
	verb, d := t[i].word, t[i].depth
	for _, x := range t[i+1:] {
		if x.depth < d {
			break
		}
		if x.depth == d && x.word == "WHERE" {
			return Classification{Write: true, Reason: writeReasons[verb]}
		}
	}
	if verb == "DELETE" {
		return Classification{Write: true, Dangerous: true, Reason: "DELETE without WHERE removes every row in the table."}
	}
	return Classification{Write: true, Dangerous: true, Reason: "UPDATE without WHERE changes every row in the table."}
}

// scanRead checks a read statement for writes hidden inside it: data-changing
// CTEs, SELECT INTO, row locks and side-effect functions.
func scanRead(t []tok) Classification {
	var out Classification
	merge := func(c Classification) {
		out.Write = true
		if c.Dangerous && !out.Dangerous {
			out.Dangerous, out.Reason = true, c.Reason
		} else if out.Reason == "" {
			out.Reason = c.Reason
		}
	}
	for i, x := range t {
		prev := ""
		if i > 0 {
			prev = t[i-1].word
		}
		switch x.word {
		case "INSERT", "MERGE", "REPLACE":
			if prev != "ON" && (i+1 >= len(t) || t[i+1].punct != '(') { // INSERT(…)/REPLACE(…) are MySQL string functions
				merge(Classification{Reason: writeReasons[x.word]})
			}
		case "UPDATE":
			if prev == "FOR" || prev == "KEY" {
				merge(Classification{Reason: "SELECT … FOR UPDATE locks the rows it reads, so it needs Write mode."})
			} else if prev != "ON" {
				merge(classifyDML(t, i))
			}
		case "DELETE":
			if prev != "ON" {
				merge(classifyDML(t, i))
			}
		case "SHARE":
			if prev == "FOR" || prev == "KEY" || prev == "IN" {
				merge(Classification{Reason: "Locking reads (FOR SHARE, LOCK IN SHARE MODE) lock rows, so they need Write mode."})
			}
		case "INTO":
			if prev != "INSERT" && prev != "REPLACE" && prev != "MERGE" {
				merge(Classification{Reason: "SELECT … INTO creates a table or writes a file or variable."})
			}
		default:
			if sideEffectFuncs[x.word] && i+1 < len(t) && t[i+1].punct == '(' {
				merge(Classification{Reason: fmt.Sprintf("%s() changes server state.", strings.ToLower(x.word))})
			}
		}
	}
	return out
}

func hasWord(t []tok, w string) bool {
	for _, x := range t {
		if x.word == w {
			return true
		}
	}
	return false
}

// sqlReturnsRows guesses whether a MySQL statement produces a result set, to
// pick Query (rows) or Exec (affected count).
func sqlReturnsRows(text string) bool {
	s := splitSQL(text, true)
	if len(s) == 0 {
		return true
	}
	return contains([]string{"SELECT", "WITH", "VALUES", "TABLE", "SHOW", "DESCRIBE", "DESC", "EXPLAIN", "HELP", "CHECK", "ANALYZE", "OPTIMIZE", "REPAIR", "CHECKSUM", "CALL", "XA"}, firstWord(s[0]))
}
