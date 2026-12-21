package inspector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
)

// KindURL is the record kind of a capture URL (system database: config only,
// the requests themselves live in the project's inspector file).
const KindURL = "inspector.url"

// PathPrefix is where capture URLs live on Kild's own address.
const PathPrefix = "/v1/capture/"

// CaptureForwardTarget is one capture URL target: a service of the environment or any URL.
type CaptureForwardTarget struct {
	Service string `json:"service,omitempty" doc:"A service of this environment (its id), reached on its private address."`
	Path    string `json:"path,omitempty" doc:"With service: the path to post to; empty: the path the request came on (after the capture URL)."`
	URL     string `json:"url,omitempty" doc:"Any http(s) address, reached through the outbound guard (no private addresses unless an admin allows them)."`
}

// CaptureURL is a capture URL's record.
type CaptureURL struct {
	ID        string                 `json:"id"`
	Env       string                 `json:"env"`
	Project   string                 `json:"project"`
	Name      string                 `json:"name"`
	TokenHash string                 `json:"tokenHash"`
	Token     string                 `json:"token"` // sealed with the project's key, so the address can be shown again
	Targets   []CaptureForwardTarget `json:"targets"`
	Status    int                    `json:"status,omitempty"` // the answer's status; 0: 200
	KeepCount int                    `json:"keepCount,omitempty"`
	KeepAge   int64                  `json:"keepAge,omitempty"`
	CreatedBy string                 `json:"createdBy,omitempty"`
	CreatedAt time.Time              `json:"createdAt"`
	RotatedAt time.Time              `json:"rotatedAt,omitzero"`
}

type urlEntry struct {
	id, env, project string
	u                *CaptureURL // targets, retention and answer, so a capture reads nothing from the system database
}

// ErrURLNotFound: no capture URL with this id in the environment.
var ErrURLNotFound = errors.New("capture URL not found")

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// newToken is 256 random bits, lowercase base32 (52 characters).
func newToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b[:]))
}

func tokenAD(id string) string { return KindURL + ":" + id }

// LoadURLs reads every capture URL into memory (a capture never queries the system database).
// A URL saved or deleted while it reads makes it read again, so the older list never replaces it.
func (s *Service) LoadURLs(ctx context.Context) error {
	for {
		s.umu.RLock()
		v := s.uver
		s.umu.RUnlock()
		m, err := s.readURLs(ctx)
		if err != nil {
			return err
		}
		s.umu.Lock()
		if s.uver == v {
			s.urls = m
			s.umu.Unlock()
			return nil
		}
		s.umu.Unlock()
	}
}

func (s *Service) readURLs(ctx context.Context) (map[string]urlEntry, error) {
	m := map[string]urlEntry{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: KindURL}, page)
		if err != nil {
			return nil, err
		}
		for _, rec := range list.Items {
			var u CaptureURL
			if json.Unmarshal(rec.Data, &u) == nil && u.TokenHash != "" {
				m[u.TokenHash] = urlEntry{id: u.ID, env: u.Env, project: u.Project, u: &u}
			}
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	return m, nil
}

func (s *Service) setURL(hash string, e *urlEntry) {
	s.umu.Lock()
	defer s.umu.Unlock()
	s.uver++
	if e == nil {
		delete(s.urls, hash)
	} else {
		s.urls[hash] = *e
	}
}

// ListURLs lists an environment's capture URLs, oldest first.
func (s *Service) ListURLs(ctx context.Context, env string) ([]CaptureURL, error) {
	out := []CaptureURL{}
	for page := (store.Page{Limit: 500}); ; {
		list, err := s.o.Store.ListRecords(ctx, store.RecordFilter{Kind: KindURL, Scope: "environment", ScopeIDs: []string{env}}, page)
		if err != nil {
			return nil, err
		}
		for _, rec := range list.Items {
			var u CaptureURL
			if json.Unmarshal(rec.Data, &u) == nil {
				out = append(out, u)
			}
		}
		if list.Next == "" {
			return out, nil
		}
		page.After = list.Next
	}
}

// GetURL reads one capture URL of an environment.
func (s *Service) GetURL(ctx context.Context, env, id string) (*CaptureURL, error) {
	rec, err := s.o.Store.GetRecord(ctx, KindURL, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrURLNotFound
	}
	if err != nil {
		return nil, err
	}
	var u CaptureURL
	if err := json.Unmarshal(rec.Data, &u); err != nil || u.Env != env {
		return nil, ErrURLNotFound
	}
	return &u, nil
}

