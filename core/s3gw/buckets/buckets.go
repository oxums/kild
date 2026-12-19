// Package buckets is Kild's side of the S3 gateway (docs/24-p2-storage.md
// "Kild buckets"): bucket records, per-bucket access keys, the s3gw.Resolver
// the gateway authenticates with, usage, and the deleted-bucket grace period.
//
// A bucket is a `bucket` resource in an environment document, bound to a
// storage component instance (`s/*`). Its record and keys live in the generic
// records store (kinds "s3.bucket", keyed by the S3 name, and "s3.key", keyed
// by the access key id), so every store engine supports them with no schema
// of their own. A reconcile pass, run whenever an environment gets a new
// revision, creates the backend bucket and the first key, and writes the
// credential variables (BUCKET, ENDPOINT, ACCESS_KEY_ID, sealed
// SECRET_ACCESS_KEY…) into the head document so services can reference them.
package buckets

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/quota"
	"github.com/lu2000luk/kild/core/s3gw"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/vars"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Record kinds in the records store.
const (
	KindBucket = "s3.bucket"
	KindKey    = "s3.key"
)

var (
	setInstance = config.NewString("s3.instance", "",
		config.Desc("Default bucket storage", "Storage component instance (s/local, s/s3, s/r2…) new buckets use when neither the bucket nor its environment binds one. Empty: the instance marked default for storage, or the only one."),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setEndpoint = config.NewString("s3.gateway.endpoint", "",
		config.Desc("S3 endpoint URL", "The URL services and SDKs use to reach the S3 gateway, written into each bucket's ENDPOINT variable. Empty: http://<host of server.public_url>:<port of s3.gateway.listen>. "+
			"Containers can't reach localhost: set this to an address they can (the host's LAN or bridge address, or a public URL behind the router)."))
	setGrace = config.NewDuration("s3.buckets.delete_grace", 7*24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000),
		config.Desc("Deleted bucket grace period", "A deleted bucket's data is kept this long and can be restored; after it, the data is erased for good. 0 erases at the next pass."))
	setUsageRefresh = config.NewDuration("s3.buckets.usage_refresh", 30*time.Second, config.UnitOf("ms"), config.Range(0, 24*3_600_000),
		config.Desc("Bucket usage cache", "How long a bucket's measured size is reused for quota checks and views before asking the storage component again."))
	setDefaultMax = config.NewInt("s3.buckets.default_max_bytes", 0, config.UnitOf("bytes"), config.Range(0, 1<<50),
		config.Desc("Default bucket max size", "Quota for buckets whose Max size is 0. 0: no limit."),
		config.In(config.ScopeWorkspace, config.ScopeProject, config.ScopeEnvironment))
	setReconcile = config.NewDuration("s3.buckets.reconcile_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Bucket reconcile interval", "How often deleted buckets past their grace period are erased and bucket records are checked against the documents (new revisions are handled at once)."))
	setTouch = config.NewDuration("s3.buckets.key_touch_interval", time.Minute, config.UnitOf("ms"), config.Range(1000, 24*3_600_000), config.IsAdvanced(),
		config.Desc("Key last-used precision", "A key's last-used time is written at most this often, so busy keys don't write to the database on every request."))
	setRateEvery = config.NewDuration("s3.buckets.rate_interval", time.Second, config.UnitOf("ms"), config.Range(100, 60_000), config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("Bucket traffic sample interval", "How often a bucket's data in and out through the gateway is turned into a rate for the canvas graphs."))
	setOpTimeout = config.NewDuration("s3.buckets.op_timeout", 30*time.Second, config.UnitOf("ms"), config.Range(1000, 3_600_000), config.IsAdvanced(),
		config.Desc("Bucket operation timeout", "Longest the reconcile pass waits for the storage component to create, measure or erase one bucket."))
)

// Record is a bucket's record ("s3.bucket", id = Name).
type Record struct {
	Name           string          `json:"name"`    // S3 name clients use, kept on rename
	Backend        string          `json:"backend"` // name passed to the storage component
	Instance       string          `json:"instance"`
	ProjectID      string          `json:"projectId"`
	EnvironmentID  string          `json:"environmentId"`
	ResourceID     string          `json:"resourceId"`
	MaxBytes       int64           `json:"maxBytes,omitempty"`
	PublicRead     bool            `json:"publicRead,omitempty"`
	PublicList     bool            `json:"publicList,omitempty"`
	PublicPrefixes []string        `json:"publicPrefixes,omitempty"`
	CORS           []s3gw.CORSRule `json:"cors,omitempty"`
	CreatedAt      time.Time       `json:"createdAt"`
	DeletedAt      *time.Time      `json:"deletedAt,omitempty"`
	Resource       json.RawMessage `json:"resource,omitempty"` // the last seen resource, so Restore can re-stage it
}

