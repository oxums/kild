package dbx

// CouchDB explorer over its HTTP API (https://docs.couchdb.org/en/stable/api/):
// databases from /_all_dbs with their counts and sizes in batched /_dbs_info
// calls, pages of /{db}/_all_docs?include_docs=true keyed by document id, and a
// console of HTTP requests (httpapi.go).

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

type couchClient struct {
	t   *target
	api *httpAPI
}

// couchDBsInfoBatch is CouchDB's default [chttpd] max_db_number_for_dbs_info_req.
const couchDBsInfoBatch = 100

func openCouchDB(ctx context.Context, t *target) (Client, error) {
	h := http.Header{}
	if t.user != "" || t.password != "" {
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(t.user+":"+t.password)))
	}
	c := &couchClient{t: t, api: newHTTPAPI(t, h)}
	var s struct {
		UserCtx struct {
			Name  *string  `json:"name"`
			Roles []string `json:"roles"`
		} `json:"userCtx"`
	}
	if _, err := c.api.call(ctx, http.MethodGet, "/_session", nil, &s); err != nil {
		c.api.close()
		return nil, httpError(t, err, true)
	}
	if s.UserCtx.Name == nil && t.user != "" { // CouchDB answers a bad Basic login on /_session with 401; a nil name is no login at all
		c.api.close()
		return nil, t.authFailed(fmt.Errorf("CouchDB did not log %q in", t.user))
	}
	return c, nil
}

func (c *couchClient) Close() error { c.api.close(); return nil }

var couchRules = httpRules{
	readPost: func(seg []string) bool {
		if len(seg) == 0 {
			return false
		}
		last := seg[len(seg)-1]
		switch last {
		case "_find", "_explain", "_all_docs", "_bulk_get", "_dbs_info", "_changes", "_revs_diff", "_missing_revs", "_design_docs":
			return true
		case "queries": // _all_docs/queries, _design/x/_view/y/queries
			return len(seg) >= 2
		}
		for i, s := range seg {
			if (s == "_view" || s == "_search" || s == "_nouveau") && i == len(seg)-2 {
				return true
			}
		}
		return false
	},
	dangerous: func(r httpRequest, seg []string) string {
		switch {
		case r.method == "DELETE" && len(seg) == 1:
			return fmt.Sprintf("DELETE /%s removes the database %q and every document in it.", seg[0], seg[0])
		case r.method == "POST" && len(seg) == 2 && seg[1] == "_purge":
			return "_purge removes documents for good, without the tombstones replication needs."
		case r.method == "PUT" && len(seg) >= 2 && seg[0] == "_node" && strings.Contains(r.path, "/_config/admins"):
			return "Changing the server admins can lock Kild and your apps out (they log in with COUCHDB_USER / COUCHDB_PASSWORD)."
		}
		return ""
	},
}

func (c *couchClient) dbNames(ctx context.Context) ([]string, error) {
	var names []string
	if _, err := c.api.call(ctx, http.MethodGet, "/_all_dbs", nil, &names); err != nil {
		return nil, httpError(c.t, err, false)
	}
	return names, nil
}

type couchDBInfo struct {
	Key  string `json:"key"`
	Info *struct {
		DocCount json.Number `json:"doc_count"`
		Sizes    struct {
			File json.Number `json:"file"`
		} `json:"sizes"`
	} `json:"info"`
}

// dbsInfo reads every database's info in batches (one request per 100 databases).
func (c *couchClient) dbsInfo(ctx context.Context, names []string) ([]couchDBInfo, error) {
	var out []couchDBInfo
	for i := 0; i < len(names); i += couchDBsInfoBatch {
		body, _ := json.Marshal(map[string][]string{"keys": names[i:min(i+couchDBsInfoBatch, len(names))]})
		var part []couchDBInfo
		if _, err := c.api.call(ctx, http.MethodPost, "/_dbs_info", body, &part); err != nil {
			return nil, httpError(c.t, err, false)
		}
		out = append(out, part...)
	}
	return out, nil
}

func (c *couchClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	names, err := c.dbNames(ctx)
	if err != nil {
		return nil, err
	}
	infos, err := c.dbsInfo(ctx, names)
	if err != nil {
		return nil, err
	}
	out := make([]Object, 0, len(infos))
	for _, in := range infos {
		o := Object{Name: in.Key, Kind: "database", Rows: -1}
		if in.Info != nil {
			if n, err := in.Info.DocCount.Int64(); err == nil {
				o.Rows = n
			}
		}
		out = append(out, o)
	}
	// Your databases first, the system ones (_users, _replicator…) after.
	sort.SliceStable(out, func(i, j int) bool {
		si, sj := strings.HasPrefix(out[i].Name, "_"), strings.HasPrefix(out[j].Name, "_")
		if si != sj {
			return sj
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// Browse pages _all_docs by document id: the cursor is the next page's first id.
func (c *couchClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	if r.Name == "" {
		return nil, c.t.unsupported("No database was chosen", "Browse needs a database name.", "Pick a database in the object list.")
	}
	limit := c.t.o.limit(r.Limit)
	q := url.Values{"include_docs": {"true"}, "limit": {fmt.Sprint(limit + 1)}}
	if r.Cursor != "" {
		k, _ := json.Marshal(r.Cursor)
		q.Set("startkey", string(k))
	}
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	start := time.Now()
	var page struct {
		Rows []map[string]any `json:"rows"`
	}
	if _, err := c.api.call(ctx, http.MethodGet, "/"+url.PathEscape(r.Name)+"/_all_docs?"+q.Encode(), nil, &page); err != nil {
		e := httpError(c.t, err, false)
		if e.Code == CodeNotFound {
			return nil, c.t.notFound(fmt.Sprintf("There is no database %q", r.Name), "It may have been deleted since the list was loaded.", "Refresh the object list and pick it again.", err)
		}
		return nil, e
	}
	next := ""
	if len(page.Rows) > limit {
		next, _ = page.Rows[limit]["id"].(string)
		page.Rows = page.Rows[:limit]
	}
	docs := make([]map[string]any, 0, len(page.Rows))
	for _, row := range page.Rows {
		if d, ok := row["doc"].(map[string]any); ok {
			docs = append(docs, d)
		} else { // a deleted document still listed, or no include_docs
			docs = append(docs, map[string]any{"_id": row["id"]})
		}
	}
	cv := conv{max: c.t.o.MaxCellBytes}
	res := mapsResult(docs, &cv, limit, "_id", "_rev")
	res.Truncated = res.Truncated || cv.truncated
	res.Next = next
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (c *couchClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	return c.api.runHTTP(ctx, text, write, couchRules, nil)
}

// Size is the file size of every database (CouchDB's sizes.file).
func (c *couchClient) Size(ctx context.Context) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	names, err := c.dbNames(ctx)
	if err != nil {
		return 0, err
	}
	infos, err := c.dbsInfo(ctx, names)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, in := range infos {
		if in.Info != nil {
			if b, err := in.Info.Sizes.File.Int64(); err == nil {
				n += b
			}
		}
	}
	return n, nil
}
