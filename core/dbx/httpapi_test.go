package dbx

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseHTTPRequest(t *testing.T) {
	for _, c := range []struct {
		in, method, path, body string
		bad                    bool
	}{
		{in: "GET /_all_dbs", method: "GET", path: "/_all_dbs"},
		{in: "_all_dbs", method: "GET", path: "/_all_dbs"},
		{in: "post /orders/_find\n{\"selector\": {}}", method: "POST", path: "/orders/_find", body: `{"selector": {}}`},
		{in: `POST collections/a/points/scroll {"limit": 3}`, method: "POST", path: "/collections/a/points/scroll", body: `{"limit": 3}`},
		{in: "GET /x?limit=2", method: "GET", path: "/x?limit=2"},
		{in: "", bad: true},
		{in: "FETCH /x", bad: true},
		{in: "GET http://evil/x", bad: true},
		{in: "GET /a b", bad: true},
		{in: "POST /x\n{not json", bad: true},
	} {
		r, err := parseHTTPRequest(c.in)
		if c.bad {
			if err == nil {
				t.Errorf("%q: want an error, got %+v", c.in, r)
			}
			continue
		}
		if err != nil || r.method != c.method || r.path != c.path || string(r.body) != c.body {
			t.Errorf("%q: got %+v %q %v", c.in, r, r.body, err)
		}
	}
}

func TestClassifyHTTP(t *testing.T) {
	for _, c := range []struct {
		e                Engine
		q                string
		write, dangerous bool
	}{
		{CouchDB, "GET /_all_dbs", false, false},
		{CouchDB, "POST /orders/_find {\"selector\": {}}", false, false},
		{CouchDB, "POST /orders/_all_docs/queries {}", false, false},
		{CouchDB, "POST /orders/_design/d/_view/by_date {}", false, false},
		{CouchDB, "POST /orders {\"a\": 1}", true, false},
		{CouchDB, "PUT /orders/doc1 {\"a\": 1}", true, false},
		{CouchDB, "DELETE /orders/doc1?rev=1-a", true, false},
		{CouchDB, "DELETE /orders", true, true},
		{CouchDB, "POST /orders/_purge {}", true, true},
		{CouchDB, "PUT /_node/_local/_config/admins/bob \"pw\"", true, true},
		{CouchDB, "nonsense here too", true, false},
		{Qdrant, "GET /collections", false, false},
		{Qdrant, "POST /collections/docs/points/scroll {}", false, false},
		{Qdrant, "POST /collections/docs/points/query {}", false, false},
		{Qdrant, "POST /collections/docs/points/search/batch {}", false, false},
		{Qdrant, "POST /collections/docs/points {\"ids\": [1]}", false, false},
		{Qdrant, "PUT /collections/docs/points {\"points\": []}", true, false},
		{Qdrant, "POST /collections/docs/points/delete {\"points\": [1]}", true, false},
		{Qdrant, "POST /collections/docs/points/delete {\"filter\": {\"must\": [{\"key\": \"a\", \"match\": {\"value\": 1}}]}}", true, false},
		{Qdrant, "POST /collections/docs/points/delete {\"filter\": {}}", true, true},
		{Qdrant, "DELETE /collections/docs", true, true},
		{Qdrant, "PUT /collections/docs/snapshots/recover {\"location\": \"file:///x\"}", true, true},
		{Qdrant, "POST /snapshots", true, false},
	} {
		got := Classify(c.e, c.q)
		if got.Write != c.write || got.Dangerous != c.dangerous || (got.Write && got.Reason == "") {
			t.Errorf("%s %q: %+v, want write %v dangerous %v with a reason", c.e, c.q, got, c.write, c.dangerous)
		}
	}
}

