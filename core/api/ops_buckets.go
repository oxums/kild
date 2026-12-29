package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/dataapi"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/netx"
	"github.com/lu2000luk/kild/core/s3gw"
	"github.com/lu2000luk/kild/core/s3gw/buckets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	"github.com/lu2000luk/kild/core/vars"
	livev1 "github.com/lu2000luk/kild/gen/kild/live/v1"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	telemetryv1 "github.com/lu2000luk/kild/gen/kild/telemetry/v1"
)

// Buckets (docs/24-p2-storage.md): the S3 gateway, bucket views, the object
// browser's endpoints, presigned URLs and per-bucket keys. Bucket resources
// are ordinary resources of kind "bucket"; core/s3gw/buckets gives them
// storage, keys and credential variables.

type storageP2 struct {
	svc *buckets.Service
	gw  *s3gw.Gateway
}

var (
	setBucketListMax = config.NewInt("s3.api.list_max", 1000, config.Range(1, 1000), config.IsAdvanced(),
		config.Desc("Object list page size", "Most objects one page of the bucket browser's listing returns."))
	setBucketBulkMax = config.NewInt("s3.api.bulk_max", 100_000, config.Range(1, 10_000_000), config.IsAdvanced(),
		config.Desc("Bulk object operation limit", "Most objects one delete-folder, empty-bucket or copy-folder request touches; run it again for the rest."))
	setBucketViewTimeout = config.NewDuration("s3.api.usage_timeout", 2*time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.IsAdvanced(),
		config.Desc("Bucket usage wait", "How long a bucket view waits for the storage component to report usage before showing the bucket without it."))
)

var bucketSchema = mustJSON(map[string]any{
	"type": "object",
	"x-ui": x{"groups": x{"Storage": x{"icon": "database", "description": "How much the bucket may hold and who can read it.", "docs": docs + "#buckets", "order": 1}, "Time travel": timeTravelGroup}},
	"properties": map[string]any{
		"timeTravel": timeTravelProperty,
		"maxBytes": x{"x-kild-impact": "none", "type": "integer", "title": "Max size", "default": 0, "minimum": 0, "maximum": int64(1) << 50,
			"description": "Uploads past this are refused. 0: no limit of its own (s3.buckets.default_max_bytes and quotas still apply).", "x-ui": x{"widget": "bytes", "group": "Storage"}},
		"publicRead": x{"x-kild-impact": "deploy", "type": "boolean", "title": "Public read", "default": false,
			"description": "Anyone with an object's URL can download it, without a key. Listing and writing still need a key.", "x-ui": x{"group": "Storage"}},
		// Public listing and prefixes widen or narrow what is exposed, so they are reviewed like publicRead; CORS
		// rules grant nothing a request couldn't do without a browser, so they apply at once (D164).
		"publicList": x{"x-kild-impact": "deploy", "type": "boolean", "title": "Public listing", "default": false,
			"description": "With Public read, anyone can also list the keys (ListObjects). Off: only someone who knows a key can fetch it.", "x-ui": x{"group": "Storage"}},
		"publicPrefixes": x{"x-kild-impact": "deploy", "type": "array", "title": "Public folders", "items": x{"type": "string", "minLength": 1, "maxLength": 1024},
			"description": "With Public read, only keys under these prefixes are public (e.g. assets/). Empty: the whole bucket.", "x-ui": x{"group": "Storage"}},
		"cors": x{"x-kild-impact": "none", "type": "array", "title": "CORS rules", "items": x{"type": "object"},
			"description": "Which web origins may call the bucket from a browser, as S3's CORSConfiguration; first match wins. Empty: setting s3.gateway.cors.origins applies.", "x-ui": x{"group": "Storage"}},
	},
})

func (s *Server) initStorage() {
	if s.storage.svc != nil {
		return
	}
	conn := func(id string) (component.Conn, error) {
		if s.host == nil {
			return component.Conn{}, errors.New("no component host")
		}
		return s.host.Conn(id)
	}
	s.storage.svc = buckets.New(buckets.Options{Store: s.st, Config: s.cfg, Logger: s.log.With("area", "buckets"), Conn: conn, Quota: s.team.quota,
		OnCredentials: s.redeployBucketUsers})
	s.storage.gw = s3gw.New(s3gw.Options{Resolver: s.storage.svc, Config: s.cfg, Logger: s.log.With("area", "s3gw")})
}

// redeployBucketUsers redeploys, at the head revision, the services that
// reference new buckets but were deployed before their credentials were
// written (a template that creates a bucket and the app using it in one
// apply, D79): their variables were frozen empty. Services never deployed are
// left alone; a newer deployment supersedes one still waiting.
func (s *Server) redeployBucketUsers(ctx context.Context, e *domain.Environment, ids []string) {
	ctx = store.WithActor(ctx, "system")
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		head, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		latest, err := tx.LatestDeployments(ctx, e.ID)
		if err != nil {
			return err
		}
		res := vars.NewResolver(head.Document)
		for id, r := range head.Document.Resources {
			l := latest[id]
			if r == nil || !deployable(r.Kind) || l == nil || l.Revision >= head.Number {
				continue
			}
			uses := ""
			for _, ref := range res.References(id) {
				if slices.Contains(ids, ref) {
					uses = head.Document.Resources[ref].Name
				}
			}
			if uses == "" {
				continue
			}
			d, err := s.createDeployment(ctx, tx, e, head.Number, head.Document, id, "Bucket "+uses+" is ready: redeploy")
			if err != nil {
				return err
			}
			s.logs.append(id, d.ID, "system", "Bucket "+uses+" got its credentials after this service was deployed, so it redeploys with them")
		}
		return nil
	})
	if err != nil {
		s.log.Warn("redeploying services after new bucket credentials", "environment", e.ID, "err", err)
	}
}

