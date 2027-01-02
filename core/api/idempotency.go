package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	pathpkg "path"
	"slices"
	"strings"
	"time"

	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/jobs"
	"github.com/oxums/kild/core/secrets"
	"github.com/oxums/kild/core/store"
)

// Idempotency-Key handling (IETF draft-ietf-httpapi-idempotency-key-header,
// modelled on Stripe's): the first POST with a key runs; a retry with the same
// key and body replays the stored answer; the same key with a different body
// is 422; a retry while the first is still running is 409. 5xx and oversized
// answers are not stored, so the request may be retried. Keys are per user
// and live in the database (one upsert per POST to claim the key, one update
// to store the answer), so they survive a restart. Anonymous POSTs are not
// covered: the only anonymous POSTs (sign-in, setup) are skipped anyway, and
// unauthenticated callers must not be able to fill the table.
//
// Answers are encrypted at rest: keys, invites and signing secrets are shown
// once and kept nowhere else in clear.
//
// The body is compared by its first api.request.max_body bytes and its length:
// uploads with a limit of their own are larger, and none is kept in memory whole.

var (
	setIdemTTL = config.NewDuration("api.idempotency.ttl", 24*time.Hour,
		config.Desc("Idempotency key lifetime", "How long a POST's answer is kept for retries with the same Idempotency-Key."),
		config.UnitOf("ms"), config.Range(1000, float64(7*24*time.Hour/time.Millisecond)), config.IsAdvanced())
	setIdemLease = config.NewDuration("api.idempotency.lease", 5*time.Minute,
		config.Desc("Idempotency run lease", "A request still marked running after this long is treated as abandoned (the server stopped mid-request), and a retry with its key runs again. Keep it above the slowest POST."),
		config.UnitOf("ms"), config.Range(1000, float64(24*time.Hour/time.Millisecond)), config.IsAdvanced())
	setIdemMaxBody = config.NewInt("api.idempotency.max_response", 256<<10,
		config.Desc("Largest replayable answer", "Answers larger than this are not stored for replay."),
		config.UnitOf("bytes"), config.Range(0, 64<<20), config.IsAdvanced())
	setIdemPruneEvery = config.NewDuration("api.idempotency.prune_interval", time.Hour,
		config.Desc("Idempotency key cleanup interval", "How often expired Idempotency-Key answers are deleted (a job on the job runner)."),
		config.UnitOf("ms"), config.Range(10_000, float64(7*24*time.Hour/time.Millisecond)), config.IsAdvanced())
)

const jobIdemPrune = "idempotency.prune"

// paths whose answers carry a fresh session cookie, a node's join secret or an API token are never kept or replayed,
// and neither are those that are sent a password: the fingerprint of a request is a fast hash of it.
var idemSkip = []string{"/v1/session", "/v1/setup", "/v1/me/password", "/v1/password-links", "/v1/live", "/v1/nodes/join-tokens", "/v1/me/tokens", "/v1/terminal-guest", mainConfirmPath}

// idemSkipLike are the same with ids in them: answers that show an automation's
// signing secret, a terminal or password link or a setup code, and what a command printed on
// a machine, which is stored nowhere.
var idemSkipLike = []string{"/v1/team/users/*/password-link", "/v1/projects/*/automations", "/v1/automations/*/incoming/*/secret", "/v1/fixes/checks/*/run", "/v1/fixes/outputs", "/v1/resources/*/terminal-shares", "/v1/vms/*/display", "/v1/peers/*/signin/offer", "/v1/services/*/errors-key", "/v1/services/*/workflows/*/webhook/*"}

type idempotency struct {
	st  store.Store
	cfg *config.Resolver
	log *slog.Logger
}

func newIdempotency(st store.Store, cfg *config.Resolver, log *slog.Logger) *idempotency {
	return &idempotency{st: st, cfg: cfg, log: log}
}