func TestJSONRows(t *testing.T) {
	dec := func(s string) any {
		d := json.NewDecoder(strings.NewReader(s))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	o := Options{}.withDefaults()
	for in, want := range map[string]string{
		`{"docs": [{"_id": "a", "n": 1}, {"_id": "b", "x": true}]}`:   `_id,n,x|a,1,|b,,true`,
		`{"rows": [{"id": "a", "doc": {"_id": "a", "_rev": "1-x"}}]}`: `_id,_rev|a,1-x`,
		`["_users", "orders"]`: `value|_users|orders`,
		`{"result": {"points": [{"id": 18446744073709551615, "payload": {}}]}}`: `id,payload|18446744073709551615,map[]`,
		`{"result": [{"id": 1, "score": 0.5}]}`:                                 `id,score|1,0.5`,
		`{"result": true, "status": "ok"}`:                                      `result|true`,
		`{"couchdb": "Welcome"}`:                                                `couchdb|Welcome`,
	} {
		res := jsonResult(dec(in), o)
		var b strings.Builder
		for i, c := range res.Columns {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(c.Name)
		}
		for _, r := range res.Rows {
			b.WriteString("|")
			for i, v := range r {
				if i > 0 {
					b.WriteString(",")
				}
				if v != nil {
					b.WriteString(strings.TrimSpace(strings.ReplaceAll(toString(v), "\n", "")))
				}
			}
		}
		if b.String() != want {
			t.Errorf("%s:\n got %s\nwant %s", in, b.String(), want)
		}
	}
}

func toString(v any) string {
	if m, ok := v.(map[string]any); ok && len(m) == 0 {
		return "map[]"
	}
	b, _ := json.Marshal(v)
	return strings.Trim(string(b), `"`)
}

// fakeAPI answers like a database's HTTP API; every request is recorded.
type fakeAPI struct {
	*httptest.Server
	got []string
}

func newFakeAPI(t *testing.T, routes map[string]func(w http.ResponseWriter, body string)) *fakeAPI {
	f := &fakeAPI{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		f.got = append(f.got, key+"?"+r.URL.RawQuery+" "+r.Header.Get("Authorization")+r.Header.Get("api-key"))
		h, ok := routes[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"not_found","reason":"missing"}`)
			return
		}
		h(w, string(b))
	}))
	t.Cleanup(f.Close)
	return f
}

func reply(s string) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, _ string) { _, _ = io.WriteString(w, s) }
}

func TestCouchDBExplorer(t *testing.T) {
	ctx := context.Background()
	var infoBodies []string
	f := newFakeAPI(t, map[string]func(http.ResponseWriter, string){
		"GET /_session": reply(`{"ok":true,"userCtx":{"name":"admin","roles":["_admin"]}}`),
		"GET /_all_dbs": reply(`["_users","orders","app"]`),
		"POST /_dbs_info": func(w http.ResponseWriter, body string) {
			infoBodies = append(infoBodies, body)
			_, _ = io.WriteString(w, `[{"key":"_users","info":{"doc_count":1,"sizes":{"file":100}}},{"key":"orders","info":{"doc_count":2,"sizes":{"file":200}}},{"key":"app","info":{"doc_count":0,"sizes":{"file":50}}}]`)
		},
		"GET /orders/_all_docs": reply(`{"rows":[{"id":"a","doc":{"_id":"a","_rev":"1-x","total":3}},{"id":"b","doc":{"_id":"b","_rev":"1-y"}}]}`),
		"POST /orders/_find":    reply(`{"docs":[{"_id":"a","total":3}]}`),
		"DELETE /orders":        reply(`{"ok":true}`),
	})
	c, err := Open(ctx, CouchDB, "http://admin:s3cret@"+strings.TrimPrefix(f.URL, "http://"), Options{MaxRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if !strings.HasSuffix(f.got[0], "Basic YWRtaW46czNjcmV0") {
		t.Errorf("no Basic auth: %v", f.got)
	}

	objs, err := c.Objects(ctx)
	if err != nil || len(objs) != 3 || objs[0].Name != "app" || objs[1].Name != "orders" || objs[1].Rows != 2 || objs[2].Name != "_users" {
		t.Fatalf("objects: %+v %v", objs, err)
	}
	if len(infoBodies) != 1 {
		t.Errorf("one _dbs_info request for every database, got %d", len(infoBodies))
	}
	n, err := c.(Sizer).Size(ctx)
	if err != nil || n != 350 {
		t.Errorf("size %d %v", n, err)
	}

	res, err := c.Browse(ctx, BrowseRequest{Name: "orders"})
	if err != nil || len(res.Rows) != 1 || res.Next != "b" || res.Columns[0].Name != "_id" || res.Columns[1].Name != "_rev" {
		t.Fatalf("browse: %+v %v", res, err)
	}
	if last := f.got[len(f.got)-1]; !strings.Contains(last, "include_docs=true") || !strings.Contains(last, "limit=2") {
		t.Errorf("browse asked %s", last)
	}
	if _, err := c.Browse(ctx, BrowseRequest{Name: "orders", Cursor: "b"}); err != nil {
		t.Fatal(err)
	}
	if last := f.got[len(f.got)-1]; !strings.Contains(last, "startkey=%22b%22") {
		t.Errorf("the cursor is not the start key: %s", last)
	}
	var de *Error
	if _, err := c.Browse(ctx, BrowseRequest{Name: "gone"}); !errors.As(err, &de) || de.Code != CodeNotFound {
		t.Errorf("a missing database: %v", err)
	}

	if res, err := c.Query(ctx, "POST /orders/_find\n{\"selector\": {}}", false); err != nil || len(res.Rows) != 1 || !strings.HasPrefix(res.Command, "POST 200") {
		t.Errorf("_find: %+v %v", res, err)
	}
	before := len(f.got)
	if _, err := c.Query(ctx, "DELETE /orders", false); !errors.As(err, &de) || de.Code != CodeReadOnly || len(f.got) != before {
		t.Errorf("a read-only DELETE ran or answered %v", err)
	}
	if _, err := c.Query(ctx, "DELETE /orders", true); err != nil {
		t.Errorf("a confirmed write: %v", err)
	}
}

func TestCouchDBBadLogin(t *testing.T) {
	f := newFakeAPI(t, map[string]func(http.ResponseWriter, string){
		"GET /_session": func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"unauthorized","reason":"Name or password is incorrect."}`)
		},
	})
	_, err := Open(context.Background(), CouchDB, "http://admin:wrongpass@"+strings.TrimPrefix(f.URL, "http://"), Options{})
	var de *Error
	if !errors.As(err, &de) || de.Code != CodeAuthFailed || !strings.Contains(de.Fix, "COUCHDB_PASSWORD") || strings.Contains(de.Detail, "wrongpass") {
		t.Fatalf("bad login: %+v", err)
	}
}

