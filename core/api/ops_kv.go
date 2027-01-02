package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/kvs"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	kvv1 "github.com/lu2000luk/kild/gen/kild/kv/v1"
	"github.com/lu2000luk/kild/plugins/kv/builtin"
)

// Key-value resources (P3b, D207, D271 to D274): the kv kind on the canvas,
// its routes on the data API (core/kvs data.go), and the dashboard routes
// under /v1/kv/{id}. They share the queues' data API, signing key and
// resource index (ops_queues.go).

var kvSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{
		"Keys":        x{"icon": "key-round", "description": "Limits and defaults of the keys services write.", "docs": docs + "#key-value-stores", "order": 1},
		"Time travel": timeTravelGroup,
	}},
	"properties": map[string]any{
		"valueMaxBytes": x{"x-kild-impact": "none", "type": "integer", "title": "Largest value", "default": 0, "minimum": 0, "maximum": 64 << 20,
			"description": "Bigger values are refused (413). 0: kv.value.max_bytes (1 MiB).", "x-ui": x{"widget": "bytes", "group": "Keys"}},
		"defaultTtl": x{"x-kild-impact": "none", "type": "integer", "title": "Default expiry", "default": 0, "minimum": 0, "maximum": 10 * 365 * 24 * 3_600_000,
			"description": "A key written without a ttl expires after this. 0: keys never expire unless a write says so.", "x-ui": x{"widget": "duration", "group": "Keys"}},
		"tokenGeneration": x{"x-kild-impact": "none", "type": "integer", "title": "Token generation", "default": 0, "minimum": 0,
			"description": "Bumped by Rotate tokens: tokens of an older generation are refused.", "x-ui": x{"hidden": true}},
		"compat":     compatSchema(domain.KindKV), // ops_compat.go
		"timeTravel": timeTravelProperty,
	},
})

// registerKVResources wires key-value resources onto the queues' data API (called by registerQueueResources).
func (s *Server) registerKVResources(q *queuesState, conn func(string) (component.Conn, error)) {
	q.kv = kvs.New(kvs.Options{Store: s.st, Config: s.cfg, Log: s.log.With("area", "kv"), DB: s.an.db,
		Conn: conn,
		Head: func(ctx context.Context, envID string) (*domain.Document, error) {
			doc, _, err := s.index.state(ctx, envID)
			return doc, err
		},
		EnvOf: s.index.env,
		Envs:  s.index.envIDs,
		Live: func(ctx context.Context, envID, kind, id string, data any) {
			s.bus.PublishEphemeral(store.NewEvent(ctx, domain.TopicEnv(envID), kind, id, data))
		},
		Held: func(ctx context.Context, resID string) (bool, error) { // D379: an undo would need it
			rec, err := q.kv.Record(ctx, resID)
			if err != nil {
				return false, err
			}
			env, err := s.heldFor(ctx, rec.EnvironmentID, resID)
			return env != "", err
		},
	})
	q.kv.Register(q.data)
	vars.SetKindValues(domain.KindKV, s.kvVars)
	s.registerKVAPI()
}

// startKVResources runs reconcile, stats and the expiry sweep (called by startQueueResources).
func (s *Server) startKVResources(ctx context.Context) {
	s.wg.Add(1)
	go func() { defer s.wg.Done(); s.qr.kv.Run(ctx) }()
}

// kvURL is a key-value store's data API address.
func (s *Server) kvURL(projectID, id string) string {
	return strings.TrimSuffix(s.queueURL(projectID, id), "queues/"+id) + "kv/" + id
}

// kvVars are a kv resource's platform values: KV_URL and its tokens.
func (s *Server) kvVars(p vars.Platform) map[string]string {
	if s.qr == nil || p.Env == nil || p.Project == nil || len(s.qr.root.Secret) == 0 {
		return nil
	}
	k := dataapi.EnvKey(s.qr.root, p.Env.ID)
	gen := kvs.ConfigOf(p.Resource).TokenGeneration
	out := map[string]string{
		"KV_URL":        s.kvURL(p.Project.ID, p.ResourceID),
		"KV_TOKEN":      dataapi.Mint(k, p.ResourceID, gen, []string{dataapi.VerbRead, dataapi.VerbWrite}),
		"KV_READ_TOKEN": dataapi.Mint(k, p.ResourceID, gen, []string{dataapi.VerbRead}),
	}
	maps.Copy(out, s.compatVars(p)) // the connection string's, while it is on
	return out
}

// ---- dashboard ----

// KVCapabilitiesView is what a store can do.
type KVCapabilitiesView struct {
	OrderedList    bool `json:"orderedList" doc:"Lists come in key order, each key once (kv/builtin)."`
	Watch          bool `json:"watch"`
	Cas            bool `json:"cas"`
	SnapshotExport bool `json:"snapshotExport" doc:"An export reads one consistent snapshot."`
}