// OpenToken answers a capture URL's token (for its address).
func (s *Service) OpenToken(ctx context.Context, u *CaptureURL) (string, error) {
	b, err := s.o.Sealer.Open(ctx, s.o.Store, tokenAD(u.ID), u.Token)
	return string(b), err
}

// CheckTargets lists what is wrong with forward targets.
func CheckTargets(ts []CaptureForwardTarget) error {
	if len(ts) > 10 {
		return fmt.Errorf("targets: %d, at most 10", len(ts))
	}
	for i, t := range ts {
		switch {
		case (t.Service == "") == (t.URL == ""):
			return fmt.Errorf("targets.%d: give either service (a service of this environment) or url (any address)", i)
		case t.URL != "":
			if _, err := outbound.CheckURL(t.URL, true); err != nil {
				return fmt.Errorf("targets.%d.url: %v", i, err)
			}
		case t.Path != "" && t.Path[0] != '/':
			return fmt.Errorf("targets.%d.path: must start with /", i)
		}
	}
	return nil
}

// SaveURL creates (u.ID empty) or updates a capture URL and answers its
// token when one was made: on create, or rotate true.
func (s *Service) SaveURL(ctx context.Context, u *CaptureURL, rotate bool) (string, error) {
	if err := CheckTargets(u.Targets); err != nil {
		return "", fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	if u.Status != 0 && (u.Status < 200 || u.Status > 599) {
		return "", fmt.Errorf("%w: status: %d is not an HTTP status (200 to 599)", store.ErrInvalid, u.Status)
	}
	if len(u.Name) > 100 {
		return "", fmt.Errorf("%w: name: at most 100 characters", store.ErrInvalid)
	}
	creating := u.ID == ""
	if creating {
		have, err := s.ListURLs(ctx, u.Env)
		if err != nil {
			return "", err
		}
		if limit := SetURLMax.Get(s.o.Config, s.chain(u.Project, u.Env)); len(have) >= limit {
			return "", fmt.Errorf("%w: this environment has %d capture URLs, the limit is %d (inspector.capture_urls.max); delete one or raise the setting", store.ErrConflict, len(have), limit)
		}
		u.ID, u.CreatedAt = "curl_"+newRowID(s.o.Now()), s.o.Now().UTC()
	}
	oldHash := u.TokenHash
	var token string
	if creating || rotate {
		token = newToken()
		sealed, err := s.o.Sealer.Seal(ctx, s.o.Store, secrets.Project(u.Project), tokenAD(u.ID), []byte(token))
		if err != nil {
			return "", fmt.Errorf("seal the capture URL's token: %w", err)
		}
		u.Token, u.TokenHash = sealed, hashToken(token)
		if rotate {
			u.RotatedAt = s.o.Now().UTC()
		}
	}
	data, err := json.Marshal(u)
	if err != nil {
		return "", err
	}
	if err := s.o.Store.PutRecord(ctx, &store.Record{Kind: KindURL, ID: u.ID, Scope: "environment", ScopeID: u.Env, Data: data}); err != nil {
		return "", err
	}
	if oldHash != "" && oldHash != u.TokenHash {
		s.setURL(oldHash, nil) // the old address stops at once
	}
	cp := *u
	s.setURL(u.TokenHash, &urlEntry{id: u.ID, env: u.Env, project: u.Project, u: &cp})
	s.o.Live(u.Env, EventURL, u.ID, map[string]string{"id": u.ID})
	return token, nil
}

// DeleteURL removes a capture URL and its recordings.
func (s *Service) DeleteURL(ctx context.Context, env, id string) error {
	u, err := s.GetURL(ctx, env, id)
	if err != nil {
		return err
	}
	if err := s.o.Store.DeleteRecord(ctx, KindURL, id); err != nil {
		return err
	}
	s.setURL(u.TokenHash, nil)
	if _, err := s.Clear(ctx, u.Project, env, "", URLSource(id)); err != nil {
		s.o.Log.Warn("inspector: a deleted capture URL's recordings are left until they age out", "url", id, "err", err)
	}
	s.o.Live(env, EventURL, id, map[string]string{"id": id, "deleted": "true"})
	return nil
}

func problemJSON(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "title": title, "detail": detail})
}