func (m *idempotency) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		p := principalFrom(r.Context())
		if !idemMethod(r) || key == "" || p == nil || skipIdem(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if len(key) > 255 {
			writeProblem(w, http.StatusBadRequest, "bad_idempotency_key", "Idempotency-Key too long", "Use at most 255 characters, e.g. a UUID.")
			return
		}
		keep := int64(setMaxBody.Get(m.cfg, config.Instance))
		body, err := io.ReadAll(io.LimitReader(r.Body, keep+1)) // one more, so that limitBody refuses what is over its limit here
		if err != nil {
			writeProblem(w, http.StatusRequestEntityTooLarge, "too_large", "Request too large", err.Error())
			return
		}
		h := sha256.New()
		_, _ = io.WriteString(h, r.Method+" "+r.URL.RequestURI()+"\n")
		_, _ = h.Write(body)
		if int64(len(body)) > keep {
			_, _ = fmt.Fprintf(h, "\n%d", r.ContentLength)
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		now := time.Now()
		claim := &store.IdempotencyKey{Owner: p.User.ID, Key: key, Fingerprint: hex.EncodeToString(h.Sum(nil)),
			CreatedAt: now, ExpiresAt: now.Add(setIdemLease.Get(m.cfg, config.Instance))}

		e, claimed, err := m.st.ClaimIdempotencyKey(r.Context(), claim)
		switch {
		case err != nil:
			m.log.Error("idempotency claim", "err", err)
			writeProblem(w, http.StatusServiceUnavailable, "unavailable", "Idempotency check failed", "Try again in a moment.")
			return
		case claimed:
		case e.Fingerprint != claim.Fingerprint:
			writeProblem(w, http.StatusUnprocessableEntity, "idempotency_key_reused", "Idempotency-Key already used",
				"This key was used for a different request. Use a new key for a new request.")
			return
		case !e.Done:
			writeProblem(w, http.StatusConflict, "idempotency_in_progress", "Request still running",
				"The first request with this Idempotency-Key has not finished. Retry shortly.")
			return
		default:
			answer := e.Body
			if secrets.IsSealed(string(answer)) { // those kept by an older version are not
				if answer, err = m.st.Sealer().Open(r.Context(), m.st, idemAD(claim), string(answer)); err != nil {
					m.log.Error("idempotency replay", "err", err)
					writeProblem(w, http.StatusServiceUnavailable, "unavailable", "The first answer cannot be read",
						"This request was made already, and the answer Kild kept for its repeat cannot be decrypted, as after a change of the master key. Look at what is there before you send it again with a new Idempotency-Key.")
					return
				}
			}
			for h, v := range e.Header {
				w.Header()[h] = v
			}
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(e.Status)
			_, _ = w.Write(answer)
			return
		}

		rec := &recorder{ResponseWriter: w, status: http.StatusOK, limit: setIdemMaxBody.Get(m.cfg, config.Instance)}
		defer func() {
			ctx := context.WithoutCancel(r.Context()) // record the answer even if the client went away
			panicked := recover()
			var err error
			// confirm_password: nothing was done, and the same key has to work once the password was entered (lasting.go).
			asks := rec.status == http.StatusForbidden && bytes.Contains(rec.buf.Bytes(), []byte(`"code":"confirm_password"`))
			if panicked == nil && rec.status < 500 && !rec.overflow && !asks {
				claim.Done, claim.Status, claim.Header = true, rec.status, w.Header().Clone()
				claim.ExpiresAt = time.Now().Add(setIdemTTL.Get(m.cfg, config.Instance))
				var sealed string // many answers show a secret, once
				if sealed, err = m.st.Sealer().Seal(ctx, m.st, secrets.Instance, idemAD(claim), rec.buf.Bytes()); err == nil {
					claim.Body = []byte(sealed)
					err = m.st.FinishIdempotencyKey(ctx, claim)
				}
			} else {
				err = m.st.ReleaseIdempotencyKey(ctx, claim)
			}
			if err != nil {
				m.log.Warn("idempotency record", "key", key, "err", err)
			}
			if panicked != nil {
				panic(panicked) // the recover middleware answers 500
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// idemAD ties a stored answer to its key.
func idemAD(k *store.IdempotencyKey) string { return "idempotency:" + k.Owner + ":" + k.Key }

// idemMethod: every POST, and the writes of one resource by its key (D376). Creating with
// If-None-Match is a PUT whose repeat would answer that the resource is already there.
func idemMethod(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	return r.Method != http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/environments/") && strings.Contains(r.URL.Path, "/iac/")
}

func skipIdem(path string) bool {
	for _, p := range idemSkip {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return slices.ContainsFunc(idemSkipLike, func(pat string) bool { ok, _ := pathpkg.Match(pat, path); return ok })
}

// pruneLoop deletes expired keys every api.idempotency.prune_interval: as a
// job when there is a runner (durable, retried, on the jobs page; the unique
// key keeps one in flight), inline otherwise.
func (m *idempotency) pruneLoop(ctx context.Context, runner *jobs.Runner) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(setIdemPruneEvery.Get(m.cfg, config.Instance)):
		}
		var err error
		if runner != nil {
			_, err = jobs.Enqueue(ctx, m.st, m.cfg, jobIdemPrune, nil, jobs.UniqueKey(jobIdemPrune), jobs.MaxAttempts(3))
		} else {
			_, err = m.st.PruneIdempotencyKeys(ctx, time.Now())
		}
		if err != nil && ctx.Err() == nil {
			m.log.Warn("idempotency prune", "err", err)
		}
	}
}

func (m *idempotency) prune(ctx context.Context, _ *domain.Job) error {
	_, err := m.st.PruneIdempotencyKeys(ctx, time.Now())
	return err
}

// recorder tees a response so it can be replayed.
type recorder struct {
	http.ResponseWriter
	status   int
	wrote    bool
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (r *recorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.wrote = true
	if !r.overflow {
		if r.buf.Len()+len(b) > r.limit {
			r.overflow = true
			r.buf.Reset()
		} else {
			r.buf.Write(b)
		}
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