// KVSettingsView is a store's effective limits.
type KVSettingsView struct {
	ValueMaxBytes uint64 `json:"valueMaxBytes"`
	DefaultTTLMs  int64  `json:"defaultTtlMs"`
	KeyMaxBytes   uint32 `json:"keyMaxBytes"`
	ListMax       int    `json:"listMax"`
	BulkMax       int    `json:"bulkMax"`
}

// KVStatsView is a store's size.
type KVStatsView struct {
	Keys      uint64    `json:"keys" doc:"Including expired keys the sweeper has not removed yet."`
	SizeBytes uint64    `json:"sizeBytes" doc:"0: the store cannot tell."`
	Version   uint64    `json:"version"`
	KeysKnown bool      `json:"keysKnown"`
	At        time.Time `json:"at"`
}

// KVNamespaceView is one namespace and its key count.
type KVNamespaceView struct {
	Name string `json:"name"`
	Keys uint64 `json:"keys"`
}

// KVView is one key-value resource for its panel and card.
type KVView struct {
	ID              string             `json:"id"`
	Name            string             `json:"name"`
	EnvironmentID   string             `json:"environmentId"`
	Store           string             `json:"store" doc:"builtin, or the kv/* component instance that keeps its keys."`
	URL             string             `json:"url" doc:"The data API address services use (KV_URL)."`
	Capabilities    KVCapabilitiesView `json:"capabilities"`
	Settings        KVSettingsView     `json:"settings"`
	Stats           KVStatsView        `json:"stats"`
	Namespaces      []KVNamespaceView  `json:"namespaces" doc:"\"\" (the default) first; empty when the store cannot tell."`
	Problem         string             `json:"problem,omitempty" doc:"Why its storage is not ready, and what to do."`
	TokenGeneration int64              `json:"tokenGeneration"`
	GraceMs         int64              `json:"graceMs" doc:"How long its keys are kept after it is deleted (kv.delete_grace)."`
}

