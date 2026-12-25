package inspector

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/projdb"
	"github.com/lu2000luk/kild/core/secrets"
)

func init() {
	projdb.Register(projdb.Schema{Name: File,
		Options: func(cfg *config.Resolver) projdb.FileOptions {
			return projdb.FileOptions{MaxBytes: int64(SetFileMax.Get(cfg, config.Instance)), MaxBytesSetting: SetFileMax.Key}
		},
		Migrations: []string{
			// 1: recordings. Only what the list shows is plain; the query,
			// headers and bodies are in sealed (the project's key).
			`CREATE TABLE requests (
				id TEXT PRIMARY KEY,
				at INTEGER NOT NULL,
				keep_until INTEGER NOT NULL,
				env TEXT NOT NULL,
				service TEXT NOT NULL,
				source TEXT NOT NULL,
				replay_of TEXT NOT NULL DEFAULT '',
				method TEXT NOT NULL,
				path TEXT NOT NULL,
				content_type TEXT NOT NULL DEFAULT '',
				status INTEGER NOT NULL DEFAULT 0,
				duration_ms INTEGER NOT NULL DEFAULT 0,
				req_bytes INTEGER NOT NULL DEFAULT 0,
				req_sha256 TEXT NOT NULL DEFAULT '',
				resp_bytes INTEGER NOT NULL DEFAULT 0,
				flags INTEGER NOT NULL DEFAULT 0,
				hops INTEGER NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT '',
				target TEXT NOT NULL DEFAULT '',
				sealed TEXT NOT NULL
			);
			CREATE INDEX requests_service ON requests(service, id);
			CREATE INDEX requests_source ON requests(source, id);
			CREATE INDEX requests_keep ON requests(keep_until);
			CREATE TABLE forwards (
				request TEXT NOT NULL,
				target INTEGER NOT NULL,
				url TEXT NOT NULL,
				state TEXT NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				next_at INTEGER NOT NULL,
				status INTEGER NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (request, target)
			);
			CREATE INDEX forwards_due ON forwards(state, next_at);`,
		}})
}

// Flags of a recording.
const (
	FlagTruncated     = 1 << iota // the request body was cut at inspector.body.max_bytes
	FlagIncomplete                // the client left before sending the whole body
	FlagStreamed                  // the answer was a stream: its body is not kept
	FlagFailed                    // Kild could not reach the target (the 502 is Kild's)
	FlagRespTruncated             // the answer's body was cut
	FlagReplay                    // a replay Kild sent
	FlagLoop                      // refused at the hop limit
)

// Parts are the sealed parts of a recording.
type Parts struct {
	Query      string      `json:"q,omitempty"`
	Host       string      `json:"h,omitempty"`
	Remote     string      `json:"ra,omitempty"`
	ReqHeader  http.Header `json:"rh,omitempty"`
	ReqBody    []byte      `json:"rb,omitempty"`
	RespHeader http.Header `json:"sh,omitempty"`
	RespBody   []byte      `json:"sb,omitempty"`
}

// Record is one recorded request with its answer.
type Record struct {
	ID, Project, Env, Service, Source, ReplayOf string
	At                                          time.Time
	KeepUntil                                   time.Time
	KeepCount                                   int
	Method, Path, ContentType                   string
	Status                                      int
	Duration                                    time.Duration
	ReqBytes, RespBytes                         int64
	ReqSHA256                                   string
	Flags, Hops                                 int
	Error                                       string
	Target                                      string // a replay's or forward's destination, for the list
	Parts                                       Parts
}

// Has reports whether a flag is set.
func (r *Record) Has(f int) bool { return r.Flags&f != 0 }