func (s *Server) startStorage(ctx context.Context) {
	s.initStorage()
	s.wg.Add(2)
	go func() { defer s.wg.Done(); s.storage.svc.Run(ctx) }()
	go func() { defer s.wg.Done(); s.recordBucketMetrics(ctx) }()
}

// bucketMetrics is a bucket's sample for the environment's live metrics
// topic: gateway data in and out (netRxBps, netTxBps) and what it stores
// (diskUsedBytes, of diskLimitBytes when it has a max). None before its storage exists.
func (s *Server) bucketMetrics(ctx context.Context, envID, resID string) []*livev1.ResourceMetrics {
	recs, err := s.storage.svc.Cached(ctx, envID)
	if err != nil {
		return nil
	}
	for _, r := range recs {
		if r.ResourceID != resID || r.DeletedAt != nil {
			continue
		}
		in, out := s.storage.svc.Rates(r.Name)
		m := &livev1.ResourceMetrics{ResourceId: resID, NetRxBps: uint64(in), NetTxBps: uint64(out), DiskLimitBytes: uint64(max(r.MaxBytes, 0))} //nolint:gosec // non-negative
		if u, err := s.storage.svc.UsageOf(ctx, r, false); err == nil {
			m.DiskUsedBytes = u.Bytes + u.UploadBytes
		}
		return []*livev1.ResourceMetrics{m}
	}
	return nil
}

// recordBucketMetrics stores bucket traffic and size in the telemetry store
// every telemetry.metrics.store_interval, labelled like a service's metrics
// (service = the bucket resource id), so history and charts work the same:
// net_rx_bps and net_tx_bps for data in and out, bucket_stored_bytes for size.
func (s *Server) recordBucketMetrics(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setStoreEvery.Get(s.cfg, config.Instance)):
		}
		if s.obs == nil || s.obs.pipe == nil {
			continue
		}
		recs, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: buckets.KindBucket}, store.Page{Limit: 100_000})
		if err != nil {
			continue
		}
		now := time.Now().UnixMilli()
		for _, raw := range recs.Items {
			var r buckets.Record
			if json.Unmarshal(raw.Data, &r) != nil || r.DeletedAt != nil {
				continue
			}
			labels := map[string]string{telemetry.KeyService: r.ResourceID, telemetry.KeyEnvironment: r.EnvironmentID, telemetry.KeyProject: r.ProjectID}
			in, out := s.storage.svc.Rates(r.Name)
			pts := []*telemetryv1.MetricPoint{{Name: "net_rx_bps", Labels: labels, TimeMs: now, Value: in}, {Name: "net_tx_bps", Labels: labels, TimeMs: now, Value: out}}
			if u, err := s.storage.svc.UsageOf(ctx, &r, false); err == nil {
				pts = append(pts, &telemetryv1.MetricPoint{Name: "bucket_stored_bytes", Labels: labels, TimeMs: now, Value: float64(u.Bytes + u.UploadBytes)})
			}
			s.obs.pipe.Metrics(pts...)
		}
	}
}

// ServeS3 starts the S3 gateway on s3.gateway.listen until ctx ends.
// publicURL is the dashboard's URL, the default ENDPOINT host.
func (s *Server) ServeS3(ctx context.Context, publicURL string) error {
	s.initStorage()
	s.storage.svc.SetPublicURL(publicURL)
	addr := s3gw.SetListen.Get(s.cfg, config.Instance)
	if addr == "" || addr == "off" {
		s.log.Info("S3 gateway off (s3.gateway.listen is empty)")
		return nil
	}
	ln, err := netx.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("the S3 gateway cannot listen on %s (%w): another program uses the port (find it with: ss -ltnp | grep %s). "+
			"Set s3.gateway.listen to a free address (KILD_S3_GATEWAY_LISTEN=:7691), or empty to turn the gateway off", addr, err, strings.TrimPrefix(addr, ":"))
	}
	s.log.Info("S3 gateway listening", "addr", ln.Addr().String(), "endpoint", s.storage.svc.Endpoint())
	go func() {
		if err := s.storage.gw.Serve(ctx, ln); err != nil {
			s.log.Error("S3 gateway stopped", "err", err)
		}
	}()
	return nil
}

// S3Handler is the S3 gateway as an http.Handler, for tests and for mounting
// it on another listener.
func (s *Server) S3Handler() http.Handler {
	s.initStorage()
	return s.storage.gw
}

// ---- views ----