// KVKeyView is one key in a list.
type KVKeyView struct {
	Key         string     `json:"key"`
	Ns          string     `json:"ns"`
	Version     uint64     `json:"version"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	Size        uint64     `json:"size"`
	ContentType string     `json:"contentType"`
	Preview     string     `json:"preview,omitempty" doc:"The start of a text or JSON value (preview characters)."`
}

// KVValueView is one key with its value.
type KVValueView struct {
	Key         string          `json:"key"`
	Ns          string          `json:"ns"`
	Version     uint64          `json:"version"`
	ExpiresAt   *time.Time      `json:"expiresAt,omitempty"`
	ContentType string          `json:"contentType"`
	Size        uint64          `json:"size"`
	Value       json.RawMessage `json:"value,omitempty" doc:"The value, when it is JSON."`
	Text        *string         `json:"text,omitempty" doc:"The value, when it is text."`
	Data        *string         `json:"data,omitempty" doc:"The value as base64, otherwise."`
}

func msTime(ms int64) *time.Time {
	if ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}

// preview is the first n characters of a text or JSON value.
func preview(ct string, v []byte, n int) string {
	value, text, _ := kvs.Encode(ct, v)
	var s string
	switch {
	case value != nil:
		s = string(value)
	case text != nil:
		s = *text
	default:
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// kvOn refuses when key-value stores are off.
func (s *Server) kvOn(projectID string) error {
	if s.qr == nil || s.qr.kv == nil {
		return problem(http.StatusServiceUnavailable, "unavailable", "Key-value stores are not available", "This server runs without key-value support.")
	}
	if !kvs.Flag.OnFor(s.cfg, projectID) {
		return problem(http.StatusNotFound, "feature_off", "Key-value stores are turned off",
			"An admin turned flags.kv off. Turn it on: kild config set flags.kv true.")
	}
	return nil
}

// kvRes resolves a kv resource for a dashboard operation.
func (s *Server) kvRes(ctx context.Context, act authz.Action, id string) (*domain.Environment, *domain.Project, *kvs.KV, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, nil, s.fail(err)
	}
	e, pr, _, r, err := s.resource(ctx, p, act, id)
	if err != nil {
		return nil, nil, nil, s.fail(err)
	}
	if r.Kind != domain.KindKV {
		return nil, nil, nil, problem(http.StatusNotFound, "not_a_kv", "Not a key-value store", fmt.Sprintf("%s is a %s. Key-value operations take a key-value store's id.", r.Name, r.Kind))
	}
	if err := s.kvOn(pr.ID); err != nil {
		return nil, nil, nil, err
	}
	k, err := s.qr.kv.Get(ctx, id)
	if err != nil {
		return nil, nil, nil, s.kvFail(err)
	}
	return e, pr, k, nil
}

// kvFail maps a store error to a problem that says what, why and the fix.
func (s *Server) kvFail(err error) error {
	switch {
	case errors.Is(err, kvs.ErrNoStore):
		return problem(http.StatusServiceUnavailable, "store_unavailable", "Key-value store unavailable", err.Error())
	case errors.Is(err, kvs.ErrNotKV):
		return problem(http.StatusNotFound, "not_found", "No such key-value store", err.Error())
	}
	status, code, title := kvs.Status(err)
	if status == http.StatusInternalServerError {
		return s.fail(err)
	}
	msg := kvs.Message(err)
	if code == "not_ready" {
		msg = "Kild is still creating this store (" + msg + "). Retry in a moment; if it stays, the store's card says why."
	}
	return problem(status, code, title, msg)
}

func (s *Server) kvAudit(ctx context.Context, pr *domain.Project, k *kvs.KV, action string, meta map[string]any) error {
	return audit.RecordWith(ctx, s.cfg, s.st, audit.Entry{Action: action, TargetKind: "kv", TargetID: k.ID, TargetName: k.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID, Meta: meta})
}

func checkNsKey(ns, key string, k *kvs.KV) error {
	if why := builtin.ValidNamespace(ns); why != "" {
		return problem(http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
	}
	if why := builtin.StoreKey(key, int(k.Settings.KeyMaxBytes)); why != "" {
		return problem(http.StatusBadRequest, "invalid_key", "Invalid key", why+".")
	}
	return nil
}

func (s *Server) registerKVAPI() {
	tags := []string{"Key-value stores"}
	type kvIDIn struct {
		ID string `path:"id" doc:"The key-value store's resource id."`
	}

	huma.Register(s.api, huma.Operation{OperationID: "get-kv", Method: http.MethodGet, Path: "/v1/kv/{id}", Tags: tags,
		Summary:     "A key-value store: size, namespaces, limits and capabilities",
		Description: "Size and namespaces are read now. Live: kv.stats events on the environment's topic every kv.metrics.interval when the store changed."},
		func(ctx context.Context, in *kvIDIn) (*struct{ Body KVView }, error) {
			e, pr, k, err := s.kvRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			ch := k.Chain()
			v := KVView{ID: k.ID, Name: k.Name, EnvironmentID: e.ID, Store: k.Instance, URL: s.kvURL(pr.ID, k.ID), Namespaces: []KVNamespaceView{},
				Settings: KVSettingsView{ValueMaxBytes: k.Settings.ValueMaxBytes, DefaultTTLMs: k.Config.DefaultTTL, KeyMaxBytes: k.Settings.KeyMaxBytes,
					ListMax: kvs.SetListMax.Get(s.cfg, ch), BulkMax: kvs.SetBulkMax.Get(s.cfg, ch)},
				Problem: s.qr.kv.Problem(k.ID), TokenGeneration: k.Config.TokenGeneration, GraceMs: kvs.SetGrace.Get(s.cfg, config.Instance).Milliseconds()}
			if v.Store == "" {
				v.Store = "builtin"
			}
			if caps, err := k.Backend.GetCapabilities(ctx, connect.NewRequest(&kvv1.GetCapabilitiesRequest{})); err == nil {
				c := caps.Msg.Capabilities
				v.Capabilities = KVCapabilitiesView{OrderedList: c.GetOrderedList(), Watch: c.GetWatch(), Cas: c.GetCas(), SnapshotExport: c.GetSnapshotExport()}
			}
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.StatsResponse], error) {
				return k.Backend.Stats(ctx, connect.NewRequest(&kvv1.StatsRequest{Store: k.StoreName()}))
			})
			if err == nil {
				st := kvs.StatsOf(time.Now(), res.Msg)
				v.Stats = KVStatsView(st)
				for _, n := range res.Msg.Namespaces {
					v.Namespaces = append(v.Namespaces, KVNamespaceView{Name: n.Name, Keys: n.Keys})
				}
			} else {
				if st, ok := s.qr.kv.LastStats(k.ID); ok {
					v.Stats = KVStatsView(st)
				}
				if v.Problem == "" {
					v.Problem = kvs.Message(err)
				}
			}
			return &struct{ Body KVView }{v}, nil
		})

	type kvListIn struct {
		ID      string `path:"id"`
		Ns      string `query:"ns" doc:"The namespace; empty: the default one."`
		Prefix  string `query:"prefix" doc:"Only keys that start with this (literally)."`
		Cursor  string `query:"cursor" doc:"The next cursor of the previous page."`
		Limit   int    `query:"limit" minimum:"0" maximum:"100000" doc:"0: 50; at most kv.list.max."`
		Preview int    `query:"preview" minimum:"0" maximum:"1000" doc:"Characters of each text or JSON value to include; 0: none (values are not read)."`
	}
	type KVKeyPage struct {
		Items []KVKeyView `json:"items"`
		Next  string      `json:"next,omitempty" doc:"Pass as cursor for the next page; absent on the last."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-kv-keys", Method: http.MethodGet, Path: "/v1/kv/{id}/keys", Tags: tags,
		Summary: "List a store's keys", Description: "By prefix, in key order for stores that list in order (kv/builtin). Expired keys are left out."},
		func(ctx context.Context, in *kvListIn) (*struct{ Body KVKeyPage }, error) {
			_, _, k, err := s.kvRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			if why := builtin.ValidNamespace(in.Ns); why != "" {
				return nil, problem(http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
			}
			limit := in.Limit
			if limit == 0 {
				limit = 50
			}
			if maxL := kvs.SetListMax.Get(s.cfg, k.Chain()); limit > maxL {
				return nil, problem(http.StatusBadRequest, "invalid", "Limit too large", fmt.Sprintf("limit is at most %d (kv.list.max).", maxL))
			}
			// shortcut: a preview reads whole values (a page of 50 at most 50 values), fine for the browser; add a store-side prefix read if values grow past kv.value.max_bytes defaults.
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.ListResponse], error) {
				return k.Backend.List(ctx, connect.NewRequest(&kvv1.ListRequest{Store: k.StoreName(), Ns: in.Ns, Prefix: in.Prefix, Cursor: in.Cursor, Limit: uint32(limit), Values: in.Preview > 0})) //nolint:gosec // bounded
			})
			if err != nil {
				return nil, s.kvFail(err)
			}
			out := KVKeyPage{Items: make([]KVKeyView, len(res.Msg.Entries)), Next: res.Msg.Cursor}
			for i, e := range res.Msg.Entries {
				out.Items[i] = KVKeyView{Key: e.Key, Ns: e.Ns, Version: e.Version, ExpiresAt: msTime(e.ExpiresAtMs), Size: e.Size, ContentType: e.ContentType}
				if in.Preview > 0 {
					out.Items[i].Preview = preview(e.ContentType, e.Value, in.Preview)
				}
			}
			return &struct{ Body KVKeyPage }{out}, nil
		})

	type kvKeyIn struct {
		ID  string `path:"id"`
		Ns  string `query:"ns"`
		Key string `query:"key" required:"true"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-kv-value", Method: http.MethodGet, Path: "/v1/kv/{id}/value", Tags: tags,
		Summary: "Read one key", Description: "JSON values come as value, text as text, anything else as base64 data."},
		func(ctx context.Context, in *kvKeyIn) (*struct{ Body KVValueView }, error) {
			_, _, k, err := s.kvRes(ctx, authz.Read, in.ID)
			if err != nil {
				return nil, err
			}
			if err := checkNsKey(in.Ns, in.Key, k); err != nil {
				return nil, err
			}
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.GetResponse], error) {
				return k.Backend.Get(ctx, connect.NewRequest(&kvv1.GetRequest{Store: k.StoreName(), Ns: in.Ns, Key: in.Key}))
			})
			if err != nil {
				return nil, s.kvFail(err)
			}
			e := res.Msg.Entry
			v := KVValueView{Key: e.Key, Ns: e.Ns, Version: e.Version, ExpiresAt: msTime(e.ExpiresAtMs), ContentType: e.ContentType, Size: uint64(len(e.Value))}
			v.Value, v.Text, v.Data = kvs.Encode(e.ContentType, e.Value)
			return &struct{ Body KVValueView }{v}, nil
		})

	type kvPutIn struct {
		ID   string `path:"id"`
		Body struct {
			Ns          string  `json:"ns,omitempty"`
			Key         string  `json:"key"`
			Text        *string `json:"text,omitempty" doc:"The value as text."`
			Data        *string `json:"data,omitempty" doc:"The value as base64 bytes."`
			ContentType string  `json:"contentType,omitempty" doc:"Empty: application/json when text is JSON, text/plain for other text, application/octet-stream for data."`
			TTLMs       int64   `json:"ttlMs,omitempty" minimum:"0" doc:"Expire after this; 0: never (or the store's default expiry)."`
			KeepTTL     bool    `json:"keepTtl,omitempty" doc:"Keep the key's current expiry."`
			IfVersion   uint64  `json:"ifVersion,omitempty" doc:"Only if the key is still at this version (someone else may have changed it)."`
			IfAbsent    bool    `json:"ifAbsent,omitempty" doc:"Only if the key does not exist."`
		}
	}
	type KVWritten struct {
		Version   uint64     `json:"version"`
		ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "put-kv-value", Method: http.MethodPut, Path: "/v1/kv/{id}/value", Tags: tags,
		Summary: "Write one key", Description: "With ifVersion or ifAbsent the write only happens if nobody changed the key meanwhile (412 otherwise). Needs deploy permission."},
		func(ctx context.Context, in *kvPutIn) (*struct{ Body KVWritten }, error) {
			_, _, k, err := s.kvRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			b := in.Body
			if err := checkNsKey(b.Ns, b.Key, k); err != nil {
				return nil, err
			}
			if b.IfVersion > 0 && b.IfAbsent {
				return nil, problem(http.StatusBadRequest, "invalid", "Two conditions", "Set ifVersion (only at this version) or ifAbsent (only if absent), not both.")
			}
			if b.KeepTTL && b.TTLMs > 0 {
				return nil, problem(http.StatusBadRequest, "invalid", "Two expiries", "Set ttlMs or keepTtl, not both.")
			}
			ct := b.ContentType
			if ct == "" && b.Text != nil && json.Valid([]byte(*b.Text)) {
				ct = "application/json"
			}
			val, ct, err := kvs.Decode(nil, b.Text, b.Data, ct)
			if err != nil {
				return nil, problem(http.StatusBadRequest, "invalid", "No value", err.Error()+".")
			}
			if uint64(len(val)) > k.Settings.ValueMaxBytes {
				return nil, problem(http.StatusRequestEntityTooLarge, "value_too_large", "Value too large",
					fmt.Sprintf("The value is %d bytes, over this store's limit of %d. Raise Largest value in the store's settings, or keep large values in a bucket.", len(val), k.Settings.ValueMaxBytes))
			}
			p := &kvv1.PutRequest{Store: k.StoreName(), Ns: b.Ns, Key: b.Key, Value: val, ContentType: ct, KeepTtl: b.KeepTTL, IfVersion: b.IfVersion, IfAbsent: b.IfAbsent}
			switch {
			case b.TTLMs > 0:
				p.ExpiresAtMs = time.Now().UnixMilli() + b.TTLMs
			case !b.KeepTTL && k.Config.DefaultTTL > 0:
				p.ExpiresAtMs = time.Now().UnixMilli() + k.Config.DefaultTTL
			}
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.PutResponse], error) {
				return k.Backend.Put(ctx, connect.NewRequest(p))
			})
			if err != nil {
				return nil, s.kvFail(err)
			}
			if !res.Msg.Applied {
				return nil, kvChanged(b.Key, res.Msg.Version)
			}
			return &struct{ Body KVWritten }{KVWritten{res.Msg.Version, msTime(res.Msg.ExpiresAtMs)}}, nil
		})

	type kvDeleteIn struct {
		ID   string `path:"id"`
		Body struct {
			Ns        string   `json:"ns,omitempty"`
			Keys      []string `json:"keys" minItems:"1" maxItems:"1000"`
			IfVersion uint64   `json:"ifVersion,omitempty" doc:"Only with one key: delete it only if still at this version."`
		}
	}
	type KVCount struct {
		Count uint64 `json:"count"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-kv-keys", Method: http.MethodPost, Path: "/v1/kv/{id}/delete", Tags: tags,
		Summary: "Delete keys", Description: "Deletes the keys named, in batches of kv.bulk.max; count is how many existed. Cannot be undone. Audited."},
		func(ctx context.Context, in *kvDeleteIn) (*struct{ Body KVCount }, error) {
			_, pr, k, err := s.kvRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			b := in.Body
			if b.IfVersion > 0 && len(b.Keys) != 1 {
				return nil, problem(http.StatusBadRequest, "invalid", "ifVersion needs one key", "A version belongs to one key: name one key with ifVersion, or leave ifVersion out.")
			}
			for _, key := range b.Keys {
				if err := checkNsKey(b.Ns, key, k); err != nil {
					return nil, err
				}
			}
			var n uint64
			batch := kvs.SetBulkMax.Get(s.cfg, k.Chain())
			for i := 0; i < len(b.Keys); i += batch {
				part := b.Keys[i:min(i+batch, len(b.Keys))]
				got, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.BatchGetResponse], error) {
					return k.Backend.BatchGet(ctx, connect.NewRequest(&kvv1.BatchGetRequest{Store: k.StoreName(), Ns: b.Ns, Keys: part}))
				})
				if err != nil {
					return nil, s.kvFail(err)
				}
				ops := make([]*kvv1.Op, len(part))
				for j, key := range part {
					ops[j] = &kvv1.Op{Op: &kvv1.Op_Delete{Delete: &kvv1.DeleteRequest{Ns: b.Ns, Key: key, IfVersion: b.IfVersion}}}
				}
				res, err := k.Backend.Bulk(ctx, connect.NewRequest(&kvv1.BulkRequest{Store: k.StoreName(), Ops: ops}))
				if err != nil {
					return nil, s.kvFail(err)
				}
				if !res.Msg.Applied {
					return nil, kvChanged(part[res.Msg.FailedIndex], res.Msg.CurrentVersion)
				}
				for _, e := range got.Msg.Entries {
					if e.Version > 0 {
						n++
					}
				}
			}
			keys := b.Keys
			if len(keys) > 20 {
				keys = keys[:20]
			}
			if err := s.kvAudit(ctx, pr, k, "kv.keys_deleted", map[string]any{"ns": b.Ns, "count": n, "keys": keys}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body KVCount }{KVCount{n}}, nil
		})

	type kvExpireIn struct {
		ID   string `path:"id"`
		Body struct {
			Ns    string `json:"ns,omitempty"`
			Key   string `json:"key"`
			TTLMs int64  `json:"ttlMs" minimum:"0" doc:"Expire after this; 0: never."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "expire-kv-key", Method: http.MethodPost, Path: "/v1/kv/{id}/expire", Tags: tags,
		Summary: "Set or clear a key's expiry", Description: "ttlMs from now, or 0 so it never expires. Needs deploy permission."},
		func(ctx context.Context, in *kvExpireIn) (*struct{ Body KVWritten }, error) {
			_, _, k, err := s.kvRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			if err := checkNsKey(in.Body.Ns, in.Body.Key, k); err != nil {
				return nil, err
			}
			var at int64
			if in.Body.TTLMs > 0 {
				at = time.Now().UnixMilli() + in.Body.TTLMs
			}
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.ExpireResponse], error) {
				return k.Backend.Expire(ctx, connect.NewRequest(&kvv1.ExpireRequest{Store: k.StoreName(), Ns: in.Body.Ns, Key: in.Body.Key, ExpiresAtMs: at}))
			})
			if err != nil {
				return nil, s.kvFail(err)
			}
			return &struct{ Body KVWritten }{KVWritten{res.Msg.Version, msTime(res.Msg.ExpiresAtMs)}}, nil
		})

	type kvClearIn struct {
		ID   string `path:"id"`
		Body struct {
			Ns      string `json:"ns" doc:"The namespace to empty; \"\" is the default one."`
			Confirm string `json:"confirm" doc:"The store's name: clearing cannot be undone."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "clear-kv-namespace", Method: http.MethodPost, Path: "/v1/kv/{id}/clear", Tags: tags,
		Summary: "Delete every key of a namespace", Description: "Cannot be undone, so confirm must repeat the store's name. Runs in batches; if it is cut off, run it again to finish. Audited."},
		func(ctx context.Context, in *kvClearIn) (*struct{ Body KVCount }, error) {
			_, pr, k, err := s.kvRes(ctx, authz.Deploy, in.ID)
			if err != nil {
				return nil, err
			}
			if why := builtin.ValidNamespace(in.Body.Ns); why != "" {
				return nil, problem(http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
			}
			if in.Body.Confirm != k.Name {
				return nil, problem(http.StatusBadRequest, "confirm_required", "Confirm the clear",
					fmt.Sprintf("Clearing deletes keys of %s for good. Type the store's name to confirm: \"confirm\": %q.", k.Name, k.Name))
			}
			res, err := kvs.Call(ctx, s.qr.kv, k, func() (*connect.Response[kvv1.ClearResponse], error) {
				return k.Backend.Clear(ctx, connect.NewRequest(&kvv1.ClearRequest{Store: k.StoreName(), Ns: in.Body.Ns}))
			})
			if err != nil {
				return nil, s.kvFail(err)
			}
			if err := s.kvAudit(ctx, pr, k, "kv.cleared", map[string]any{"ns": in.Body.Ns, "count": res.Msg.Deleted}); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body KVCount }{KVCount{res.Msg.Deleted}}, nil
		})

	type KVConnection struct {
		URL       string `json:"url"`
		Token     string `json:"token" doc:"May read and write (KV_TOKEN)."`
		ReadToken string `json:"readToken" doc:"May only read (KV_READ_TOKEN)."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "kv-connection", Method: http.MethodGet, Path: "/v1/kv/{id}/connection", Tags: tags,
		Summary: "A key-value store's address and tokens", Description: "For a client outside Kild. Services connected on the canvas get them as variables. Needs manage permission; audited."},
		func(ctx context.Context, in *kvIDIn) (*struct{ Body KVConnection }, error) {
			e, pr, k, err := s.kvRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if len(s.qr.root.Secret) == 0 {
				return nil, problem(http.StatusServiceUnavailable, "unavailable", "Tokens are not ready", "The data API's signing key did not load at start; the server log says why. Restart Kild after fixing it.")
			}
			key := dataapi.EnvKey(s.qr.root, e.ID)
			out := KVConnection{URL: s.kvURL(pr.ID, k.ID), Token: dataapi.Mint(key, k.ID, k.Config.TokenGeneration, []string{dataapi.VerbRead, dataapi.VerbWrite}),
				ReadToken: dataapi.Mint(key, k.ID, k.Config.TokenGeneration, []string{dataapi.VerbRead})}
			if err := s.kvAudit(ctx, pr, k, "kv.token_read", nil); err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body KVConnection }{out}, nil
		})

	type kvRotateIn struct {
		ID   string `path:"id"`
		Body struct {
			Confirm  string `json:"confirm" doc:"The store's name: every token it has stops working at once."`
			Redeploy bool   `json:"redeploy,omitempty" doc:"Redeploy the services that reference it, so they get the new token."`
		}
	}
	type KVRotation struct {
		Generation int64    `json:"generation"`
		Redeployed []string `json:"redeployed" doc:"Services redeployed with the new token."`
		Connected  []string `json:"connected" doc:"Services that reference the store; until redeployed they get 401."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "rotate-kv-tokens", Method: http.MethodPost, Path: "/v1/kv/{id}/rotate", Tags: tags,
		Summary: "Rotate a key-value store's tokens", Description: "Revokes every token of the store at once (they get 401) by moving it to a new token generation, written as a new revision. Services that reference it need a redeploy; redeploy does it. Audited."},
		func(ctx context.Context, in *kvRotateIn) (*struct{ Body KVRotation }, error) {
			e, pr, k, err := s.kvRes(ctx, authz.Manage, in.ID)
			if err != nil {
				return nil, err
			}
			if in.Body.Confirm != k.Name {
				return nil, problem(http.StatusBadRequest, "confirm_required", "Confirm the rotation",
					fmt.Sprintf("Rotating revokes every token of %s at once. Type the store's name to confirm: \"confirm\": %q.", k.Name, k.Name))
			}
			r, err := s.rotateDataTokens(ctx, e, pr, k.ID, "kv", "key-value store "+k.Name, in.Body.Redeploy)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body KVRotation }{KVRotation(r)}, nil
		})

	s.mux.HandleFunc("GET /v1/kv/{id}/export", s.kvExport)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "export-kv", Method: http.MethodGet, Path: "/v1/kv/{id}/export", Tags: tags,
		Summary: "Export a store's keys",
		Description: "Streams the keys as NDJSON, one {ns, key, contentType, expiresAt, value|text|data} per line, from one consistent snapshot for stores that can (kv/builtin). " +
			"Without ns: every namespace. Import reads the same shape. Audited.",
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}, {Name: "ns", In: "query", Schema: &huma.Schema{Type: "string"}}},
		Responses:  map[string]*huma.Response{"200": {Description: "The keys", Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}}}})
	s.mux.HandleFunc("POST /v1/kv/{id}/import", s.kvImport)
	s.api.OpenAPI().AddOperation(&huma.Operation{OperationID: "import-kv", Method: http.MethodPost, Path: "/v1/kv/{id}/import", Tags: tags,
		Summary: "Import keys",
		Description: "Reads NDJSON in the export's shape (a line's own ns wins over the ns parameter) and writes each key, in batches of kv.bulk.max, so running it again gives the same data. " +
			"Lines that cannot be written are skipped and named (at most 100). Largest body: kv.import.max_bytes. Needs deploy permission; audited.",
		Parameters:  []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}, {Name: "ns", In: "query", Schema: &huma.Schema{Type: "string"}}},
		RequestBody: &huma.RequestBody{Content: map[string]*huma.MediaType{"application/x-ndjson": {Schema: &huma.Schema{Type: "string"}}}},
		Responses: map[string]*huma.Response{"200": {Description: "What was written", Content: map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: "object",
			Properties: map[string]*huma.Schema{"count": {Type: "integer"}, "skipped": {Type: "array", Items: &huma.Schema{Type: "object",
				Properties: map[string]*huma.Schema{"line": {Type: "integer"}, "reason": {Type: "string"}}}}}}}}}}})
}

