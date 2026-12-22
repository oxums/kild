package sqlapi

import (
	"bytes"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

type column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type result struct {
	columns []column
	rows    bytes.Buffer // JSON arrays, separated by commas
	count   int64        // rows it returned; for a statement that returns none, rows it changed
	command string
}

// answer collects the rows as the JSON they are sent as, or streams them. It
// counts them on the way, so a result never takes much more memory than its limit.
type answer struct {
	batch             bool
	maxRows, maxBytes int
	rows, bytes       int // of all statements

	results []*result
	cur     *result // the statement that runs
	line    bytes.Buffer
	enc     *json.Encoder

	stream  http.ResponseWriter // nil: the answer is sent when all is done
	started bool                // something was sent
	flushed time.Time
}

func newAnswer(batch bool) *answer {
	a := &answer{batch: batch}
	a.enc = json.NewEncoder(&a.line)
	a.enc.SetEscapeHTML(false)
	return a
}

// clear forgets a try that was undone.
func (a *answer) clear() {
	a.rows, a.bytes, a.results, a.cur = 0, 0, nil, nil
}

func (a *answer) left() int { return a.maxBytes - a.bytes }

// columns starts a statement's result.
func (a *answer) columns(c []column) error {
	if c == nil {
		c = []column{}
	}
	a.cur = &result{columns: c}
	if a.stream == nil {
		return nil
	}
	a.stream.Header().Set("Content-Type", "application/x-ndjson")
	a.stream.Header().Set("Cache-Control", "no-store")
	a.stream.Header().Set("X-Accel-Buffering", "no") // nginx in between would hold the rows back
	a.line.Reset()
	_ = a.enc.Encode(map[string]any{"columns": c})
	return a.send()
}

// row adds one row; write puts its n values into the line. size is about their bytes.
func (a *answer) row(size, n int, write func(i int)) error {
	if a.rows == a.maxRows {
		return &problem{Status: http.StatusRequestEntityTooLarge, Code: "sql_too_many_rows", Title: "More rows than one request may get", partial: true,
			Detail: fmt.Sprintf("The rows up to dataapi.sql.max_rows (%d) are in this answer. The statement was stopped there, and nothing this request changed was kept. Add a WHERE or a LIMIT, read page by page (WHERE id > the last one ORDER BY id LIMIT 1000), or raise the setting for the project.", a.maxRows)}
	}
	if size <= a.left() {
		a.line.Reset()
		a.line.WriteByte('[')
		for i := range n {
			if i > 0 {
				a.line.WriteByte(',')
			}
			write(i)
		}
		a.line.WriteByte(']')
		size = a.line.Len()
	}
	if size > a.left() {
		return a.tooLarge()
	}
	a.rows++
	a.cur.count++
	a.bytes += size + 1
	if a.stream != nil {
		a.line.WriteByte('\n')
		return a.send()
	}
	if a.cur.rows.Len() > 0 {
		a.cur.rows.WriteByte(',')
	}
	a.cur.rows.Write(a.line.Bytes())
	return nil
}

func (a *answer) tooLarge() *problem {
	return &problem{Status: http.StatusRequestEntityTooLarge, Code: "sql_too_large", Title: "More bytes than one request may get", partial: true,
		Detail: fmt.Sprintf("The rows up to dataapi.sql.max_bytes (%d) are in this answer. The statement was stopped there, and nothing this request changed was kept. Select only the columns you need, read fewer rows at once, keep large values in a bucket, or raise the setting for the project.", a.maxBytes)}
}

// send writes the line to the client. Rows that come fast share a packet; one
// that took its time is sent at once.
func (a *answer) send() error {
	a.started = true
	_, err := a.stream.Write(a.line.Bytes())
	if err == nil && time.Since(a.flushed) > 20*time.Millisecond {
		err = http.NewResponseController(a.stream).Flush()
		a.flushed = time.Now()
	}
	if err != nil {
		return &problem{Code: codeLeft}
	}
	return nil
}

// done ends a statement's result. changed counts for one without columns.
func (a *answer) done(command string, changed int64) error {
	if a.cur == nil {
		if err := a.columns(nil); err != nil {
			return err
		}
		a.cur.count = changed
	}
	a.cur.command = command
	a.results = append(a.results, a.cur)
	a.cur = nil
	return nil
}

// at says which statement no is about, in a batch.
func (a *answer) at(n int, no *problem) *problem {
	if !a.batch || n == 0 || no.Status == 0 {
		return no
	}
	no.Statement = n
	if no.Code == "sql_failed" || no.Code == "sql_permission" {
		no.Reason, no.Code = no.Code, "sql_batch_failed"
		no.Title = fmt.Sprintf("Statement %d failed, so nothing of the batch was kept", n)
	}
	return no
}

// finish sends what was collected, or the last line of a stream.
func (a *answer) finish(w http.ResponseWriter) {
	if a.stream != nil {
		r := a.results[0]
		_, _ = fmt.Fprintf(w, "{\"done\":true,\"rowCount\":%d,\"command\":%q}\n", r.count, r.command)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !a.batch {
		a.results[0].write(w)
		return
	}
	_, _ = io.WriteString(w, `{"results":[`)
	for i, r := range a.results {
		if i > 0 {
			_, _ = io.WriteString(w, ",")
		}
		r.write(w)
	}
	_, _ = io.WriteString(w, "]}\n")
}

func (r *result) write(w io.Writer) {
	cols, _ := json.Marshal(r.columns)
	_, _ = fmt.Fprintf(w, `{"columns":%s,"rows":[`, cols)
	_, _ = w.Write(r.rows.Bytes())
	_, _ = fmt.Fprintf(w, `],"rowCount":%d,"command":%q}`, r.count, r.command)
}

// fail sends no, with the rows that were read when a limit was the reason.
func (a *answer) fail(w http.ResponseWriter, no *problem) {
	if no.Status == 0 {
		return // nobody is there
	}
	doc, _ := json.Marshal(no)
	if a.started {
		_, _ = fmt.Fprintf(w, "{\"error\":%s,\"truncated\":true}\n", doc)
		return
	}
	if no.retry > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(no.retry))
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(no.Status)
	if !no.partial || a.cur == nil {
		_, _ = w.Write(doc)
		return
	}
	cols, _ := json.Marshal(a.cur.columns)
	_, _ = fmt.Fprintf(w, `%s,"columns":%s,"rows":[`, doc[:len(doc)-1], cols)
	_, _ = w.Write(a.cur.rows.Bytes())
	_, _ = io.WriteString(w, `],"truncated":true}`)
}

// ---- values: the table in the package comment ----

func (a *answer) text(s string) {
	_ = a.enc.Encode(s) // into memory; what is not UTF-8 becomes U+FFFD
	a.line.Truncate(a.line.Len() - 1)
}

func (a *answer) base64(v []byte) {
	b := append(a.line.AvailableBuffer(), '"')
	b = base64.StdEncoding.AppendEncode(b, v)
	a.line.Write(append(b, '"'))
}

func (a *answer) json(v []byte) {
	if json.Compact(&a.line, v) != nil { // too deep for Go
		a.text(string(v))
	}
}

func (a *answer) float(f float64, bits int) {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		a.text(strconv.FormatFloat(f, 'g', -1, bits))
		return
	}
	a.line.Write(strconv.AppendFloat(a.line.AvailableBuffer(), f, 'g', -1, bits))
}