// BucketUsageView is a bucket's measured size.
type BucketUsageView struct {
	Objects          int64     `json:"objects"`
	Bytes            int64     `json:"bytes"`
	MultipartUploads int64     `json:"multipartUploads" doc:"Unfinished multipart uploads; their parts count towards bytes."`
	MeasuredAt       time.Time `json:"measuredAt"`
}

// BucketView is a bucket resource with its storage record.
type BucketView struct {
	ID              string           `json:"id" doc:"The bucket resource's id."`
	EnvironmentID   string           `json:"environmentId"`
	Name            string           `json:"name"`
	S3Name          string           `json:"s3Name" doc:"The name S3 clients use; kept when the resource is renamed."`
	Endpoint        string           `json:"endpoint"`
	Region          string           `json:"region"`
	StorageInstance string           `json:"storageInstance" doc:"The storage component instance holding the data."`
	Usage           *BucketUsageView `json:"usage,omitempty" doc:"Absent when the storage component did not answer in time."`
	MaxBytes        int64            `json:"maxBytes" doc:"0: no limit of its own."`
	Public          bool             `json:"public" doc:"Anyone can read objects without a key."`
	PublicList      bool             `json:"publicList" doc:"With public: anyone can also list the keys."`
	PublicPrefixes  []string         `json:"publicPrefixes,omitempty" doc:"With public: only keys under these prefixes are public; empty: the whole bucket."`
	PublicBlocked   bool             `json:"publicBlocked,omitempty" doc:"The bucket is public but setting s3.gateway.public.allowed is off, so anonymous requests are refused."`
	PublicURLs      []string         `json:"publicUrls,omitempty" doc:"With public: the base URLs anonymous clients use (path-style on the endpoint, and virtual-host style when s3.gateway.host is set); append an object key."`
	CORS            []s3gw.CORSRule  `json:"cors,omitempty" doc:"The bucket's own CORS rules, first match wins; empty: setting s3.gateway.cors.origins applies."`
	KeysCount       int              `json:"keysCount"`
	CreatedAt       time.Time        `json:"createdAt"`
	DeletedAt       *time.Time       `json:"deletedAt,omitempty" doc:"Set while the bucket is deleted and its data is still kept."`
	RestoreUntil    *time.Time       `json:"restoreUntil,omitempty" doc:"When the data of a deleted bucket is erased for good."`
}

func (s *Server) bucketViews(ctx context.Context, recs []*buckets.Record) ([]BucketView, error) {
	names := make([]string, len(recs))
	for i, r := range recs {
		names[i] = r.Name
	}
	counts := map[string]int{}
	if len(names) > 0 {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: buckets.KindKey, Scope: "bucket", ScopeIDs: names}, store.Page{Limit: 100_000})
		if err != nil {
			return nil, err
		}
		for _, k := range l.Items {
			counts[k.ScopeID]++
		}
	}
	out := make([]BucketView, 0, len(recs))
	uctx, cancel := context.WithTimeout(ctx, setBucketViewTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	for _, r := range recs {
		var res domain.Resource
		_ = json.Unmarshal(r.Resource, &res)
		v := BucketView{ID: r.ResourceID, EnvironmentID: r.EnvironmentID, Name: res.Name, S3Name: r.Name, Endpoint: s.storage.svc.Endpoint(), Region: s.storage.svc.Region(),
			StorageInstance: r.Instance, MaxBytes: r.MaxBytes, Public: r.PublicRead, KeysCount: counts[r.Name], CreatedAt: r.CreatedAt, DeletedAt: r.DeletedAt,
			PublicList: r.PublicList, PublicPrefixes: r.PublicPrefixes, CORS: r.CORS}
		if r.PublicRead {
			v.PublicBlocked = !s3gw.SetPublicAllowed.Get(s.cfg, config.Instance)
			v.PublicURLs = publicURLs(v.Endpoint, r.Name, s3gw.SetHost.Get(s.cfg, config.Instance))
		}
		if r.DeletedAt != nil {
			end := s.storage.svc.GraceEnd(r)
			v.RestoreUntil = &end
		} else if u, err := s.storage.svc.UsageOf(uctx, r, false); err == nil {
			v.Usage = &BucketUsageView{Objects: int64(min(u.Objects, 1<<62)), Bytes: int64(min(u.Bytes+u.UploadBytes, 1<<62)), //nolint:gosec // capped
				MultipartUploads: int64(min(u.Uploads, 1<<62)), MeasuredAt: time.UnixMilli(u.MeasuredAtMs).UTC()} //nolint:gosec // capped
		}
		out = append(out, v)
	}
	return out, nil
}

// bucket loads a bucket of an environment the caller may act on.
func (s *Server) bucket(ctx context.Context, act authz.Action, envID, resID string) (*domain.Environment, *buckets.Record, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, nil, err
	}
	e, _, err := s.Authz.Env(ctx, p, act, envID)
	if err != nil {
		return nil, nil, err
	}
	rec, err := s.bucketRecord(ctx, e, resID)
	return e, rec, err
}