// kvChanged is the 412 of a conditional write someone else got to first.
func kvChanged(key string, current uint64) error {
	if current == 0 {
		return problem(http.StatusPreconditionFailed, "version_mismatch", "The key changed",
			fmt.Sprintf("%q was deleted (or created) by someone else meanwhile, so nothing was written. Reload it and try again.", key))
	}
	return problem(http.StatusPreconditionFailed, "version_mismatch", "The key changed",
		fmt.Sprintf("Someone else changed %q meanwhile (it is at version %d now), so nothing was written. Reload it, then save again.", key, current))
}

// kvRaw resolves a kv resource for a handler outside Huma, writing the problem itself.
func (s *Server) kvRaw(w http.ResponseWriter, r *http.Request, act authz.Action) (*domain.Project, *kvs.KV, bool) {
	ctx := r.Context()
	if principalFrom(ctx) == nil {
		writeProblem(w, http.StatusUnauthorized, "unauthenticated", "Not signed in", "Sign in, or send a token as Authorization: Bearer kild_pat_….")
		return nil, nil, false
	}
	_, pr, k, err := s.kvRes(ctx, act, r.PathValue("id"))
	if err != nil {
		writeHumaError(w, err)
		return nil, nil, false
	}
	return pr, k, true
}

func (s *Server) kvExport(w http.ResponseWriter, r *http.Request) {
	pr, k, ok := s.kvRaw(w, r, authz.Read)
	if !ok {
		return
	}
	var ns *string
	if q := r.URL.Query(); q.Has("ns") {
		v := q.Get("ns")
		if why := builtin.ValidNamespace(v); why != "" {
			writeProblem(w, http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
			return
		}
		ns = &v
	}
	if err := s.kvAudit(r.Context(), pr, k, "kv.exported", map[string]any{"ns": ns}); err != nil {
		writeHumaError(w, s.fail(err))
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="`+strings.Map(func(c rune) rune {
		if c == '"' || c == '\\' || c < 0x20 {
			return '_'
		}
		return c
	}, k.Name)+`.ndjson"`)
	n, err := s.qr.kv.Export(r.Context(), k, ns, w)
	if err != nil && r.Context().Err() == nil {
		// Headers are out: end the stream with an error line a reader notices.
		s.log.Warn("key-value export cut off", "kv", k.ID, "keys", n, "err", err)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "the export stopped after " + strconv.Itoa(n) + " keys: " + kvs.Message(err) + ". Run it again."})
	}
}