// ServeHTTP answers requests to capture URLs (PathPrefix + token, then any
// path). Nothing is read from the system database: the token is looked up in
// memory and the request is stored in the project's file before the answer,
// so a 2xx means it is kept and its forwards will run.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, PathPrefix)
	token, sub, _ := strings.Cut(rest, "/")
	s.umu.RLock()
	e, ok := s.urls[hashToken(token)]
	s.umu.RUnlock()
	if !ok || token == "" {
		problemJSON(w, http.StatusNotFound, "Capture URL not found", "No capture URL has this address: it was deleted or rotated. Copy the current address from the environment's Webhooks page.")
		return
	}
	if !Flag.OnFor(s.o.Config, e.project) {
		problemJSON(w, http.StatusNotFound, "Capture URL off", "The webhook inspector is switched off for this project (flags.inspector).")
		return
	}
	ch := s.chain(e.project, e.env)
	now := s.o.Now()
	rec := &Record{ID: newRowID(now), Project: e.project, Env: e.env, Source: URLSource(e.id), At: now, Method: r.Method, Path: "/" + sub,
		ContentType: r.Header.Get("Content-Type"), Hops: Hops(r.Header)}
	rec.Parts = Parts{Query: r.URL.RawQuery, Host: r.Host, Remote: remote(r), ReqHeader: r.Header.Clone()}
	if maxHops := SetMaxHops.Get(s.o.Config, config.Instance); rec.Hops >= maxHops {
		problemJSON(w, http.StatusLoopDetected, "Forward loop stopped", fmt.Sprintf("This request already went through %d replays or forwards (%s), the limit is %d (inspector.replay.max_hops). A capture URL target points back at a capture URL; change it.", rec.Hops, HeaderReplay, maxHops))
		return
	}
	limit := SetURLBodyMax.Get(s.o.Config, ch)
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	switch {
	case len(body) > limit:
		problemJSON(w, http.StatusRequestEntityTooLarge, "Request too large", fmt.Sprintf("Capture URLs accept bodies up to %d bytes (inspector.capture_urls.body.max_bytes); raise the setting for this environment.", limit))
		return
	case err != nil:
		problemJSON(w, http.StatusBadRequest, "Request incomplete", "The body could not be read to the end ("+err.Error()+"); send it again.")
		return
	}
	sum := sha256.Sum256(body)
	rec.ReqBytes, rec.ReqSHA256, rec.Parts.ReqBody = int64(len(body)), hex.EncodeToString(sum[:]), body
	u := e.u
	rec.KeepCount, rec.KeepUntil = keep(s.o.Config, ch, u.KeepCount, u.KeepAge, now)
	status := u.Status
	if status == 0 {
		status = http.StatusOK
	}
	answer, _ := json.Marshal(map[string]any{"received": true, "id": rec.ID})
	rec.Status, rec.RespBytes = status, int64(len(answer)+1)
	rec.Parts.RespHeader = http.Header{"Content-Type": {"application/json"}}
	rec.Parts.RespBody = append(answer, '\n')
	targets := u.Targets
	err = s.insertWith(r.Context(), e.project, []*Record{rec}, func(tx *sql.Tx) error {
		for i, t := range targets {
			spec, _ := json.Marshal(t)
			if _, err := tx.ExecContext(r.Context(), `INSERT INTO forwards (request, target, url, state, next_at) VALUES (?, ?, ?, 'pending', ?)`,
				rec.ID, i, string(spec), now.UnixMilli()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.storeFailed(e.project, err)
		w.Header().Set("Retry-After", "60")
		title := "Not stored"
		if errors.Is(err, projdb.ErrFull) {
			title = "Capture storage full"
		}
		problemJSON(w, http.StatusServiceUnavailable, title, StoreErrorText(err))
		return
	}
	if len(targets) > 0 {
		s.pending.Store(e.project, true)
		select {
		case s.poke <- struct{}{}:
		default:
		}
	}
	s.o.Live(e.env, EventRecorded, e.id, rec.Summary())
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(rec.Parts.RespBody)
}

// Forwards lists the deliveries of one recording to its capture URL's targets.
func (s *Service) Forwards(ctx context.Context, project, id string) ([]CaptureForward, error) {
	out := []CaptureForward{}
	err := s.o.DB.Read(ctx, project, File, func(db projdb.Querier) error {
		rows, err := db.QueryContext(ctx, `SELECT url, state, attempts, next_at, status, error FROM forwards WHERE request = ? ORDER BY target`, id)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var f CaptureForward
			var spec string
			var next int64
			if err := rows.Scan(&spec, &f.State, &f.Attempts, &next, &f.Status, &f.Error); err != nil {
				return err
			}
			var t CaptureForwardTarget
			_ = json.Unmarshal([]byte(spec), &t)
			f.Target = t.URL
			if t.Service != "" {
				f.Target = "service " + t.Service + t.Path
			}
			if f.State == "pending" {
				f.NextAt = time.UnixMilli(next).UTC()
			}
			out = append(out, f)
		}
		return rows.Err()
	})
	return out, err
}

func (s *Service) forwardLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.poke:
		}
		s.pending.Range(func(k, _ any) bool {
			if more := s.ForwardDue(ctx, k.(string)); !more {
				s.pending.Delete(k)
			}
			return ctx.Err() == nil
		})
	}
}