// CaptureSummary is a recording in a list (no headers or bodies).
type CaptureSummary struct {
	ID            string    `json:"id"`
	At            time.Time `json:"at"`
	Service       string    `json:"service,omitempty" doc:"The service it was recorded on; empty for a capture URL."`
	Source        string    `json:"source" doc:"rule:<service>:<path> or url:<capture URL id>."`
	ReplayOf      string    `json:"replayOf,omitempty" doc:"Set on a replay: the recording it replays."`
	Method        string    `json:"method"`
	Path          string    `json:"path"`
	ContentType   string    `json:"contentType,omitempty"`
	Status        int       `json:"status" doc:"The answer's status; 0 when there was none."`
	DurationMs    int64     `json:"durationMs"`
	RequestBytes  int64     `json:"requestBytes" doc:"The full request body length, whether or not all of it was kept."`
	ResponseBytes int64     `json:"responseBytes"`
	Truncated     bool      `json:"truncated" doc:"The request body was kept cut (inspector.body.max_bytes): it cannot be replayed."`
	Incomplete    bool      `json:"incomplete" doc:"The client left before sending the whole body."`
	Streamed      bool      `json:"streamed" doc:"The answer was a stream; its body is not kept."`
	Failed        bool      `json:"failed" doc:"Kild could not reach the target; the 502 is Kild's own."`
	Loop          bool      `json:"loop" doc:"Refused at the replay hop limit (inspector.replay.max_hops)."`
	Replay        bool      `json:"replay"`
	Hops          int       `json:"hops"`
	Error         string    `json:"error,omitempty"`
	Target        string    `json:"target,omitempty" doc:"Where a replay or forward went."`
}

// Summary is r as a list row.
func (r *Record) Summary() CaptureSummary {
	return CaptureSummary{ID: r.ID, At: r.At, Service: r.Service, Source: r.Source, ReplayOf: r.ReplayOf, Method: r.Method, Path: r.Path, ContentType: r.ContentType,
		Status: r.Status, DurationMs: r.Duration.Milliseconds(), RequestBytes: r.ReqBytes, ResponseBytes: r.RespBytes,
		Truncated: r.Has(FlagTruncated), Incomplete: r.Has(FlagIncomplete), Streamed: r.Has(FlagStreamed), Failed: r.Has(FlagFailed),
		Loop: r.Has(FlagLoop), Replay: r.Has(FlagReplay), Hops: r.Hops, Error: r.Error, Target: r.Target}
}

// RuleSource is the source of a service's capture rule.
func RuleSource(service, path string) string { return "rule:" + service + ":" + path }

// URLSource is the source of a capture URL.
func URLSource(id string) string { return "url:" + id }

var idSeq struct {
	sync.Mutex
	ms, n uint64
}

// newRowID is 13 hex digits of milliseconds and 10 of sequence, always increasing (like a
// monotonic ULID): lists and the keep-count prune order by id, and on Windows's coarse clock
// several captures share a millisecond. A new millisecond starts the sequence at a random value.
func newRowID(now time.Time) string {
	idSeq.Lock()
	defer idSeq.Unlock()
	if ms := uint64(max(now.UnixMilli(), 0)); ms > idSeq.ms {
		var b [8]byte
		_, _ = rand.Read(b[:])
		idSeq.ms, idSeq.n = ms, binary.BigEndian.Uint64(b[:])>>25 // 39 bits: room to count up within 10 digits
	} else {
		idSeq.n++
	}
	return fmt.Sprintf("%013x%010x", idSeq.ms, idSeq.n)
}

func sealAD(project, id string) string { return "inspector:" + project + ":" + id }

// enqueue hands a recording to the writer; a full queue drops it and counts the drop.
func (s *Service) enqueue(r *Record) {
	select {
	case s.queue <- r:
	default:
		s.dropped(r)
	}
}

func (s *Service) dropped(r *Record) {
	if n := s.countDrop(r.Env, ownerOf(r)); n == 1 || n%50 == 0 { // a burst: an event now and then, not one per request
		s.o.Live(r.Env, EventDropped, r.Service, map[string]int64{"dropped": n})
	}
}

func (s *Service) writeLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-s.queue:
			batch := []*Record{r}
		more:
			for len(batch) < 200 {
				select {
				case r := <-s.queue:
					batch = append(batch, r)
				default:
					break more
				}
			}
			s.writeBatch(ctx, batch)
		}
	}
}

// writeBatch writes recordings, one transaction per project.
func (s *Service) writeBatch(ctx context.Context, batch []*Record) {
	by := map[string][]*Record{}
	var order []string
	for _, r := range batch {
		if by[r.Project] == nil {
			order = append(order, r.Project)
		}
		by[r.Project] = append(by[r.Project], r)
	}
	for _, p := range order {
		rs := by[p]
		if s.pausedFor(p) {
			for _, r := range rs {
				s.dropped(r)
			}
			continue
		}
		if err := s.insert(ctx, p, rs); err != nil {
			if ctx.Err() != nil {
				return
			}
			s.storeFailed(p, err)
			for _, r := range rs {
				s.dropped(r)
			}
			continue
		}
		for _, r := range rs {
			s.o.Live(r.Env, EventRecorded, ownerOf(r), r.Summary())
		}
	}
}