// postgres writes a value that came in the text format.
func (a *answer) postgres(oid uint32, v []byte) {
	if v == nil {
		a.line.WriteString("null")
		return
	}
	switch oid {
	case pgtype.BoolOID:
		a.line.WriteString(strconv.FormatBool(string(v) == "t"))
		return
	case pgtype.Int2OID, pgtype.Int4OID:
		a.line.Write(v)
		return
	case pgtype.Float4OID, pgtype.Float8OID:
		if last := v[len(v)-1]; last >= '0' && last <= '9' { // not NaN, Infinity
			a.line.Write(v)
			return
		}
	case pgtype.JSONOID, pgtype.JSONBOID:
		a.json(v)
		return
	case pgtype.ByteaOID:
		if h, ok := bytes.CutPrefix(v, []byte(`\x`)); ok {
			if raw, err := hex.AppendDecode(nil, h); err == nil {
				a.base64(raw)
				return
			}
		}
	case pgtype.TimestampOID, pgtype.TimestamptzOID:
		a.text(iso(string(v)))
		return
	}
	a.text(string(v))
}

func postgresType(oid uint32) string {
	t, ok := pgTypes.TypeForOID(oid)
	if !ok {
		return fmt.Sprintf("oid:%d", oid)
	}
	if of, array := strings.CutPrefix(t.Name, "_"); array {
		return of + "[]"
	}
	return t.Name
}

var pgTypes = pgtype.NewMap()

// iso turns 2026-01-02 03:04:05+00 into 2026-01-02T03:04:05+00:00. What has no
// such form (infinity, years before Christ and after 9999) stays as it is.
func iso(s string) string {
	if len(s) < 19 || s[10] != ' ' || strings.HasSuffix(s, "BC") {
		return s
	}
	s = s[:10] + "T" + s[11:]
	if c := s[len(s)-3]; c == '+' || c == '-' {
		s += ":00"
	}
	return s
}

var mysqlBinary = []string{"binary", "varbinary", "tinyblob", "blob", "mediumblob", "longblob", "bit", "geometry", "vector"}

// mysqlType is the driver's name in MySQL's own order: "bigint unsigned".
func mysqlType(name string) string {
	of, unsigned := strings.CutPrefix(strings.ToLower(name), "unsigned ")
	if unsigned {
		return of + " unsigned"
	}
	return of
}

func (a *answer) mysql(typ string, v driver.Value) {
	switch v := v.(type) {
	case nil:
		a.line.WriteString("null")
	case int64:
		if n := strconv.FormatInt(v, 10); strings.HasPrefix(typ, "bigint") {
			a.text(n)
		} else {
			a.line.WriteString(n)
		}
	case float32:
		a.float(float64(v), 32)
	case float64:
		a.float(v, 64)
	case string:
		a.mysql(typ, []byte(v))
	case []byte:
		switch {
		case slices.Contains(mysqlBinary, typ):
			a.base64(v)
		case typ == "json":
			a.json(v)
		case typ == "datetime" || typ == "timestamp":
			a.text(iso(string(v)))
		default:
			a.text(string(v))
		}
	default:
		a.text(fmt.Sprint(v))
	}
}
