package sqlapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"

	"github.com/lu2000luk/kild/core/dataapi"
)

type request struct {
	Queries  []statement
	ReadOnly bool
}

type statement struct {
	Query  string  `json:"query"`
	Params []param `json:"params"`
	verb   string  // the word that says what it does, from check
}

// param is one bound value. Neither set: NULL.
type param struct {
	text  *string
	bytes []byte
	plain bool // a number or a boolean, not a string
}

func (p *param) UnmarshalJSON(b []byte) error {
	s := string(b)
	switch b[0] {
	case 'n':
		return nil
	case '"':
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
	case '{':
		var o map[string]json.RawMessage
		if err := json.Unmarshal(b, &o); err != nil {
			return err
		}
		var b64 string
		if v, ok := o["base64"]; ok && len(o) == 1 && json.Unmarshal(v, &b64) == nil {
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return fmt.Errorf("a parameter's base64 is not valid (%w): use the standard alphabet with padding, or send the object as a string if it is not meant as bytes", err)
			}
			p.bytes = raw
			return nil
		}
	case '[':
	default:
		p.plain = true
	}
	p.text = &s
	return nil
}

// postgres is the value in the wire's text format (0), or bytes as they are (1).
func (p param) postgres() ([]byte, int16) {
	if p.text != nil {
		return []byte(*p.text), 0
	}
	return p.bytes, 1 // nil: NULL
}

// mysql gives whole numbers a number's type, which LIMIT ? asks for. Others go
// as their digits, because the driver would make a float64 of them.
func (p param) mysql() any {
	if p.text == nil {
		if p.bytes == nil {
			return nil
		}
		return p.bytes
	}
	if p.plain {
		switch *p.text {
		case "true":
			return true
		case "false":
			return false
		}
		if n, err := strconv.ParseInt(*p.text, 10, 64); err == nil {
			return n
		}
		if n, err := strconv.ParseUint(*p.text, 10, 64); err == nil {
			return n
		}
	}
	return *p.text
}

func readRequest(body io.Reader, batch bool, most int) (q request, no *problem) {
	bad := func(title, detail string) (request, *problem) {
		return request{}, &problem{Status: http.StatusBadRequest, Code: "invalid", Title: title, Detail: detail}
	}
	var one struct {
		statement
		ReadOnly bool `json:"readOnly"`
	}
	var many struct {
		Queries  []statement `json:"queries"`
		ReadOnly bool        `json:"readOnly"`
	}
	shape := `{"query": "select $1::int4", "params": [1]}`
	d := json.NewDecoder(body)
	d.DisallowUnknownFields() // a misspelled readOnly must not write
	var err error
	if batch {
		shape = `{"queries": [` + shape + `]}`
		err = d.Decode(&many)
	} else {
		err = d.Decode(&one)
	}
	if err == nil {
		if _, more := d.Token(); !errors.Is(more, io.EOF) {
			err = errors.New("something follows the JSON object")
			if dataapi.MaxBodyError(more) {
				err = more
			}
		}
	}
	switch {
	case dataapi.MaxBodyError(err):
		return request{}, &problem{Status: http.StatusRequestEntityTooLarge, Code: "too_large", Title: "Request too large",
			Detail: "The body is over dataapi.body.max_bytes. Put large values in a bucket and their key in the table, send fewer statements at once, or raise the setting for the project."}
	case errors.Is(err, io.EOF):
		return bad("The body is empty", "Send "+shape+".")
	case err != nil:
		return bad("The body is not what this route takes", err.Error()+". Send "+shape+".")
	}
	q = request{Queries: many.Queries, ReadOnly: many.ReadOnly}
	if !batch {
		q = request{Queries: []statement{one.statement}, ReadOnly: one.ReadOnly}
	}
	if len(q.Queries) == 0 {
		return bad("No statements", `"queries" is missing or empty. Send `+shape+".")
	}
	if len(q.Queries) > most {
		return request{}, &problem{Status: http.StatusBadRequest, Code: "sql_too_many_statements", Title: "Too many statements in one batch",
			Detail: fmt.Sprintf("The batch has %d statements and dataapi.sql.max_statements is %d. Nothing was run. Insert many rows with one INSERT, split the batch, or raise the setting for the project.", len(q.Queries), most)}
	}
	for _, st := range q.Queries {
		if len(st.Params) > math.MaxUint16 {
			return bad("Too many parameters", fmt.Sprintf("A statement has %d parameters and the databases take %d. Send the rows in several statements, or as one JSON parameter that the statement takes apart (json_to_recordset, JSON_TABLE).", len(st.Params), math.MaxUint16))
		}
	}
	return q, nil
}