func ownerOf(r *Record) string {
	if r.Service != "" {
		return r.Service
	}
	return strings.TrimPrefix(r.Source, "url:")
}

// insert seals and writes recordings of one project, then prunes each touched source to its count.
func (s *Service) insert(ctx context.Context, project string, rs []*Record) error {
	return s.insertWith(ctx, project, rs, nil)
}

func (s *Service) insertWith(ctx context.Context, project string, rs []*Record, extra func(tx *sql.Tx) error) error {
	sealed := make([]string, len(rs))
	for i, r := range rs {
		raw, err := json.Marshal(r.Parts)
		if err != nil {
			return err
		}
		if sealed[i], err = s.o.Sealer.Seal(ctx, s.o.Store, secrets.Project(project), sealAD(project, r.ID), raw); err != nil {
			return fmt.Errorf("seal a recording with the project's key: %w", err)
		}
	}
	keep, wrote := map[string]int{}, map[string]int{}
	return s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		for i, r := range rs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO requests (id, at, keep_until, env, service, source, replay_of, method, path, content_type, status, duration_ms,
				req_bytes, req_sha256, resp_bytes, flags, hops, error, target, sealed) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				r.ID, r.At.UnixMilli(), r.KeepUntil.UnixMilli(), r.Env, r.Service, r.Source, r.ReplayOf, r.Method, r.Path, r.ContentType, r.Status,
				r.Duration.Milliseconds(), r.ReqBytes, r.ReqSHA256, r.RespBytes, r.Flags, r.Hops, r.Error, r.Target, sealed[i]); err != nil {
				return err
			}
			if r.KeepCount > 0 {
				keep[r.Source] = r.KeepCount
				wrote[r.Source]++
			}
		}
		// Retention by count, on insert: one goes for each that came. After a lower
		// number the rest stays until its age, or until somebody agrees (Less).
		for src, n := range keep {
			if _, err := tx.ExecContext(ctx, `DELETE FROM requests WHERE id IN (SELECT id FROM requests WHERE source = ? AND id < (SELECT id FROM requests WHERE source = ? ORDER BY id DESC LIMIT 1 OFFSET ?) ORDER BY id LIMIT ?)`,
				src, src, n-1, wrote[src]); err != nil {
				return err
			}
		}
		if extra != nil {
			return extra(tx)
		}
		return nil
	})
}

// PruneAll deletes recordings past their age in every project, and forwards whose recording is gone.
func (s *Service) PruneAll(ctx context.Context) {
	for _, p := range s.o.DB.Projects(File) {
		if err := s.Prune(ctx, p); err != nil && ctx.Err() == nil {
			s.o.Log.Warn("inspector: prune", "project", p, "err", err)
		}
	}
}

// Prune deletes one project's recordings past their age.
func (s *Service) Prune(ctx context.Context, project string) error {
	now := s.o.Now().UnixMilli()
	return s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM requests WHERE keep_until < ?`, now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM forwards WHERE request NOT IN (SELECT id FROM requests)`)
		return err
	})
}

// ListQuery filters a list. Pages go back in time from Before (keyset, so a
// prune between pages never skips or repeats a row).
type ListQuery struct {
	Service string // a service's recordings (every rule), or
	Source  string // one source (a capture URL)
	Before  string // the last id of the previous page
	Limit   int
	Method  string
	Status  string // "2xx", "3xx", "4xx", "5xx" or "failed"
	Search  string // part of the path
}

// CapturePage is one page of a list.
type CapturePage struct {
	Items   []CaptureSummary `json:"items"`
	Next    string           `json:"next,omitempty" doc:"Pass as before for the next (older) page; empty on the last one."`
	Dropped int64            `json:"dropped" doc:"Requests proxied but not recorded since the server started (a full queue or file)."`
}

const summaryCols = `id, at, env, service, source, replay_of, method, path, content_type, status, duration_ms, req_bytes, req_sha256, resp_bytes, flags, hops, error, target`

func scanSummary(sc interface{ Scan(...any) error }) (*Record, error) {
	var r Record
	var at, dur int64
	if err := sc.Scan(&r.ID, &at, &r.Env, &r.Service, &r.Source, &r.ReplayOf, &r.Method, &r.Path, &r.ContentType, &r.Status, &dur,
		&r.ReqBytes, &r.ReqSHA256, &r.RespBytes, &r.Flags, &r.Hops, &r.Error, &r.Target); err != nil {
		return nil, err
	}
	r.At, r.Duration = time.UnixMilli(at).UTC(), time.Duration(dur)*time.Millisecond
	return &r, nil
}