// bucketRecord is a bucket of e. No authorization: callers check.
func (s *Server) bucketRecord(ctx context.Context, e *domain.Environment, resID string) (*buckets.Record, error) {
	s.initStorage()
	rec, err := s.storage.svc.ByResource(ctx, e.ID, resID)
	if errors.Is(err, store.ErrNotFound) { // just deployed: make its storage now instead of waiting for the next pass
		if _, rerr := s.storage.svc.Reconcile(ctx, e); rerr != nil {
			return nil, problem(http.StatusServiceUnavailable, "bucket_storage", "Bucket storage unavailable", rerr.Error())
		}
		rec, err = s.storage.svc.ByResource(ctx, e.ID, resID)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, problem(http.StatusNotFound, "no_bucket", "No such bucket",
			fmt.Sprintf("Environment %s has no deployed bucket %s. A bucket added in your draft gets its storage once the change is applied.", e.Name, resID))
	}
	return rec, err
}

func (s *Server) liveBucket(ctx context.Context, act authz.Action, envID, resID string) (*domain.Environment, *buckets.Record, *s3gw.Bucket, error) {
	e, rec, err := s.bucket(ctx, act, envID, resID)
	if err != nil {
		return nil, nil, nil, err
	}
	gb, err := s.openBucket(rec)
	return e, rec, gb, err
}

func (s *Server) openBucket(rec *buckets.Record) (*s3gw.Bucket, error) {
	if rec.DeletedAt != nil {
		return nil, problem(http.StatusGone, "bucket_deleted", "Bucket deleted",
			fmt.Sprintf("“%s” was deleted; its data is kept until %s. Restore it to use it again (POST …/restore).", rec.Name, s.storage.svc.GraceEnd(rec).Format(time.RFC1123)))
	}
	gb, err := s.storage.svc.GatewayBucket(rec)
	if err != nil {
		return nil, problem(http.StatusServiceUnavailable, "bucket_storage", "Bucket storage unavailable", err.Error())
	}
	return gb, nil
}

// storageErr turns a storage component error into a problem.
func storageErr(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return problem(http.StatusNotFound, "not_found", "Not found", connectMsg(err))
	case connect.CodeInvalidArgument:
		return problem(http.StatusUnprocessableEntity, "invalid", "Not accepted", connectMsg(err))
	case connect.CodeFailedPrecondition:
		return problem(http.StatusPreconditionFailed, "precondition", "Precondition failed", connectMsg(err))
	case connect.CodeResourceExhausted:
		return problem(http.StatusInsufficientStorage, "storage_full", "Storage full", connectMsg(err))
	case connect.CodeUnavailable:
		return problem(http.StatusServiceUnavailable, "storage_unavailable", "Bucket storage unavailable", connectMsg(err)+". Check the storage component in Settings → Components.")
	}
	return err
}

func (s *Server) auditStorage(ctx context.Context, e *domain.Environment, action, kind, id, name string, meta any) {
	err := s.st.Tx(ctx, func(tx store.Tx) error {
		if _, ok := tx.(audit.Store); !ok {
			return nil
		}
		err := audit.RecordWith(ctx, s.cfg, tx, audit.Entry{Action: action, TargetKind: kind, TargetID: id, TargetName: name, ProjectID: e.ProjectID, Meta: meta})
		if errors.Is(err, audit.ErrUnsupported) {
			return nil
		}
		return err
	})
	if err != nil {
		s.log.Warn("audit", "action", action, "err", err)
	}
}

// ---- object helpers ----

// eachObject lists every key under prefix (no delimiter), up to s3.api.bulk_max.
func eachObject(ctx context.Context, b *s3gw.Bucket, prefix string, limit int, fn func(*storagev1.ObjectInfo) error) (truncated bool, err error) {
	token, n := "", 0
	for {
		res, err := b.Storage.ListObjects(ctx, connect.NewRequest(&storagev1.ListObjectsRequest{Bucket: b.Backend, Prefix: prefix, ContinuationToken: token, MaxKeys: 1000}))
		if err != nil {
			return false, err
		}
		for _, o := range res.Msg.Objects {
			if n >= limit {
				return true, nil
			}
			if err := fn(o); err != nil {
				return false, err
			}
			n++
		}
		if !res.Msg.Truncated {
			return false, nil
		}
		token = res.Msg.NextContinuationToken
	}
}

// deleteKeys deletes keys in batches of 1000 and returns how many went.
func deleteKeys(ctx context.Context, b *s3gw.Bucket, keys []string) (int, error) {
	n := 0
	for len(keys) > 0 {
		batch := keys[:min(1000, len(keys))]
		keys = keys[len(batch):]
		res, err := b.Storage.DeleteObjects(ctx, connect.NewRequest(&storagev1.DeleteObjectsRequest{Bucket: b.Backend, Keys: batch}))
		if err != nil {
			return n, err
		}
		for _, r := range res.Msg.Results {
			if r.Error == "" {
				n++
			}
		}
	}
	return n, nil
}

// ObjectView is one object in a listing.
type ObjectView struct {
	Key          string            `json:"key"`
	Size         int64             `json:"size"`
	ETag         string            `json:"etag,omitempty"`
	ContentType  string            `json:"contentType,omitempty"`
	LastModified time.Time         `json:"lastModified"`
	Metadata     map[string]string `json:"metadata,omitempty"`
}