func TestQdrantExplorer(t *testing.T) {
	ctx := context.Background()
	var scrolls []string
	f := newFakeAPI(t, map[string]func(http.ResponseWriter, string){
		"GET /collections": reply(`{"result":{"collections":[{"name":"docs"},{"name":"a"}]},"status":"ok","time":0.1}`),
		"POST /collections/docs/points/scroll": func(w http.ResponseWriter, body string) {
			scrolls = append(scrolls, body)
			_, _ = io.WriteString(w, `{"result":{"points":[{"id":18446744073709551615,"payload":{"title":"x","id":"dup"}}],"next_page_offset":"5c56c793-69f3-4fbf-87e6-c4bf54c28c26"},"status":"ok"}`)
		},
		"PUT /collections/docs/points": reply(`{"result":{"operation_id":1,"status":"completed"},"status":"ok"}`),
	})
	c, err := Open(ctx, Qdrant, "http://:key123@"+strings.TrimPrefix(f.URL, "http://"), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if !strings.HasSuffix(f.got[0], " key123") {
		t.Errorf("no api-key header: %v", f.got)
	}
	objs, err := c.Objects(ctx)
	if err != nil || len(objs) != 2 || objs[0].Name != "a" || objs[0].Rows != -1 {
		t.Fatalf("objects %+v %v", objs, err)
	}
	res, err := c.Browse(ctx, BrowseRequest{Name: "docs"})
	if err != nil || len(res.Rows) != 1 || res.Columns[0].Name != "id" || res.Rows[0][0] != "18446744073709551615" || res.Next != `"5c56c793-69f3-4fbf-87e6-c4bf54c28c26"` {
		t.Fatalf("browse %+v %v", res, err)
	}
	if !strings.Contains(scrolls[0], `"with_vector":false`) {
		t.Errorf("scroll body %s", scrolls[0])
	}
	if _, err := c.Browse(ctx, BrowseRequest{Name: "docs", Cursor: res.Next}); err != nil || !strings.Contains(scrolls[1], `"offset":"5c56c793`) {
		t.Errorf("the cursor did not become the offset: %s %v", scrolls[1], err)
	}
	if _, err := c.Browse(ctx, BrowseRequest{Name: "docs", Cursor: "42"}); err != nil || !strings.Contains(scrolls[2], `"offset":42`) {
		t.Errorf("a numeric cursor: %s %v", scrolls[2], err)
	}
	if _, err := c.Query(ctx, "PUT /collections/docs/points {\"points\": []}", true); err != nil {
		t.Fatal(err)
	}
	if last := f.got[len(f.got)-1]; !strings.Contains(last, "wait=true") {
		t.Errorf("a console write should wait for the result: %s", last)
	}
	if _, err := c.(Sizer).Size(ctx); err == nil {
		t.Error("Qdrant has no size to measure")
	}
}

func TestQdrantBadKey(t *testing.T) {
	f := newFakeAPI(t, map[string]func(http.ResponseWriter, string){
		"GET /collections": func(w http.ResponseWriter, _ string) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"status":{"error":"Invalid api-key"}}`)
		},
	})
	_, err := Open(context.Background(), Qdrant, "http://:nope@"+strings.TrimPrefix(f.URL, "http://"), Options{})
	var de *Error
	if !errors.As(err, &de) || de.Code != CodeAuthFailed || !strings.Contains(de.Fix, "QDRANT__SERVICE__API_KEY") || !strings.Contains(de.Detail, "Invalid api-key") {
		t.Fatalf("bad key: %+v", err)
	}
}