func (s *Server) kvImport(w http.ResponseWriter, r *http.Request) {
	pr, k, ok := s.kvRaw(w, r, authz.Deploy)
	if !ok {
		return
	}
	ns := r.URL.Query().Get("ns")
	if why := builtin.ValidNamespace(ns); why != "" {
		writeProblem(w, http.StatusBadRequest, "invalid_namespace", "Invalid namespace", why+".")
		return
	}
	limit := int64(kvs.SetImportMax.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: pr.ID}}))
	body := http.MaxBytesReader(w, r.Body, limit)
	n, skipped, err := s.qr.kv.Import(r.Context(), k, ns, body)
	if aerr := s.kvAudit(r.Context(), pr, k, "kv.imported", map[string]any{"ns": ns, "count": n, "skipped": len(skipped)}); aerr != nil {
		s.log.Warn("key-value import audit", "kv", k.ID, "err", aerr)
	}
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Import too large",
				fmt.Sprintf("The file is over kv.import.max_bytes (%d bytes); the first %d keys were written. Split the file, or raise the setting; running an import again is safe.", limit, n))
			return
		}
		herr := s.kvFail(err)
		var p *Problem
		if errors.As(herr, &p) {
			p.Detail = fmt.Sprintf("%s (the first %d keys were written; running the import again is safe)", p.Detail, n)
		}
		writeHumaError(w, herr)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"count": n, "skipped": skipped}) // the client may have left
}