// KeyRecord is an access key ("s3.key", id = AccessKeyID). Revoked keys are deleted.
type KeyRecord struct {
	AccessKeyID string     `json:"accessKeyId"`
	Name        string     `json:"name"`
	Permission  string     `json:"permission"` // read | readwrite
	Secret      string     `json:"secret"`     // sealed with the project's data key
	Bucket      string     `json:"bucket"`     // S3 name
	ProjectID   string     `json:"projectId"`
	CreatedAt   time.Time  `json:"createdAt"`
	ExpiresAt   *time.Time `json:"expiresAt,omitempty"`
	LastUsedAt  *time.Time `json:"lastUsedAt,omitempty"`
}

// Options configure a Service.
type Options struct {
	Store  store.Store
	Config *config.Resolver
	Logger *slog.Logger
	// Conn reaches a storage component instance (component.Host.Conn).
	Conn func(id string) (component.Conn, error)
	// PublicURL is the server's public URL, for the default endpoint (SetPublicURL changes it).
	PublicURL string
	// Quota caps buckets by the project and workspace bucket_bytes quotas; nil: none.
	Quota *quota.Checker
	// OnCredentials, when set, is told after new buckets' credential
	// variables were written to the head revision (bucket resource ids), so
	// services deployed before they existed redeploy with them (D79).
	OnCredentials func(ctx context.Context, e *domain.Environment, buckets []string)
}

// Service implements s3gw.Resolver and the bucket operations the API uses.
type Service struct {
	o    Options
	st   store.Store
	cfg  *config.Resolver
	log  *slog.Logger
	kick chan string

	mu       sync.Mutex
	clients  map[string]storagev1connect.StorageServiceClient
	usage    map[string]usageEntry
	touched  map[string]time.Time
	projects map[string]string // project → workspace
	public   string
	envMu    map[string]*sync.Mutex // one reconcile per environment at a time
	traffic  map[string]*traffic    // bytes through the gateway since the last rate tick, by S3 name
	listed   map[string]listedEntry // environment → records, for the live metrics tick
	warned   map[string]string      // resource → the create error last logged, so polling doesn't repeat it
}

type listedEntry struct {
	at   time.Time
	recs []*Record
}

// traffic counts a bucket's gateway bytes and holds its latest rates.
type traffic struct {
	in, out       int64   // since the last tick
	inBps, outBps float64 // the last tick's rates
	at            time.Time
}

type usageEntry struct {
	at  time.Time
	res *storagev1.BucketUsageResponse
}

// New makes a Service. Call Run to start reconciling.
func New(o Options) *Service {
	s := &Service{o: o, st: o.Store, cfg: o.Config, log: o.Logger, kick: make(chan string, 64),
		clients: map[string]storagev1connect.StorageServiceClient{}, usage: map[string]usageEntry{}, touched: map[string]time.Time{}, projects: map[string]string{}, public: o.PublicURL, traffic: map[string]*traffic{}, listed: map[string]listedEntry{}, envMu: map[string]*sync.Mutex{}, warned: map[string]string{}}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.st.AfterCommit(func(c store.Commit) {
		for _, ev := range c.Events {
			if ev.Kind == "revision.created" {
				select {
				case s.kick <- ev.SubjectID:
				default: // the periodic pass catches up
				}
			}
		}
	})
	return s
}

func chain(projectID, envID string) config.Chain {
	return config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: projectID}, {Scope: config.ScopeEnvironment, ID: envID}}
}

// Run reconciles environments after new revisions and on an interval, and
// turns gateway byte counts into rates, until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTimer(0)
	defer t.Stop()
	rate := time.NewTicker(setRateEvery.Get(s.cfg, config.Instance))
	defer rate.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-rate.C:
			s.tickRates(now)
		case env := <-s.kick:
			if e, err := s.st.GetEnvironment(ctx, env); err == nil {
				if _, err := s.Reconcile(ctx, e); err != nil {
					s.log.Warn("bucket reconcile", "environment", env, "err", err)
				}
			}
		case <-t.C:
			s.sweep(ctx)
			t.Reset(setReconcile.Get(s.cfg, config.Instance))
		}
	}
}

// sweep reconciles every environment that has bucket records, which also erases expired deleted buckets.
func (s *Service) sweep(ctx context.Context) {
	recs, err := s.records(ctx, store.RecordFilter{Kind: KindBucket})
	if err != nil {
		s.log.Warn("bucket sweep", "err", err)
		return
	}
	seen := map[string]bool{}
	for _, r := range recs {
		if seen[r.EnvironmentID] {
			continue
		}
		seen[r.EnvironmentID] = true
		e, err := s.st.GetEnvironment(ctx, r.EnvironmentID)
		if errors.Is(err, store.ErrNotFound) { // the environment is gone: its buckets are deleted too
			e = &domain.Environment{ID: r.EnvironmentID, ProjectID: r.ProjectID}
		} else if err != nil {
			continue
		}
		if _, err := s.Reconcile(ctx, e); err != nil {
			s.log.Warn("bucket reconcile", "environment", e.ID, "err", err)
		}
	}
}

