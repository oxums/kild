package dbx

// Qdrant explorer over its REST API (https://api.qdrant.tech/): collections
// from GET /collections, pages of points from POST .../points/scroll (the
// cursor is Qdrant's next_page_offset), and a console of HTTP requests
// (httpapi.go), the same lines Qdrant's Web UI console takes.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

type qdrantClient struct {
	t   *target
	api *httpAPI
}

func openQdrant(ctx context.Context, t *target) (Client, error) {
	h := http.Header{}
	if t.password != "" {
		h.Set("api-key", t.password)
	}
	c := &qdrantClient{t: t, api: newHTTPAPI(t, h)}
	if _, err := c.api.call(ctx, http.MethodGet, "/collections", nil, nil); err != nil {
		c.api.close()
		return nil, httpError(t, err, true)
	}
	return c, nil
}

func (c *qdrantClient) Close() error { c.api.close(); return nil }

var qdrantPointReads = setOf("search", "scroll", "count", "recommend", "discover", "query", "facet")

var qdrantRules = httpRules{
	readPost: func(seg []string) bool {
		if len(seg) < 3 || seg[0] != "collections" || seg[2] != "points" {
			return false
		}
		return len(seg) == 3 || qdrantPointReads[seg[3]] // POST .../points retrieves points by id
	},
	dangerous: func(r httpRequest, seg []string) string {
		isColl := len(seg) >= 2 && seg[0] == "collections"
		switch {
		case r.method == "DELETE" && isColl && len(seg) == 2:
			return fmt.Sprintf("DELETE /collections/%s removes the collection %q and every point in it.", seg[1], seg[1])
		case isColl && len(seg) == 4 && seg[2] == "points" && seg[3] == "delete" && emptySelector(r.body):
			return "This delete names no points and no filter conditions, so it matches every point in the collection."
		case isColl && len(seg) >= 4 && seg[2] == "snapshots" && (seg[3] == "recover" || seg[3] == "upload"):
			return "Recovering a snapshot replaces the collection's points with the snapshot's."
		}
		return ""
	},
}

// emptySelector: a points/delete body without points and without filter conditions.
func emptySelector(body []byte) bool {
	var b map[string]any
	if json.Unmarshal(body, &b) != nil {
		return false
	}
	if p, ok := b["points"].([]any); ok && len(p) > 0 {
		return false
	}
	f, _ := b["filter"].(map[string]any)
	for _, k := range []string{"must", "should", "must_not", "min_should"} {
		if v, ok := f[k]; ok && v != nil {
			if l, isList := v.([]any); !isList || len(l) > 0 {
				return false
			}
		}
	}
	return true
}

func (c *qdrantClient) Objects(ctx context.Context) ([]Object, error) {
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	var out struct {
		Result struct {
			Collections []struct {
				Name string `json:"name"`
			} `json:"collections"`
		} `json:"result"`
	}
	if _, err := c.api.call(ctx, http.MethodGet, "/collections", nil, &out); err != nil {
		return nil, httpError(c.t, err, false)
	}
	objs := make([]Object, 0, len(out.Result.Collections))
	for _, col := range out.Result.Collections {
		// Rows unknown: counting would be one request per collection.
		objs = append(objs, Object{Name: col.Name, Kind: "collection", Rows: -1})
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Name < objs[j].Name })
	return objs, nil
}

// Browse scrolls points with their payloads (vectors left out: long and unreadable);
// a point's payload fields become columns next to its id.
func (c *qdrantClient) Browse(ctx context.Context, r BrowseRequest) (*Result, error) {
	if r.Name == "" {
		return nil, c.t.unsupported("No collection was chosen", "Browse needs a collection name.", "Pick a collection in the object list.")
	}
	body := map[string]any{"limit": c.t.o.limit(r.Limit), "with_payload": true, "with_vector": false}
	if r.Cursor != "" {
		var off any
		d := json.NewDecoder(strings.NewReader(r.Cursor))
		d.UseNumber()
		if err := d.Decode(&off); err != nil {
			return nil, c.t.wrap(CodeSyntax, "The page cursor is invalid", fmt.Sprintf("%q is not a point id.", r.Cursor), "Reload the collection from its first page.", err)
		}
		body["offset"] = off
	}
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, c.t.o.StatementTimeout)
	defer cancel()
	start := time.Now()
	var out struct {
		Result struct {
			Points []struct {
				ID      any            `json:"id"`
				Payload map[string]any `json:"payload"`
			} `json:"points"`
			Next any `json:"next_page_offset"`
		} `json:"result"`
	}
	if _, err := c.api.call(ctx, http.MethodPost, "/collections/"+url.PathEscape(r.Name)+"/points/scroll", raw, &out); err != nil {
		e := httpError(c.t, err, false)
		if e.Code == CodeNotFound {
			return nil, c.t.notFound(fmt.Sprintf("There is no collection %q", r.Name), "It may have been deleted since the list was loaded.", "Refresh the object list and pick it again.", err)
		}
		return nil, e
	}
	rows := make([]map[string]any, 0, len(out.Result.Points))
	for _, p := range out.Result.Points {
		row := make(map[string]any, len(p.Payload)+1)
		for k, v := range p.Payload {
			if k == "id" {
				k = "payload.id"
			}
			row[k] = v
		}
		row["id"] = p.ID
		rows = append(rows, row)
	}
	cv := conv{max: c.t.o.MaxCellBytes}
	res := mapsResult(rows, &cv, c.t.o.MaxRows, "id")
	res.Truncated = res.Truncated || cv.truncated
	if out.Result.Next != nil {
		if b, err := json.Marshal(out.Result.Next); err == nil {
			res.Next = string(b)
		}
	}
	res.ElapsedMs = elapsed(start)
	return res, nil
}

func (c *qdrantClient) Query(ctx context.Context, text string, write bool) (*Result, error) {
	return c.api.runHTTP(ctx, text, write, qdrantRules, func(r *httpRequest) {
		// Writes answer "acknowledged" before they apply unless wait=true; the console shows what happened.
		if r.method != "GET" && r.method != "HEAD" && strings.HasPrefix(r.path, "/collections/") && !strings.Contains(r.path, "wait=") {
			sep := "?"
			if strings.Contains(r.path, "?") {
				sep = "&"
			}
			r.path += sep + "wait=true"
		}
	})
}

// Size: Qdrant's API reports point counts, not bytes on disk.
// shortcut: not measured (no quota share), upgrade when Qdrant exposes storage size.
func (c *qdrantClient) Size(context.Context) (int64, error) {
	return 0, c.t.unsupported("Qdrant reports no storage size", "Its API counts points, not bytes.", "Watch the size of its data volume instead.")
}