// List reads a page of recordings of one environment.
func (s *Service) List(ctx context.Context, project, env string, q ListQuery) (CapturePage, error) {
	out := CapturePage{Items: []CaptureSummary{}}
	if q.Service != "" {
		out.Dropped = s.Dropped(env, q.Service)
	}
	if !s.o.DB.Exists(project, File) {
		return out, nil
	}
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	where, args := []string{"env = ?"}, []any{env}
	if q.Service != "" {
		where, args = append(where, "service = ?"), append(args, q.Service)
	}
	if q.Source != "" {
		where, args = append(where, "source = ?"), append(args, q.Source)
	}
	if q.Before != "" {
		where, args = append(where, "id < ?"), append(args, q.Before)
	}
	if q.Method != "" {
		where, args = append(where, "method = ?"), append(args, strings.ToUpper(q.Method))
	}
	switch q.Status {
	case "2xx", "3xx", "4xx", "5xx":
		lo := int(q.Status[0]-'0') * 100
		where, args = append(where, "status >= ? AND status < ?"), append(args, lo, lo+100)
	case "failed":
		where, args = append(where, "(flags & ?) != 0"), append(args, FlagFailed|FlagIncomplete|FlagLoop)
	}
	if q.Search != "" {
		where, args = append(where, "instr(path, ?) > 0"), append(args, q.Search)
	}
	args = append(args, limit+1)
	err := s.o.DB.Read(ctx, project, File, func(db projdb.Querier) error {
		rows, err := db.QueryContext(ctx, `SELECT `+summaryCols+` FROM requests WHERE `+strings.Join(where, " AND ")+` ORDER BY id DESC LIMIT ?`, args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }() // read errors surface through rows.Err
		for rows.Next() {
			r, err := scanSummary(rows)
			if err != nil {
				return err
			}
			out.Items = append(out.Items, r.Summary())
		}
		return rows.Err()
	})
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
		out.Next = out.Items[limit-1].ID
	}
	return out, err
}

// Get reads one recording with its sealed parts opened.
func (s *Service) Get(ctx context.Context, project, env, id string) (*Record, error) {
	if !s.o.DB.Exists(project, File) {
		return nil, ErrNotFound
	}
	var r *Record
	var sealed string
	err := s.o.DB.Read(ctx, project, File, func(db projdb.Querier) error {
		var err error
		row := db.QueryRowContext(ctx, `SELECT `+summaryCols+`, sealed FROM requests WHERE id = ? AND env = ?`, id, env)
		r, err = scanSummary(scanExtra{row, &sealed})
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.Project = project
	raw, err := s.o.Sealer.Open(ctx, s.o.Store, sealAD(project, id), sealed)
	if err != nil {
		return nil, fmt.Errorf("open the recording with the project's key: %w", err)
	}
	if err := json.Unmarshal(raw, &r.Parts); err != nil {
		return nil, err
	}
	return r, nil
}

type scanExtra struct {
	row   *sql.Row
	extra *string
}

func (s scanExtra) Scan(dest ...any) error { return s.row.Scan(append(dest, s.extra)...) }

// Delete removes one recording.
func (s *Service) Delete(ctx context.Context, project, env, id string) error {
	if !s.o.DB.Exists(project, File) {
		return ErrNotFound
	}
	return s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM requests WHERE id = ? AND env = ?`, id, env)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM forwards WHERE request = ?`, id)
		return err
	})
}

// Clear removes every recording of a service or a source in one environment; it answers how many.
func (s *Service) Clear(ctx context.Context, project, env, service, source string) (int64, error) {
	if !s.o.DB.Exists(project, File) {
		return 0, nil
	}
	var n int64
	err := s.o.DB.Write(ctx, project, File, func(tx *sql.Tx) error {
		q, arg := `DELETE FROM requests WHERE env = ? AND service = ?`, service
		if source != "" {
			q, arg = `DELETE FROM requests WHERE env = ? AND source = ?`, source
		}
		res, err := tx.ExecContext(ctx, q, env, arg)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.ExecContext(ctx, `DELETE FROM forwards WHERE request NOT IN (SELECT id FROM requests)`)
		return err
	})
	return n, err
}