func objectView(o *storagev1.ObjectInfo) ObjectView {
	return ObjectView{Key: o.Key, Size: int64(min(o.Size, 1<<62)), ETag: o.Etag, ContentType: o.ContentType, //nolint:gosec // capped
		LastModified: time.UnixMilli(o.LastModifiedMs).UTC(), Metadata: o.Metadata}
}

// objectPage is one page of a listing.
type objectPage struct {
	Prefix  string       `json:"prefix"`
	Objects []ObjectView `json:"objects"`
	Folders []string     `json:"folders" doc:"Common prefixes, each ending in the delimiter."`
	Next    string       `json:"next,omitempty" doc:"Pass as after for the next page; absent on the last page."`
}

// listObjects is one page; limit 0: s3.api.list_max.
func (s *Server) listObjects(ctx context.Context, b *s3gw.Bucket, prefix, delimiter, after string, limit int) (*objectPage, error) {
	if limit <= 0 {
		limit = setBucketListMax.Get(s.cfg, config.Instance)
	}
	res, err := b.Storage.ListObjects(ctx, connect.NewRequest(&storagev1.ListObjectsRequest{Bucket: b.Backend, Prefix: prefix, Delimiter: delimiter,
		ContinuationToken: after, MaxKeys: uint32(min(limit, 1000))})) //nolint:gosec // bounded
	if err != nil {
		return nil, storageErr(err)
	}
	out := &objectPage{Prefix: prefix, Objects: make([]ObjectView, 0, len(res.Msg.Objects)), Folders: res.Msg.CommonPrefixes}
	if out.Folders == nil {
		out.Folders = []string{}
	}
	for _, o := range res.Msg.Objects {
		out.Objects = append(out.Objects, objectView(o))
	}
	if res.Msg.Truncated {
		out.Next = res.Msg.NextContinuationToken
	}
	return out, nil
}