// dataRotation is the outcome of rotating a data API resource's tokens.
type dataRotation struct {
	Generation int64
	Redeployed []string
	Connected  []string
}

// usersOf are the services that hold a value of resource id (keys: only these),
// in a variable or in a file, directly or through others: who needs a new
// deployment once the value changes.
func (s *Server) usersOf(ctx context.Context, tx store.Tx, envID string, doc *domain.Document, id string, keys ...string) []string {
	return slices.DeleteFunc(rotation.Users(deploy.WithFiles(ctx, vars.NewOpener(s.st.Sealer(), tx, envID), doc), id, keys...),
		func(sid string) bool { return !deployable(doc.Resources[sid].Kind) })
}

// rotateDataTokens moves a queue or key-value store to a new token
// generation (a new revision), redeploying the services that reference it
// when redeploy is set, and audits it as <kind>.tokens_rotated.
func (s *Server) rotateDataTokens(ctx context.Context, e *domain.Environment, pr *domain.Project, id, kind, label string, redeploy bool) (dataRotation, error) {
	out := dataRotation{Redeployed: []string{}, Connected: []string{}}
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		rev, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		doc := rev.Document
		r := doc.Resources[id]
		if r == nil {
			return fmt.Errorf("%s %s: %w", kind, id, store.ErrNotFound)
		}
		var sp map[string]any
		if err := json.Unmarshal(r.Spec, &sp); err != nil || sp == nil {
			sp = map[string]any{}
		}
		cfg, _ := sp["config"].(map[string]any)
		if cfg == nil {
			cfg = map[string]any{}
		}
		out.Generation = kvs.ConfigOf(r).TokenGeneration + 1 // spec.config.tokenGeneration, the same for queues
		cfg["tokenGeneration"] = out.Generation
		sp["config"] = cfg
		nr := *r
		if nr.Spec, err = json.Marshal(sp); err != nil {
			return err
		}
		doc.Resources[id] = &nr
		nrev, err := tx.AppendRevision(ctx, e.ID, rev.Number, doc, "Rotated the tokens of "+label)
		if err != nil {
			return err
		}
		for _, sid := range s.usersOf(ctx, tx, e.ID, doc, id) {
			sr := doc.Resources[sid]
			out.Connected = append(out.Connected, sr.Name)
			if redeploy {
				if _, err := s.createDeployment(ctx, tx, e, nrev.Number, doc, sid, label+" rotated its tokens: redeploy"); err != nil {
					return err
				}
				out.Redeployed = append(out.Redeployed, sr.Name)
			}
		}
		return audit.Record(ctx, tx, audit.Entry{Action: kind + ".tokens_rotated", TargetKind: kind, TargetID: id, TargetName: r.Name, WorkspaceID: pr.WorkspaceID, ProjectID: pr.ID,
			Meta: map[string]any{"generation": out.Generation, "redeployed": out.Redeployed}})
	})
	return out, err
}
