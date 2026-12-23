package functions

// Code to copy for each connection of a function (D358): a whole function in
// each language that makes one request to Kild's data API with its own token
// and passes the answer on. The languages differ only in how they make a
// request, so there is one template for each (starters/) and one table of
// requests. A resource is called by its name, which is the same in every
// environment and preview, where its id is not.

import (
	"bytes"
	"embed"
	"net/url"
	"strings"
	"text/template"

	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
)

// DataAPIURL is the data API's address inside a function: KILD_API, and kild.api in wasi:config.
const DataAPIURL = "http://kild.internal"

//go:embed starters/*.tmpl
var starterFiles embed.FS

var snippetTemplates = template.Must(template.ParseFS(starterFiles, "starters/*.tmpl"))

// SnippetLanguage is a language with a template, starters/<ID>.tmpl.
type SnippetLanguage struct{ ID, Label string }

// SnippetLanguages are the languages of the snippets.
var SnippetLanguages = []SnippetLanguage{{"rust", "Rust"}, {"go", "Go"}, {"javascript", "JavaScript"}, {"python", "Python"}}

// Snippet is one of them.
type Snippet struct{ Action, Label, Language, Code string }

type snippetCall struct {
	Action, Label, Verb string
	Method, Path        string // below the resource
	ContentType, Body   string // no quote ' or `, and no "# in a body: it is a raw text in every language
	About               string // what the code does, for its first line
}

var snippetCalls = map[string][]snippetCall{
	"kv": {
		{Action: "read", Label: "Read a key", Verb: dataapi.VerbRead, Method: "GET", Path: "/keys/greeting", About: "Answers with the value of the key greeting"},
		{Action: "write", Label: "Write a key", Verb: dataapi.VerbWrite, Method: "PUT", Path: "/keys/greeting?ttl=3600", ContentType: "text/plain", Body: "hello", About: "Sets the key greeting for an hour"},
		{Action: "list", Label: "List keys", Verb: dataapi.VerbRead, Method: "GET", Path: "/keys?prefix=user/", About: "Lists the keys that start with user/"},
	},
	"queues": {
		{Action: "publish", Label: "Send a message", Verb: dataapi.VerbPublish, Method: "POST", Path: "/messages", ContentType: "application/json", Body: `{"order": 42}`, About: "Sends one message"},
	},
	"buckets": {
		{Action: "read", Label: "Read an object", Verb: dataapi.VerbRead, Method: "GET", Path: "/objects/notes/hello.txt", About: "Answers with the object notes/hello.txt"},
		{Action: "write", Label: "Write an object", Verb: dataapi.VerbWrite, Method: "PUT", Path: "/objects/notes/hello.txt", ContentType: "text/plain", Body: "hello", About: "Writes the object notes/hello.txt"},
		{Action: "list", Label: "List objects", Verb: dataapi.VerbRead, Method: "GET", Path: "/objects?prefix=notes/", About: "Lists the objects under notes/"},
	},
	"postgres": {
		{Action: "query", Label: "Run a query", Verb: dataapi.VerbWrite, Method: "POST", ContentType: "application/json", Body: `{"query": "select $1::int4 as n", "params": [1]}`, About: "Runs one statement"},
		{Action: "batch", Label: "Run a transaction", Verb: dataapi.VerbWrite, Method: "POST", Path: "/batch", ContentType: "application/json",
			Body: `{"queries": [{"query": "select $1::int4 as n", "params": [1]}, {"query": "select now()"}]}`, About: "Runs all of its statements, or none"},
	},
	"mysql": {
		{Action: "query", Label: "Run a query", Verb: dataapi.VerbWrite, Method: "POST", ContentType: "application/json", Body: `{"query": "select ? as n", "params": [1]}`, About: "Runs one statement"},
		{Action: "batch", Label: "Run a transaction", Verb: dataapi.VerbWrite, Method: "POST", Path: "/batch", ContentType: "application/json",
			Body: `{"queries": [{"query": "select ? as n", "params": [1]}, {"query": "select now()"}]}`, About: "Runs all of its statements, or none"},
	},
}

// dataKind is the part of a resource's data API path after /v1/data/, and its
// key in snippetCalls; both "" when the data API does not lead to it.
func dataKind(r *domain.Resource, engine string) (path, calls string) {
	switch r.Kind {
	case domain.KindKV:
		return "kv", "kv"
	case domain.KindQueue:
		return "queues", "queues"
	case domain.KindBucket:
		return "buckets", "buckets"
	case domain.KindDatabase, domain.KindService:
		if engine == "postgres" || engine == "mysql" {
			return "sql", engine
		}
	}
	return "", ""
}

// DataPath is r's path on the data API, by its name; engine is its database's ("" for none). "": it has none.
func DataPath(r *domain.Resource, engine string) string {
	kind, _ := dataKind(r, engine)
	if kind == "" {
		return ""
	}
	return dataapi.Prefix + kind + "/" + url.PathEscape(r.Name)
}

// Snippets are the functions to copy for c: what its rights allow, in every language.
func Snippets(c Connection, engine string) ([]Snippet, error) {
	base := DataPath(c.Resource, engine)
	_, calls := dataKind(c.Resource, engine)
	var out []Snippet
	for _, l := range SnippetLanguages {
		for _, call := range snippetCalls[calls] {
			if !containsFold(c.Verbs, call.Verb) {
				continue
			}
			call.Path = base + call.Path
			var b bytes.Buffer
			if err := snippetTemplates.ExecuteTemplate(&b, l.ID+".tmpl", call); err != nil {
				return nil, err
			}
			out = append(out, Snippet{call.Action, call.Label, l.ID, strings.TrimLeft(b.String(), "\n")})
		}
	}
	return out, nil
}