func (s *Server) registerBuckets() {
	s.initStorage()
	tags := []string{"Buckets"}
	type envIn struct {
		Env string `path:"env"`
	}
	type bucketIn struct {
		Env string `path:"env"`
		ID  string `path:"id" doc:"The bucket resource's id."`
	}

	huma.Register(s.api, huma.Operation{OperationID: "list-buckets", Method: http.MethodGet, Path: "/v1/environments/{env}/buckets", Tags: tags,
		Summary: "An environment's buckets", Description: "Deployed buckets with usage and key counts, and deleted buckets still in their grace period (s3.buckets.delete_grace). Usage is cached (s3.buckets.usage_refresh)."},
		func(ctx context.Context, in *envIn) (*struct {
			Body struct {
				Items []BucketView `json:"items"`
			}
		}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, _, err := s.Authz.Env(ctx, p, authz.Read, in.Env)
			if err != nil {
				return nil, s.fail(err)
			}
			s.initStorage()
			recs, rerr := s.storage.svc.Reconcile(ctx, e)
			if rerr != nil && recs == nil {
				return nil, problem(http.StatusServiceUnavailable, "bucket_storage", "Bucket storage unavailable", rerr.Error())
			}
			views, err := s.bucketViews(ctx, recs)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &struct {
				Body struct {
					Items []BucketView `json:"items"`
				}
			}{}
			out.Body.Items = views
			return out, nil
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-bucket", Method: http.MethodGet, Path: "/v1/environments/{env}/buckets/{id}", Tags: tags,
		Summary: "One bucket", Description: "Usage is measured fresh."},
		func(ctx context.Context, in *bucketIn) (*struct{ Body BucketView }, error) {
			_, rec, err := s.bucket(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			s.storage.svc.Forget(rec.Name)
			v, err := s.bucketViews(ctx, []*buckets.Record{rec})
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body BucketView }{v[0]}, nil
		})

	type listIn struct {
		Env       string `path:"env"`
		ID        string `path:"id"`
		Prefix    string `query:"prefix" doc:"Only keys starting with this, e.g. a folder \"photos/\"."`
		Delimiter string `query:"delimiter" default:"/" doc:"Keys past it roll up into folders. Empty: a flat listing."`
		After     string `query:"after" doc:"The next cursor of the previous page."`
		Limit     int    `query:"limit" minimum:"0" maximum:"1000" doc:"0: s3.api.list_max."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-bucket-objects", Method: http.MethodGet, Path: "/v1/environments/{env}/buckets/{id}/objects", Tags: tags,
		Summary: "List objects", Description: "Lexicographic by key, like S3's ListObjectsV2. Folders are common prefixes."},
		func(ctx context.Context, in *listIn) (*struct{ Body objectPage }, error) {
			_, _, b, err := s.liveBucket(ctx, authz.Read, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.listObjects(ctx, b, in.Prefix, in.Delimiter, in.After, in.Limit)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body objectPage }{*out}, nil
		})

	type delIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Keys    []string `json:"keys,omitempty" maxItems:"10000" doc:"Exact keys to delete."`
			Prefix  string   `json:"prefix,omitempty" doc:"Delete everything under this prefix (a folder). Needs confirm."`
			Confirm bool     `json:"confirm,omitempty"`
		}
	}
	type countOut struct {
		Body struct {
			Deleted   int  `json:"deleted"`
			Truncated bool `json:"truncated,omitempty" doc:"More objects remain past s3.api.bulk_max: send the request again."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "delete-bucket-objects", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/objects/delete", Tags: tags,
		Summary: "Delete objects", Description: "Exact keys, or everything under a prefix with confirm. Deleted objects can't be recovered."},
		func(ctx context.Context, in *delIn) (*countOut, error) {
			e, rec, b, err := s.liveBucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			keys := in.Body.Keys
			out := &countOut{}
			if in.Body.Prefix != "" {
				if !in.Body.Confirm {
					return nil, problem(http.StatusUnprocessableEntity, "confirm_required", "Confirm deleting a folder",
						fmt.Sprintf("Deleting everything under %q can't be undone. Send confirm: true to go ahead.", in.Body.Prefix))
				}
				out.Body.Truncated, err = eachObject(ctx, b, in.Body.Prefix, setBucketBulkMax.Get(s.cfg, config.Instance), func(o *storagev1.ObjectInfo) error {
					keys = append(keys, o.Key)
					return nil
				})
				if err != nil {
					return nil, s.fail(storageErr(err))
				}
			}
			if out.Body.Deleted, err = deleteKeys(ctx, b, keys); err != nil {
				return nil, s.fail(storageErr(err))
			}
			s.storage.svc.Forget(rec.Name)
			if in.Body.Prefix != "" {
				s.auditStorage(ctx, e, "bucket.objects_deleted", "bucket", rec.ResourceID, rec.Name, map[string]any{"prefix": in.Body.Prefix, "deleted": out.Body.Deleted})
			}
			return out, nil
		})

	type copyIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			From string `json:"from" minLength:"1" doc:"Source key; ending in / copies a whole folder."`
			To   string `json:"to" minLength:"1" doc:"Destination key (or folder, ending in /)."`
			Move bool   `json:"move,omitempty" doc:"Delete the source after copying (rename)."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "copy-bucket-objects", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/objects/copy", Tags: tags,
		Summary: "Copy, move or rename objects", Description: "Server-side copy inside the bucket. A source ending in / copies every object under it."},
		func(ctx context.Context, in *copyIn) (*struct {
			Body struct {
				Copied int `json:"copied"`
			}
		}, error) {
			_, rec, b, err := s.liveBucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			from, to := in.Body.From, in.Body.To
			folder := strings.HasSuffix(from, "/")
			if folder != strings.HasSuffix(to, "/") {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Folder and key mixed", "Copy a folder (ending in /) to a folder, and a key to a key.")
			}
			if folder && strings.HasPrefix(to, from) {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Folder into itself", fmt.Sprintf("%s is inside %s: pick a destination outside it.", to, from))
			}
			pairs := [][2]string{{from, to}}
			if folder {
				pairs = nil
				if _, err := eachObject(ctx, b, from, setBucketBulkMax.Get(s.cfg, config.Instance), func(o *storagev1.ObjectInfo) error {
					pairs = append(pairs, [2]string{o.Key, to + strings.TrimPrefix(o.Key, from)})
					return nil
				}); err != nil {
					return nil, s.fail(storageErr(err))
				}
			}
			var moved []string
			for _, p := range pairs {
				if _, err := b.Storage.CopyObject(ctx, connect.NewRequest(&storagev1.CopyObjectRequest{SrcBucket: b.Backend, SrcKey: p[0], DstBucket: b.Backend, DstKey: p[1]})); err != nil {
					return nil, s.fail(storageErr(err))
				}
				moved = append(moved, p[0])
			}
			if in.Body.Move {
				if _, err := deleteKeys(ctx, b, moved); err != nil {
					return nil, s.fail(storageErr(err))
				}
			}
			s.storage.svc.Forget(rec.Name)
			out := &struct {
				Body struct {
					Copied int `json:"copied"`
				}
			}{}
			out.Body.Copied = len(pairs)
			return out, nil
		})

	type presignIn struct {
		Env  string `path:"env"`
		ID   string `path:"id"`
		Body struct {
			Key            string `json:"key" minLength:"1"`
			Method         string `json:"method" enum:"GET,PUT" default:"GET"`
			ExpiresSeconds int    `json:"expiresSeconds,omitempty" minimum:"0" doc:"0: s3.gateway.presign.default_expiry; at most s3.gateway.presign.max_expiry."`
			Download       bool   `json:"download,omitempty" doc:"GET: make browsers save the file instead of showing it."`
		}
	}
	type presignOut struct {
		Body struct {
			URL       string    `json:"url"`
			ExpiresAt time.Time `json:"expiresAt"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "presign-bucket-object", Method: http.MethodPost, Path: "/v1/environments/{env}/buckets/{id}/presign", Tags: tags,
		Summary: "Presigned URL", Description: "A time-limited S3 URL for one object, signed with the bucket's current key (its ACCESS_KEY_ID variable). Anyone with the URL can use it until it expires."},
		func(ctx context.Context, in *presignIn) (*presignOut, error) {
			_, rec, _, err := s.liveBucket(ctx, authz.Edit, in.Env, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			k, err := s.currentKey(ctx, rec)
			if err != nil {
				return nil, s.fail(err)
			}
			exp := time.Duration(in.Body.ExpiresSeconds) * time.Second
			if exp <= 0 {
				exp = s3gw.SetPresignDefaultExpiry.Get(s.cfg, config.Instance)
			}
			if lim := s3gw.SetPresignMaxExpiry.Get(s.cfg, config.Instance); exp > lim {
				return nil, problem(http.StatusUnprocessableEntity, "expiry_too_long", "Expiry too long",
					fmt.Sprintf("Presigned URLs last at most %s (s3.gateway.presign.max_expiry).", lim))
			}
			q := map[string][]string{}
			if in.Body.Download {
				q["response-content-disposition"] = []string{fmt.Sprintf("attachment; filename=%q", in.Body.Key[strings.LastIndex(in.Body.Key, "/")+1:])}
			}
			now := time.Now().UTC()
			u, err := s3gw.Presign(s3gw.PresignInput{Key: *k, Endpoint: s.storage.svc.Endpoint(), Region: s.storage.svc.Region(), Bucket: rec.Name, Object: in.Body.Key,
				Method: in.Body.Method, Expires: exp, Now: now, Query: q})
			if err != nil {
				return nil, problem(http.StatusUnprocessableEntity, "invalid", "Can't presign", err.Error())
			}
			out := &presignOut{}
			out.Body.URL, out.Body.ExpiresAt = u, now.Add(exp)
			return out, nil
		})

	s.registerBucketKeys(tags)
	s.registerBucketAdmin(tags)
	s.registerBucketAccess(tags)
	s.mux.HandleFunc("GET /v1/environments/{env}/buckets/{id}/objects/content", s.getObjectContent)
	s.mux.HandleFunc("HEAD /v1/environments/{env}/buckets/{id}/objects/content", s.getObjectContent)
	s.mux.HandleFunc("PUT /v1/environments/{env}/buckets/{id}/objects/content", s.putObjectContent)
}