type dueForward struct {
	request  string
	target   int
	spec     string
	attempts int
}

// ForwardDue runs one project's due forwards. It answers whether any are
// still pending. shortcut: one at a time per project; run them in parallel
// per target if a slow target ever holds others back.
func (s *Service) ForwardDue(ctx context.Context, project string) bool {
	now := s.o.Now()
	var due []dueForward
	pending := false
	err := s.o.DB.Read(ctx, project, File, func(db projdb.Querier) error {
		rows, err := db.QueryContext(ctx, `SELECT request, target, url, attempts FROM forwards WHERE state = 'pending' AND next_at <= ? ORDER BY next_at LIMIT 20`, now.UnixMilli())
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			var d dueForward
			if err := rows.Scan(&d.request, &d.target, &d.spec, &d.attempts); err != nil {
				return err
			}
			due = append(due, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM forwards WHERE state = 'pending')`).Scan(&pending)
	})
	if err != nil {
		if ctx.Err() == nil {
			s.o.Log.Warn("inspector: read forwards", "project", project, "err", err)
		}
		return true
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return true
		}
		s.forwardOne(ctx, project, d)
	}
	return pending
}

func (s *Service) forwardOne(ctx context.Context, project string, d dueForward) {
	var t CaptureForwardTarget
	_ = json.Unmarshal([]byte(d.spec), &t)
	status, ferr := 0, error(nil)
	rec, err := s.getByID(ctx, project, d.request)
	if err != nil {
		ferr = err
	} else {
		status, ferr = s.send(ctx, rec, t)
	}
	attempts := d.attempts + 1
	state, next, msg := "done", int64(0), ""
	if ferr != nil || status < 200 || status > 299 {
		msg = fmt.Sprintf("the target answered %d", status)
		if ferr != nil {
			msg = ferr.Error()
		}
		max := 5
		if rec != nil {
			max = SetForwardAttempts.Get(s.o.Config, s.chain(project, rec.Env))
		}
		state = "pending"
		if attempts >= max || errors.Is(err, ErrNotFound) {
			state = "failed"
		}
		wait := SetForwardBackoff.Get(s.o.Config, config.Instance) << min(attempts-1, 20)
		next = s.o.Now().Add(min(wait, time.Hour)).UnixMilli()
	}
	err = s.o.DB.Write(context.WithoutCancel(ctx), project, File, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE forwards SET state = ?, attempts = ?, next_at = ?, status = ?, error = ? WHERE request = ? AND target = ?`,
			state, attempts, next, status, msg, d.request, d.target)
		return err
	})
	if err != nil {
		s.o.Log.Warn("inspector: save a forward's result; it runs again", "project", project, "err", err)
	}
	if rec != nil {
		s.o.Live(rec.Env, EventURL, strings.TrimPrefix(rec.Source, "url:"), map[string]any{"request": d.request, "target": d.target, "state": state, "status": status})
	}
}

func (s *Service) getByID(ctx context.Context, project, id string) (*Record, error) {
	var env string
	err := s.o.DB.Read(ctx, project, File, func(db projdb.Querier) error {
		return db.QueryRowContext(ctx, `SELECT env FROM requests WHERE id = ?`, id).Scan(&env)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.Get(ctx, project, env, id)
}

// send delivers a stored capture to one target and answers the status.
func (s *Service) send(ctx context.Context, rec *Record, t CaptureForwardTarget) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, SetForwardTimeout.Get(s.o.Config, config.Instance))
	defer cancel()
	base, client := strings.TrimRight(t.URL, "/"), outbound.Client(s.o.Config)
	r := *rec
	if t.Service != "" {
		addr, err := s.o.ServiceAddr(ctx, rec.Env, t.Service)
		if err != nil {
			return 0, err
		}
		base, client = "http://"+addr, &http.Client{Transport: transport, CheckRedirect: noRedirect}
		if t.Path != "" {
			r.Path = t.Path
		}
	} else if r.Path == "/" {
		r.Path = "" // the URL as given, nothing added
	}
	req, err := s.ReplayRequest(ctx, &r, base, ReplayOptions{Signatures: SigKeep}) // a forward passes the request on as the sender signed it
	if err != nil {
		return 0, err
	}
	req.Header.Del("X-Kild-Replay-Of")
	req.Header.Set("X-Kild-Capture", rec.ID)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}