// ---- records ----

func (s *Service) records(ctx context.Context, f store.RecordFilter) ([]*Record, error) {
	var out []*Record
	p := store.Page{Limit: 1000}
	for {
		l, err := s.st.ListRecords(ctx, f, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var b Record
			if json.Unmarshal(r.Data, &b) == nil {
				out = append(out, &b)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

func putBucket(ctx context.Context, ops store.Ops, b *Record) error {
	data, _ := json.Marshal(b)
	return ops.PutRecord(ctx, &store.Record{Kind: KindBucket, ID: b.Name, Scope: "environment", ScopeID: b.EnvironmentID, Data: data})
}

// Get returns one bucket record by its S3 name.
func (s *Service) Get(ctx context.Context, name string) (*Record, error) {
	r, err := s.st.GetRecord(ctx, KindBucket, name)
	if err != nil {
		return nil, err
	}
	var b Record
	if err := json.Unmarshal(r.Data, &b); err != nil {
		return nil, fmt.Errorf("bucket record %s is damaged: %w", name, err)
	}
	return &b, nil
}

// ByResource returns the record of a bucket resource (deleted ones too), or ErrNotFound.
func (s *Service) ByResource(ctx context.Context, envID, resID string) (*Record, error) {
	recs, err := s.records(ctx, store.RecordFilter{Kind: KindBucket, Scope: "environment", ScopeIDs: []string{envID}})
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.ResourceID == resID {
			return r, nil
		}
	}
	return nil, fmt.Errorf("%w: bucket %s has no storage yet (deploy the environment's changes first)", store.ErrNotFound, resID)
}

// List returns an environment's bucket records, deleted ones (in their grace period) included.
func (s *Service) List(ctx context.Context, envID string) ([]*Record, error) {
	return s.records(ctx, store.RecordFilter{Kind: KindBucket, Scope: "environment", ScopeIDs: []string{envID}})
}

// Cached is List, reused for s3.buckets.usage_refresh (the live metrics tick reads it every second).
func (s *Service) Cached(ctx context.Context, envID string) ([]*Record, error) {
	s.mu.Lock()
	e, ok := s.listed[envID]
	s.mu.Unlock()
	if ok && time.Since(e.at) < setUsageRefresh.Get(s.cfg, config.Instance) {
		return e.recs, nil
	}
	recs, err := s.List(ctx, envID)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.listed[envID] = listedEntry{at: time.Now(), recs: recs}
	s.mu.Unlock()
	return recs, nil
}

// GraceEnd is when a deleted bucket's data is erased.
func (s *Service) GraceEnd(b *Record) time.Time {
	if b.DeletedAt == nil {
		return time.Time{}
	}
	return b.DeletedAt.Add(setGrace.Get(s.cfg, chain(b.ProjectID, b.EnvironmentID)))
}

// ---- storage clients ----

// Client returns the storage client of an instance.
func (s *Service) Client(id string) (storagev1connect.StorageServiceClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.clients[id]; ok {
		return c, nil
	}
	conn, err := s.o.Conn(id)
	if err != nil {
		return nil, fmt.Errorf("storage instance %s is not running (%w): start it in Settings → Components", id, err)
	}
	c := storagev1connect.NewStorageServiceClient(conn.HTTPClient, conn.BaseURL)
	s.clients[id] = c
	return c, nil
}

// instanceFor picks the storage instance of a bucket resource: resource,
// environment, s3.instance, the default storage instance, the only one.
func (s *Service) instanceFor(ctx context.Context, e *domain.Environment, doc *domain.Document, r *domain.Resource) (string, error) {
	if id := r.Bindings["storage"]; id != "" {
		return id, nil
	}
	if id := doc.Bindings["storage"]; id != "" {
		return id, nil
	}
	if id := setInstance.Get(s.cfg, chain(e.ProjectID, e.ID)); id != "" {
		return id, nil
	}
	list, err := s.st.ListComponentInstances(ctx, "s")
	if err != nil {
		return "", err
	}
	var enabled []string
	for _, ci := range list {
		if ci.IsDefault && ci.Enabled {
			return ci.ID, nil
		}
		if ci.Enabled {
			enabled = append(enabled, ci.ID)
		}
	}
	if len(enabled) == 1 {
		return enabled[0], nil
	}
	if len(enabled) == 0 {
		return "", errors.New("no bucket storage component is set up, so buckets have nowhere to keep data. " +
			"Add one in Settings → Components (s/local keeps buckets on this disk; s/s3 and s/r2 use a provider), or add s/local with: kild components add-missing")
	}
	return "", fmt.Errorf("%d storage components are enabled and none is the default: mark one as default in Settings → Components, set s3.instance, or bind one on the bucket", len(enabled))
}

// ---- reconcile ----

func (s *Service) lockEnv(id string) func() {
	s.mu.Lock()
	m := s.envMu[id]
	if m == nil {
		m = &sync.Mutex{}
		s.envMu[id] = m
	}
	s.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// Reconcile brings an environment's bucket records in line with its head
// document and returns them: new buckets get backend storage and a first key
// (written into the document's variables), removed buckets start their
// grace period, and buckets past it are erased. Per-bucket failures are
// logged and retried on the next pass; the error is for the environment as a whole.
func (s *Service) Reconcile(ctx context.Context, e *domain.Environment) ([]*Record, error) {
	defer s.lockEnv(e.ID)()
	defer func() { s.mu.Lock(); delete(s.listed, e.ID); s.mu.Unlock() }()
	recs, err := s.List(ctx, e.ID)
	if err != nil {
		return nil, err
	}
	doc := domain.NewDocument()
	var head int64
	if rev, err := s.st.GetRevision(ctx, e.ID, 0); err == nil {
		doc, head = rev.Document, rev.Number
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	byRes := map[string]*Record{}
	for _, r := range recs {
		byRes[r.ResourceID] = r
	}
	now := time.Now().UTC()
	var needVars []*Record
	var firstErr error
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindBucket {
			continue
		}
		rec := byRes[id]
		raw, _ := json.Marshal(r)
		if rec == nil {
			rec, err = s.create(ctx, e, doc, id, r)
			if err != nil {
				if s.newWarning(id, err.Error()) { // every API read reconciles: log a failure once, not per poll
					s.log.Warn("creating bucket storage", "environment", e.ID, "bucket", r.Name, "err", err)
				}
				firstErr = cmpErr(firstErr, fmt.Errorf("bucket “%s”: %w", r.Name, err))
				continue
			}
			s.newWarning(id, "")
			recs = append(recs, rec)
		}
		bc := bucketConfig(r)
		if rec.DeletedAt != nil || rec.MaxBytes != bc.maxBytes() || rec.PublicRead != bc.PublicRead || string(rec.Resource) != string(raw) {
			rec.DeletedAt, rec.MaxBytes, rec.PublicRead, rec.Resource = nil, bc.maxBytes(), bc.PublicRead, raw
			rec.PublicList, rec.PublicPrefixes, rec.CORS = bc.PublicList, bc.PublicPrefixes, bc.CORS
			if err := putBucket(ctx, s.st, rec); err != nil {
				return nil, err
			}
		}
		if r.Variables["ACCESS_KEY_ID"].Value == "" {
			needVars = append(needVars, rec)
		}
	}
	for _, rec := range recs {
		if r := doc.Resources[rec.ResourceID]; r != nil && r.Kind == domain.KindBucket {
			continue
		}
		if rec.DeletedAt == nil {
			rec.DeletedAt = &now
			if err := putBucket(ctx, s.st, rec); err != nil {
				return nil, err
			}
			s.log.Info("bucket deleted; data kept for the grace period", "bucket", rec.Name, "until", s.GraceEnd(rec))
		}
		if !now.Before(s.GraceEnd(rec)) {
			if err := s.erase(ctx, rec); err != nil {
				s.log.Warn("erasing deleted bucket", "bucket", rec.Name, "err", err)
			}
		}
	}
	if len(needVars) > 0 && head > 0 {
		if err := s.writeCredentials(ctx, e, head, needVars); err != nil && !errors.Is(err, store.ErrConflict) {
			firstErr = cmpErr(firstErr, err)
		} else if err == nil && s.o.OnCredentials != nil {
			ids := make([]string, len(needVars))
			for i, b := range needVars {
				ids[i] = b.ResourceID
			}
			s.o.OnCredentials(ctx, e, ids)
		}
	}
	live := recs[:0]
	for _, r := range recs {
		if r.DeletedAt == nil || now.Before(s.GraceEnd(r)) {
			live = append(live, r)
		}
	}
	return live, firstErr
}

// newWarning records msg as resource id's current create error and reports
// whether it differs from the last one ("" clears it after a success).
func (s *Service) newWarning(id, msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warned[id] == msg {
		return false
	}
	if msg == "" {
		delete(s.warned, id)
	} else {
		s.warned[id] = msg
	}
	return true
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// BucketConfig is what the gateway reads from a bucket resource's config.
type BucketConfig struct {
	MaxBytes       float64         `json:"maxBytes"`
	PublicRead     bool            `json:"publicRead"`
	PublicList     bool            `json:"publicList"`
	PublicPrefixes []string        `json:"publicPrefixes"`
	CORS           []s3gw.CORSRule `json:"cors"`
}

func (c BucketConfig) maxBytes() int64 { return int64(max(c.MaxBytes, 0)) }

// bucketConfig reads a bucket resource's config.
func bucketConfig(r *domain.Resource) BucketConfig {
	var sp struct {
		Config BucketConfig `json:"config"`
	}
	_ = json.Unmarshal(r.Spec, &sp)
	return sp.Config
}

func (s *Service) create(ctx context.Context, e *domain.Environment, doc *domain.Document, resID string, r *domain.Resource) (*Record, error) {
	inst, err := s.instanceFor(ctx, e, doc, r)
	if err != nil {
		return nil, err
	}
	c, err := s.Client(inst)
	if err != nil {
		return nil, err
	}
	name, err := s.freeName(ctx, r.Name)
	if err != nil {
		return nil, err
	}
	rec := &Record{Name: name, Backend: strings.ReplaceAll(domain.NewID("kild"), "_", "-"), Instance: inst,
		ProjectID: e.ProjectID, EnvironmentID: e.ID, ResourceID: resID, CreatedAt: time.Now().UTC()}
	cctx, cancel := context.WithTimeout(ctx, setOpTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	if _, err := c.CreateBucket(cctx, connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: rec.Backend,
		Labels: map[string]string{"kild/project": e.ProjectID, "kild/environment": e.ID, "kild/resource": resID}}})); err != nil {
		return nil, fmt.Errorf("the storage component %s could not create the bucket: %s", inst, connectMsg(err))
	}
	if err := putBucket(ctx, s.st, rec); err != nil {
		return nil, err
	}
	s.log.Info("created bucket", "bucket", name, "backend", rec.Backend, "instance", inst)
	return rec, nil
}

// freeName is "<slug>-<6 random a-z0-9>", unique among bucket records.
func (s *Service) freeName(ctx context.Context, display string) (string, error) {
	slug := Slug(display)
	for range 8 {
		name := slug + "-" + randString(6, "abcdefghijklmnopqrstuvwxyz0123456789")
		if _, err := s.st.GetRecord(ctx, KindBucket, name); errors.Is(err, store.ErrNotFound) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
	return "", errors.New("could not find a free bucket name after 8 tries")
}

// Slug makes a DNS-safe S3 name part: a-z, 0-9 and '-', 3–50 characters.
func Slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z' || r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	out := strings.TrimRight(b.String(), "-")
	if len(out) > 50 {
		out = strings.TrimRight(out[:50], "-")
	}
	if len(out) < 3 {
		out = "bucket"
	}
	return out
}

func randString(n int, alphabet string) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// erase deletes a bucket's data and records for good.
func (s *Service) erase(ctx context.Context, rec *Record) error {
	c, err := s.Client(rec.Instance)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, setOpTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	if _, err := c.DeleteBucket(cctx, connect.NewRequest(&storagev1.DeleteBucketRequest{Bucket: rec.Backend, Force: true})); err != nil && connect.CodeOf(err) != connect.CodeNotFound {
		return fmt.Errorf("the storage component %s could not delete the bucket: %s", rec.Instance, connectMsg(err))
	}
	keys, err := s.Keys(ctx, rec.Name)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if err := s.st.DeleteRecord(ctx, KindKey, k.AccessKeyID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if err := s.st.DeleteRecord(ctx, KindBucket, rec.Name); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.mu.Lock()
	delete(s.usage, rec.Name)
	s.mu.Unlock()
	s.log.Info("erased deleted bucket", "bucket", rec.Name)
	return nil
}

// Erase erases a deleted bucket now, without waiting for the grace period.
func (s *Service) Erase(ctx context.Context, rec *Record) error {
	if rec.DeletedAt == nil {
		return fmt.Errorf("%w: bucket %s is not deleted; delete the bucket resource and deploy first", store.ErrInvalid, rec.Name)
	}
	return s.erase(ctx, rec)
}

// ---- keys ----

// Keys lists a bucket's keys, oldest first.
func (s *Service) Keys(ctx context.Context, bucket string) ([]*KeyRecord, error) {
	var out []*KeyRecord
	p := store.Page{Limit: 1000}
	for {
		l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: KindKey, Scope: "bucket", ScopeIDs: []string{bucket}}, p)
		if err != nil {
			return nil, err
		}
		for _, r := range l.Items {
			var k KeyRecord
			if json.Unmarshal(r.Data, &k) == nil {
				out = append(out, &k)
			}
		}
		if l.Next == "" {
			return out, nil
		}
		p.After = l.Next
	}
}

// NewKey makes a key for a bucket and returns it with its plaintext secret.
// With ops set (a transaction), it is written there.
func (s *Service) NewKey(ctx context.Context, ops store.Ops, b *Record, name, perm string, expires *time.Time) (*KeyRecord, string, error) {
	if ops == nil {
		ops = s.st
	}
	if perm != "read" && perm != "readwrite" {
		return nil, "", fmt.Errorf("%w: permission must be read or readwrite", store.ErrInvalid)
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "Key " + time.Now().UTC().Format("2006-01-02 15:04")
	}
	const b32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	id := "KILD" + randString(16, b32)
	secret := randString(40, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789")
	sealed, err := s.st.Sealer().Seal(ctx, ops, secrets.Project(b.ProjectID), keyAD(id), []byte(secret))
	if err != nil {
		return nil, "", err
	}
	k := &KeyRecord{AccessKeyID: id, Name: name, Permission: perm, Secret: sealed, Bucket: b.Name, ProjectID: b.ProjectID, CreatedAt: time.Now().UTC(), ExpiresAt: expires}
	data, _ := json.Marshal(k)
	if err := ops.PutRecord(ctx, &store.Record{Kind: KindKey, ID: id, Scope: "bucket", ScopeID: b.Name, Data: data}); err != nil {
		return nil, "", err
	}
	return k, secret, nil
}

func keyAD(id string) string { return "kild.s3key/" + id }

// RevokeKey deletes a key of a bucket. It stops working at once.
func (s *Service) RevokeKey(ctx context.Context, b *Record, id string) error {
	k, err := s.key(ctx, id)
	if err != nil || k.Bucket != b.Name {
		return fmt.Errorf("%w: bucket %s has no key %s", store.ErrNotFound, b.Name, id)
	}
	return s.st.DeleteRecord(ctx, KindKey, id)
}

func (s *Service) key(ctx context.Context, id string) (*KeyRecord, error) {
	r, err := s.st.GetRecord(ctx, KindKey, id)
	if err != nil {
		return nil, err
	}
	var k KeyRecord
	if err := json.Unmarshal(r.Data, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// Variables are what a bucket resource exports for services to reference.
func (s *Service) Variables(b *Record, accessKeyID, sealedSecret string) map[string]domain.Variable {
	ep, region := s.Endpoint(), s.Region()
	return map[string]domain.Variable{
		"BUCKET": {Value: b.Name}, "S3_BUCKET": {Value: b.Name},
		"ENDPOINT": {Value: ep}, "AWS_ENDPOINT_URL_S3": {Value: ep},
		"REGION": {Value: region}, "AWS_REGION": {Value: region},
		"ACCESS_KEY_ID": {Value: accessKeyID}, "AWS_ACCESS_KEY_ID": {Value: accessKeyID},
		"SECRET_ACCESS_KEY": {Value: sealedSecret, Sealed: true}, "AWS_SECRET_ACCESS_KEY": {Value: sealedSecret, Sealed: true},
	}
}

// SealVariables seals a key's secret as the document's two secret variables of resID.
func (s *Service) SealVariables(ctx context.Context, ks secrets.KeyStore, b *Record, accessKeyID, secret string) (map[string]domain.Variable, error) {
	out := s.Variables(b, accessKeyID, "")
	for _, name := range []string{"SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY"} {
		v, err := vars.Seal(ctx, s.st.Sealer(), ks, b.ProjectID, b.EnvironmentID, b.ResourceID, name, secret)
		if err != nil {
			return nil, err
		}
		out[name] = domain.Variable{Value: v, Sealed: true}
	}
	return out, nil
}

// writeCredentials makes the first key of each bucket and appends a revision
// carrying their variables. ErrConflict: the head moved; the next pass retries.
func (s *Service) writeCredentials(ctx context.Context, e *domain.Environment, head int64, recs []*Record) error {
	return s.st.Tx(ctx, func(tx store.Tx) error {
		rev, err := tx.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		if rev.Number != head {
			return store.ErrConflict
		}
		doc := rev.Document
		var names []string
		for _, b := range recs {
			r := doc.Resources[b.ResourceID]
			if r == nil {
				continue
			}
			k, secret, err := s.NewKey(ctx, tx, b, "Default key", "readwrite", nil)
			if err != nil {
				return err
			}
			v, err := s.SealVariables(ctx, tx, b, k.AccessKeyID, secret)
			if err != nil {
				return err
			}
			nr := *r
			nr.Variables = maps.Clone(r.Variables)
			if nr.Variables == nil {
				nr.Variables = map[string]domain.Variable{}
			}
			maps.Copy(nr.Variables, v)
			doc.Resources[b.ResourceID] = &nr
			names = append(names, r.Name)
		}
		if len(names) == 0 {
			return nil
		}
		_, err = tx.AppendRevision(ctx, e.ID, head, doc, "Bucket credentials for "+strings.Join(names, ", "))
		return err
	})
}

// ---- s3gw.Resolver ----

var _ s3gw.Resolver = (*Service)(nil)

// Key resolves an access key for the gateway.
func (s *Service) Key(ctx context.Context, id string) (*s3gw.Key, error) {
	k, err := s.key(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, s3gw.ErrNoKey
	}
	if err != nil {
		return nil, err
	}
	if k.ExpiresAt != nil && time.Now().After(*k.ExpiresAt) {
		return nil, s3gw.ErrNoKey
	}
	secret, err := s.st.Sealer().Open(ctx, s.st, keyAD(k.AccessKeyID), k.Secret)
	if err != nil {
		return nil, fmt.Errorf("key %s cannot be decrypted (%w): the master key changed? Create a new key for the bucket", id, err)
	}
	out := &s3gw.Key{AccessKeyID: k.AccessKeyID, Secret: string(secret), Bucket: k.Bucket, Permission: s3gw.PermRead}
	if k.Permission == "readwrite" {
		out.Permission = s3gw.PermReadWrite
	}
	if k.ExpiresAt != nil {
		out.ExpiresAt = *k.ExpiresAt
	}
	return out, nil
}

// Bucket resolves a bucket by its S3 name for the gateway. Deleted buckets are not served.
func (s *Service) Bucket(ctx context.Context, name string) (*s3gw.Bucket, error) {
	b, err := s.Get(ctx, name)
	if errors.Is(err, store.ErrNotFound) {
		return nil, s3gw.ErrNoBucket
	}
	if err != nil {
		return nil, err
	}
	if b.DeletedAt != nil {
		return nil, s3gw.ErrNoBucket
	}
	return s.GatewayBucket(b)
}

// GatewayBucket is a record as the gateway sees it.
func (s *Service) GatewayBucket(b *Record) (*s3gw.Bucket, error) {
	c, err := s.Client(b.Instance)
	if err != nil {
		return nil, err
	}
	maxBytes := b.MaxBytes
	if maxBytes == 0 {
		maxBytes = int64(setDefaultMax.Get(s.cfg, chain(b.ProjectID, b.EnvironmentID)))
	}
	if capBytes, ok := s.quotaCap(b); ok && (maxBytes == 0 || capBytes < maxBytes) {
		maxBytes = max(capBytes, 1) // 0 would mean "no limit"
	}
	return &s3gw.Bucket{Name: b.Name, Backend: b.Backend, Storage: c, MaxBytes: maxBytes, PublicRead: b.PublicRead,
		PublicList: b.PublicList, PublicPrefixes: b.PublicPrefixes, CORS: b.CORS, CreatedAt: b.CreatedAt}, nil
}

// quotaCap turns the project and workspace bucket-storage quotas (core/quota,
// dimension bucket_bytes) into a size limit for one bucket: what is left at
// the tighter level plus what the bucket already holds. Cached for
// s3.buckets.usage_refresh; no queries at all when no quota is set.
func (s *Service) quotaCap(b *Record) (int64, bool) {
	if s.o.Quota == nil {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), setOpTimeout.Get(s.cfg, config.Instance))
	defer cancel()
	ws := s.workspaceOf(ctx, b.ProjectID)
	wsLimit, prjLimit := s.o.Quota.Limit(quota.Scope{WorkspaceID: ws, ProjectID: b.ProjectID}, quota.BucketBytes)
	if wsLimit <= 0 && prjLimit <= 0 {
		return 0, false
	}
	recs, err := s.records(ctx, store.RecordFilter{Kind: KindBucket})
	if err != nil {
		return 0, false
	}
	var own, prjUsed, wsUsed float64
	for _, r := range recs {
		if r.DeletedAt != nil {
			continue
		}
		inPrj, inWs := r.ProjectID == b.ProjectID, ws != "" && s.workspaceOf(ctx, r.ProjectID) == ws
		if !inPrj && !inWs {
			continue
		}
		u, err := s.UsageOf(ctx, r, false)
		if err != nil {
			continue
		}
		n := float64(u.Bytes + u.UploadBytes)
		if r.Name == b.Name {
			own = n
		}
		if inPrj {
			prjUsed += n
		}
		if inWs {
			wsUsed += n
		}
	}
	capBytes := math.MaxFloat64
	if prjLimit > 0 {
		capBytes = prjLimit - prjUsed + own
	}
	if wsLimit > 0 {
		capBytes = min(capBytes, wsLimit-wsUsed+own)
	}
	return int64(max(capBytes, 0)), true
}

func (s *Service) workspaceOf(ctx context.Context, projectID string) string {
	s.mu.Lock()
	ws, ok := s.projects[projectID]
	s.mu.Unlock()
	if ok {
		return ws
	}
	p, err := s.st.GetProject(ctx, projectID)
	if err != nil {
		return ""
	}
	s.mu.Lock()
	s.projects[projectID] = p.WorkspaceID
	s.mu.Unlock()
	return p.WorkspaceID
}

// Usage is a bucket's stored bytes, cached for s3.buckets.usage_refresh.
func (s *Service) Usage(ctx context.Context, b *s3gw.Bucket) (int64, error) {
	u, err := s.measure(ctx, b.Name, b.Backend, b.Storage, false)
	if err != nil {
		return 0, err
	}
	return int64(min(u.Bytes+u.UploadBytes, 1<<62)), nil //nolint:gosec // capped
}

// UsageOf measures a bucket record (cached unless fresh).
func (s *Service) UsageOf(ctx context.Context, b *Record, fresh bool) (*storagev1.BucketUsageResponse, error) {
	c, err := s.Client(b.Instance)
	if err != nil {
		return nil, err
	}
	return s.measure(ctx, b.Name, b.Backend, c, fresh)
}

func (s *Service) measure(ctx context.Context, name, backend string, c storagev1connect.StorageServiceClient, fresh bool) (*storagev1.BucketUsageResponse, error) {
	s.mu.Lock()
	e, ok := s.usage[name]
	s.mu.Unlock()
	if ok && !fresh && time.Since(e.at) < setUsageRefresh.Get(s.cfg, config.Instance) {
		return e.res, nil
	}
	res, err := c.BucketUsage(ctx, connect.NewRequest(&storagev1.BucketUsageRequest{Bucket: backend}))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.usage[name] = usageEntry{at: time.Now(), res: res.Msg}
	s.mu.Unlock()
	return res.Msg, nil
}

// Forget drops a bucket's cached usage (after the API changed its contents).
func (s *Service) Forget(name string) {
	s.mu.Lock()
	delete(s.usage, name)
	s.mu.Unlock()
}

// tickRates turns the bytes counted since the last tick into rates.
func (s *Service) tickRates(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, t := range s.traffic {
		if secs := now.Sub(t.at).Seconds(); secs > 0 && !t.at.IsZero() {
			t.inBps, t.outBps = float64(t.in)/secs, float64(t.out)/secs
		}
		if t.in == 0 && t.out == 0 && t.inBps == 0 && t.outBps == 0 && !t.at.IsZero() {
			delete(s.traffic, name) // idle: reads as zero
			continue
		}
		t.in, t.out, t.at = 0, 0, now
	}
}

// Rates are a bucket's latest data in and out through the gateway, in bytes per second.
func (s *Service) Rates(name string) (inBps, outBps float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.traffic[name]; t != nil {
		return t.inBps, t.outBps
	}
	return 0, 0
}

// Count adds bytes moved for a bucket outside the gateway (the dashboard's uploads and downloads).
func (s *Service) Count(name string, in, out int64) {
	if in == 0 && out == 0 {
		return
	}
	s.mu.Lock()
	t := s.traffic[name]
	if t == nil {
		t = &traffic{at: time.Now()}
		s.traffic[name] = t
	}
	t.in += in
	t.out += out
	s.mu.Unlock()
}

// Used counts traffic and records a key's last use, at most once per s3.buckets.key_touch_interval.
func (s *Service) Used(_ context.Context, k *s3gw.Key, b *s3gw.Bucket, _ string, in, out int64) {
	if b != nil {
		s.Count(b.Name, in, out)
		if in > 0 {
			s.Forget(b.Name)
		}
	}
	if k == nil {
		return
	}
	now := time.Now()
	s.mu.Lock()
	last := s.touched[k.AccessKeyID]
	due := now.Sub(last) >= setTouch.Get(s.cfg, config.Instance)
	if due {
		s.touched[k.AccessKeyID] = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		kr, err := s.key(ctx, k.AccessKeyID)
		if err != nil {
			return
		}
		t := now.UTC()
		kr.LastUsedAt = &t
		data, _ := json.Marshal(kr)
		_ = s.st.PutRecord(ctx, &store.Record{Kind: KindKey, ID: kr.AccessKeyID, Scope: "bucket", ScopeID: kr.Bucket, Data: data}) // best effort
	}()
}

// ---- endpoint ----

// Region is the gateway's region.
func (s *Service) Region() string { return s3gw.SetRegion.Get(s.cfg, config.Instance) }

// Endpoint is the URL services use for the gateway.
func (s *Service) Endpoint() string {
	if ep := setEndpoint.Get(s.cfg, config.Instance); ep != "" {
		return strings.TrimSuffix(ep, "/")
	}
	s.mu.Lock()
	public := s.public
	s.mu.Unlock()
	return DefaultEndpoint(public, s3gw.SetListen.Get(s.cfg, config.Instance))
}

// SetPublicURL sets the server's public URL once the main listener is up.
func (s *Service) SetPublicURL(u string) {
	s.mu.Lock()
	s.public = u
	s.mu.Unlock()
}

// DefaultEndpoint is http://<host of publicURL>:<port of listen>.
func DefaultEndpoint(publicURL, listen string) string {
	host := "localhost"
	if _, rest, ok := strings.Cut(publicURL, "://"); ok {
		rest, _, _ = strings.Cut(rest, "/")
		if i := strings.LastIndex(rest, ":"); i > 0 && !strings.HasSuffix(rest, "]") {
			rest = rest[:i]
		}
		if rest != "" {
			host = rest
		}
	}
	port := listen
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		port = listen[i+1:]
	}
	return "http://" + host + ":" + port
}

func connectMsg(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}