// currentKey is the key the bucket's ACCESS_KEY_ID variable names.
func (s *Server) currentKey(ctx context.Context, rec *buckets.Record) (*s3gw.Key, error) {
	id := currentKeyID(rec)
	if id == "" {
		return nil, problem(http.StatusConflict, "no_key", "Bucket has no key yet", "Its credentials are being created; try again in a moment.")
	}
	k, err := s.storage.svc.Key(ctx, id)
	if errors.Is(err, s3gw.ErrNoKey) {
		return nil, problem(http.StatusConflict, "key_revoked", "The bucket's key was revoked",
			fmt.Sprintf("ACCESS_KEY_ID (%s) no longer works. Rotate the keys (POST …/keys/rotate) and deploy, so services get a working key.", id))
	}
	return k, err
}

func currentKeyID(rec *buckets.Record) string {
	var r domain.Resource
	_ = json.Unmarshal(rec.Resource, &r)
	return r.Variables["ACCESS_KEY_ID"].Value
}

// ---- object content (raw handlers: streamed, no JSON) ----

func objectKey(r *http.Request) (string, error) {
	k := r.URL.Query().Get("key")
	if k == "" || len(k) > 1024 {
		return "", problem(http.StatusUnprocessableEntity, "invalid_key", "Bad object key", "Pass the object's key as ?key=… (1–1024 bytes).")
	}
	return k, nil
}

// parseRange reads one "bytes=a-b", "a-" or "-n" range.
func parseRange(h string, size uint64) (start, end uint64, ok bool, err error) {
	spec, found := strings.CutPrefix(h, "bytes=")
	if h == "" || !found || strings.Contains(spec, ",") {
		return 0, 0, false, nil // absent, or a form we answer with the whole object
	}
	a, b, _ := strings.Cut(spec, "-")
	if a == "" {
		n, perr := strconv.ParseUint(b, 10, 64)
		if perr != nil || n == 0 {
			return 0, 0, false, errors.New("bad range")
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true, nil
	}
	s0, perr := strconv.ParseUint(a, 10, 64)
	if perr != nil || s0 >= size {
		return 0, 0, false, errors.New("range starts past the end")
	}
	e := size - 1
	if b != "" {
		if e, perr = strconv.ParseUint(b, 10, 64); perr != nil || e < s0 {
			return 0, 0, false, errors.New("bad range")
		}
		e = min(e, size-1)
	}
	return s0, e, true, nil
}

func (s *Server) getObjectContent(w http.ResponseWriter, r *http.Request) {
	_, _, b, err := s.liveBucket(r.Context(), authz.Read, r.PathValue("env"), r.PathValue("id"))
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	key, err := objectKey(r)
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	s.serveObject(w, r, b, key)
}

// serveObject answers GET and HEAD with an object, or the range asked for.
func (s *Server) serveObject(w http.ResponseWriter, r *http.Request, b *s3gw.Bucket, key string) {
	ctx := r.Context()
	head, err := b.Storage.HeadObject(ctx, connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: b.Backend, Key: key}))
	if err != nil {
		writeErr(w, s.fail(storageErr(err)))
		return
	}
	info := head.Msg.Object
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	h.Set("ETag", `"`+info.Etag+`"`)
	h.Set("Last-Modified", time.UnixMilli(info.LastModifiedMs).UTC().Format(http.TimeFormat))
	h.Set("Content-Type", cmpStr(info.ContentType, "application/octet-stream"))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox") // user content never runs scripts on the dashboard's origin
	if r.URL.Query().Get("download") != "" {
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", key[strings.LastIndex(key, "/")+1:]))
	}
	start, end, ranged, rerr := parseRange(r.Header.Get("Range"), info.Size)
	if rerr != nil {
		h.Set("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
		writeProblem(w, http.StatusRequestedRangeNotSatisfiable, "bad_range", "Range not satisfiable", rerr.Error())
		return
	}
	status, length := http.StatusOK, info.Size
	if ranged {
		status, length = http.StatusPartialContent, end-start+1
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size))
	}
	h.Set("Content-Length", strconv.FormatUint(length, 10))
	if r.Method == http.MethodHead || info.Size == 0 {
		w.WriteHeader(status)
		return
	}
	stream, err := b.Storage.GetObject(ctx, connect.NewRequest(&storagev1.GetObjectRequest{Bucket: b.Backend, Key: key, HasRange: ranged, RangeStart: start, RangeEnd: end, IfMatch: info.Etag}))
	if err != nil {
		writeErr(w, s.fail(storageErr(err)))
		return
	}
	defer func() { _ = stream.Close() }()
	w.WriteHeader(status)
	var sent int64
	defer func() { s.storage.svc.Count(b.Name, 0, sent) }()
	for stream.Receive() {
		if c := stream.Msg().GetChunk(); len(c) > 0 {
			if _, err := w.Write(c); err != nil {
				return // the client went away
			}
			sent += int64(len(c))
		}
	}
	if err := stream.Err(); err != nil {
		s.log.Warn("object download cut short", "key", key, "err", err)
	}
}

func cmpStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *Server) putObjectContent(w http.ResponseWriter, r *http.Request) {
	_, rec, b, err := s.liveBucket(r.Context(), authz.Edit, r.PathValue("env"), r.PathValue("id"))
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	key, err := objectKey(r)
	if err != nil {
		writeErr(w, s.fail(err))
		return
	}
	s.storeObject(w, r, rec, b, key)
}

// storeObject writes the request's body to key and answers with the object.
func (s *Server) storeObject(w http.ResponseWriter, r *http.Request, rec *buckets.Record, b *s3gw.Bucket, key string) {
	ctx := r.Context()
	room := int64(s3gw.SetMaxObjectBytes.Get(s.cfg, config.Instance))
	tooLarge := func() {
		writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Object too large",
			fmt.Sprintf("Objects can be at most %d bytes (s3.gateway.max_object_bytes). Raise the limit, or split the object.", room))
	}
	if r.ContentLength > room {
		tooLarge()
		return
	}
	if b.MaxBytes > 0 && r.ContentLength != 0 {
		used, err := s.storage.svc.Usage(ctx, b)
		if err != nil {
			s.log.Warn("bucket usage lookup failed; allowing the upload", "bucket", b.Name, "err", err)
		}
		if left := b.MaxBytes - used; err == nil && left < max(r.ContentLength, room) {
			full := func() {
				writeProblem(w, http.StatusInsufficientStorage, "quota_exceeded", "Bucket is full",
					fmt.Sprintf("This upload does not fit in “%s”: its limit is %d bytes, and %d are used. Raise Max size in the bucket's Settings, ask an admin to raise the project's bucket storage quota, or delete objects first.",
						rec.Name, b.MaxBytes, used))
			}
			if left <= 0 || r.ContentLength > left {
				full()
				return
			}
			room, tooLarge = left, full
		}
	}
	body := http.MaxBytesReader(w, r.Body, room) // one that does not say its size in front is counted as it comes
	stream := b.Storage.PutObject(ctx)
	size := r.ContentLength
	if size < 0 {
		size = -1
	}
	if err := stream.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Header{Header: &storagev1.PutObjectHeader{Bucket: b.Backend, Key: key, Size: size,
		Headers: &storagev1.ObjectHeaders{ContentType: r.Header.Get("Content-Type")}}}}); err != nil && !errors.Is(err, io.EOF) {
		writeErr(w, s.fail(storageErr(err)))
		return
	}
	buf := make([]byte, s3gw.SetStreamChunkBytes.Get(s.cfg, config.Instance))
	for {
		n, rerr := s3gw.Fill(body, buf)
		if n > 0 {
			if err := stream.Send(&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: append([]byte(nil), buf[:n]...)}}); err != nil {
				break // the real error comes from CloseAndReceive
			}
		}
		if rerr == io.EOF {
			break
		}
		if dataapi.MaxBodyError(rerr) {
			tooLarge()
			return
		}
		if rerr != nil {
			writeProblem(w, http.StatusBadRequest, "upload_cut", "Upload interrupted", "The upload stopped before the end ("+rerr.Error()+"). Try again.")
			return // stream dropped without close: the component discards the partial object
		}
	}
	res, err := stream.CloseAndReceive()
	if err != nil {
		writeErr(w, s.fail(storageErr(err)))
		return
	}
	s.storage.svc.Forget(rec.Name)
	s.storage.svc.Count(rec.Name, int64(min(res.Msg.Object.GetSize(), 1<<62)), 0) //nolint:gosec // capped
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(objectView(res.Msg.Object))
}

func connectMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
