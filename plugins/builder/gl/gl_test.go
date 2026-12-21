package gl_test

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/gl"
	"github.com/lu2000luk/kild/plugins/builder/internal/cibuild/citest"
	"github.com/lu2000luk/kild/test/conformance"
)

const token = "glpat-kild-test"

func sha(c byte) string { return strings.Repeat(string(c), 40) }

var (
	shaOK      = sha('a')
	shaFail    = sha('b')
	shaCancel  = sha('c')
	shaMulti   = sha('d')
	shaNoJob   = sha('e')
	shaExpired = sha('f')
	shaGone    = sha('1')
	shaEmpty   = sha('2')
	shaBomb    = sha('3')
	shaSize    = sha('4')
	shaRace1   = sha('5')
	shaRace2   = sha('6')
	shaRunning = sha('7')
	shaManual  = sha('8')
)

// ---- a fake GitLab, answering with the documented shapes (testdata) ----

type fakeJob struct {
	id       int64
	name     string
	seq      []string // statuses, one per read; the last one stays
	zip      []byte
	noFile   bool
	expired  bool // artifacts_expire_at in the past
	gone     bool // the download answers 404
	sizeSkew int64
	trace    string
}

type fakePipe struct {
	id   int64
	sha  string
	jobs []*fakeJob
}

type fakeGL struct {
	t        *testing.T
	api      *httptest.Server
	storage  *httptest.Server
	pipeJSON map[string]any
	jobJSON  map[string]any

	mu           sync.Mutex
	pipes        []*fakePipe
	ranges       []string
	listTimes    []time.Time
	rateLimited  atomic.Int32 // 429s still to send on the pipeline list
	mode         atomic.Value // "", "expired", "scope"
	rangeIgnored atomic.Bool

	leaked   atomic.Int32
	noToken  atomic.Int32
	cancels  atomic.Int32
	storages atomic.Int32
}

func readJSON(t *testing.T, name string) map[string]any {
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func clone(m map[string]any) map[string]any {
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func newFakeGL(t *testing.T, tls bool) *fakeGL {
	f := &fakeGL{t: t, pipeJSON: readJSON(t, "pipeline.json"), jobJSON: readJSON(t, "job.json")}
	hello := citest.Zip(t, map[string][]byte{"hello": citest.HelloExe(t, "amd64"), "README.txt": []byte("hi")})
	build := func(id int64, seq ...string) *fakeJob {
		return &fakeJob{id: id, name: "build", seq: seq, zip: hello}
	}
	test := func(id int64) *fakeJob { return &fakeJob{id: id, name: "test", seq: []string{"success"}, noFile: true} }
	f.pipes = []*fakePipe{
		{id: 100, sha: shaOK, jobs: []*fakeJob{test(1000), build(1001, "pending", "running", "success")}},
		{id: 101, sha: shaFail, jobs: []*fakeJob{build(1011, "failed")}},
		{id: 102, sha: shaCancel, jobs: []*fakeJob{build(1021, "canceled")}},
		{id: 110, sha: shaMulti, jobs: []*fakeJob{build(1101, "success")}},
		{id: 111, sha: shaMulti, jobs: []*fakeJob{build(1111, "failed")}},
		{id: 120, sha: shaNoJob, jobs: []*fakeJob{test(1201), {id: 1202, name: "lint", seq: []string{"success"}, noFile: true}}},
		{id: 130, sha: shaExpired, jobs: []*fakeJob{{id: 1301, name: "build", seq: []string{"success"}, noFile: true, expired: true}}},
		{id: 131, sha: shaGone, jobs: []*fakeJob{{id: 1311, name: "build", seq: []string{"success"}, zip: hello, gone: true}}},
		{id: 140, sha: shaEmpty, jobs: []*fakeJob{{id: 1401, name: "build", seq: []string{"success"}, noFile: true}}},
		{id: 150, sha: shaBomb, jobs: []*fakeJob{{id: 1501, name: "build", seq: []string{"success"}, zip: citest.Bomb(t, 3<<20)}}},
		{id: 160, sha: shaSize, jobs: []*fakeJob{{id: 1601, name: "build", seq: []string{"success"}, zip: hello, sizeSkew: 7}}},
		{id: 170, sha: shaRace1, jobs: []*fakeJob{build(1701, "running", "success")}},
		{id: 171, sha: shaRace2, jobs: []*fakeJob{build(1711, "success")}},
		{id: 180, sha: shaRunning, jobs: []*fakeJob{build(1801, "running")}},
		{id: 181, sha: shaManual, jobs: []*fakeJob{build(1811, "manual")}},
	}
	newSrv := httptest.NewServer
	if tls {
		newSrv = httptest.NewTLSServer
	}
	f.storage = newSrv(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.storages.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Private-Token") != "" {
			f.leaked.Add(1)
		}
		id, _ := strconv.ParseInt(strings.TrimPrefix(r.URL.Path, "/blob/"), 10, 64)
		j := f.job(id)
		if j == nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(j.zip)
	}))
	t.Cleanup(f.storage.Close)

	mux := http.NewServeMux()
	const p = "/api/v4/projects/{pid}"
	mux.HandleFunc("GET "+p+"/pipelines", f.listPipelines)
	mux.HandleFunc("GET "+p+"/pipelines/{id}/jobs", f.listJobs)
	mux.HandleFunc("GET "+p+"/jobs/{id}/artifacts", func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if j := f.job(id); j == nil || j.gone || j.noFile {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"404 Not found"}`))
			return
		}
		http.Redirect(w, r, f.storage.URL+"/blob/"+r.PathValue("id")+"?X-Amz-Signature=short-lived", http.StatusFound)
	})
	mux.HandleFunc("GET "+p+"/jobs/{id}/trace", f.trace)
	mux.HandleFunc("POST "+p+"/pipelines/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
		f.cancels.Add(1)
		m := clone(f.pipeJSON)
		m["status"] = "canceled"
		_ = json.NewEncoder(w).Encode(m)
	})
	f.api = newSrv(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mode, _ := f.mode.Load().(string)
		switch mode {
		case "expired":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"401 Unauthorized"}`))
			return
		case "scope":
			w.Header().Set("WWW-Authenticate", `Bearer realm="Protected by OAuth 2.0", error="insufficient_scope", error_description="The request requires higher privileges than provided by the access token.", scope="api read_api"`)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"insufficient_scope","error_description":"The request requires higher privileges than provided by the access token.","scope":"api read_api"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			f.noToken.Add(1)
		}
		if r.PathValue("pid") != "" && r.PathValue("pid") != "acme/hello" {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.api.Close)
	return f
}

func (f *fakeGL) repoURL() string { return f.api.URL + "/acme/hello.git" }

func (f *fakeGL) job(id int64) *fakeJob {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.pipes {
		for _, j := range p.jobs {
			if j.id == id {
				return j
			}
		}
	}
	return nil
}

func (f *fakeGL) status(j *fakeJob) string { return j.seq[0] }

func (f *fakeGL) pipeStatus(p *fakePipe) string {
	st := "success"
	for _, j := range p.jobs {
		switch s := f.status(j); s {
		case "failed", "canceled":
			return s
		case "pending", "running", "manual":
			st = "running"
		}
	}
	return st
}

func (f *fakeGL) pipeOut(p *fakePipe) map[string]any {
	m := clone(f.pipeJSON)
	m["id"], m["iid"], m["sha"], m["status"] = p.id, p.id-90, p.sha, f.pipeStatus(p)
	m["web_url"] = fmt.Sprintf("%s/acme/hello/-/pipelines/%d", f.api.URL, p.id)
	return m
}

func (f *fakeGL) listPipelines(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.listTimes = append(f.listTimes, time.Now())
	f.mu.Unlock()
	if f.rateLimited.Load() > 0 {
		f.rateLimited.Add(-1)
		w.Header().Set("Retry-After", "1")
		w.Header().Set("RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("Retry later"))
		return
	}
	q := r.URL.Query()
	f.mu.Lock()
	var out []map[string]any
	known := false
	for _, p := range f.pipes {
		if p.sha == q.Get("sha") {
			known = true
		}
	}
	if !known && q.Get("sha") != "" { // any other commit: one successful pipeline
		f.pipes = append(f.pipes, &fakePipe{id: 190 + int64(len(f.pipes)), sha: q.Get("sha"),
			jobs: []*fakeJob{{id: 1900 + int64(len(f.pipes)), name: "build", seq: []string{"success"}, zip: f.pipes[0].jobs[1].zip}}})
	}
	for _, p := range slices.Backward(f.pipes) {
		if (q.Get("sha") == "" || p.sha == q.Get("sha")) && (q.Get("status") == "" || f.pipeStatus(p) == q.Get("status")) {
			out = append(out, f.pipeOut(p))
		}
	}
	slices.SortFunc(out, func(a, b map[string]any) int { return int(b["id"].(int64) - a["id"].(int64)) })
	if n, _ := strconv.Atoi(q.Get("per_page")); n > 0 && len(out) > n {
		out = out[:n]
	}
	f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(out)
}

func (f *fakeGL) listJobs(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []map[string]any{}
	for _, p := range f.pipes {
		if p.id != id {
			continue
		}
		for _, j := range slices.Backward(p.jobs) {
			st := j.seq[0]
			if len(j.seq) > 1 {
				j.seq = j.seq[1:]
			}
			j.trace += "step " + st + "\n"
			m := clone(f.jobJSON)
			m["id"], m["name"], m["status"] = j.id, j.name, st
			m["web_url"] = fmt.Sprintf("%s/acme/hello/-/jobs/%d", f.api.URL, j.id)
			m["pipeline"].(map[string]any)["id"] = p.id
			m["artifacts_expire_at"] = time.Now().Add(24 * time.Hour).Format(time.RFC3339)
			if j.expired {
				m["artifacts_expire_at"] = "2016-01-23T17:54:27.895Z"
			}
			if j.noFile {
				delete(m, "artifacts_file")
				m["artifacts"] = []any{}
			} else {
				m["artifacts_file"] = map[string]any{"filename": "artifacts.zip", "size": int64(len(j.zip)) + j.sizeSkew}
			}
			out = append(out, m)
		}
	}
	_ = json.NewEncoder(w).Encode(out)
}

// trace serves Range requests (206, 416) unless rangeIgnored (200, the whole log).
func (f *fakeGL) trace(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	j := f.job(id)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	body := j.trace
	f.ranges = append(f.ranges, r.Header.Get("Range"))
	ignore := f.rangeIgnored.Load()
	f.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain")
	var from, to int
	if n, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); n == 2 && !ignore {
		if from >= len(body) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte(body[from:min(to+1, len(body))]))
		return
	}
	_, _ = w.Write([]byte(body))
}

// ---- helpers ----

type env struct {
	gl *fakeGL
	b  *citest.Builder
}

func setup(t *testing.T, cfg map[string]any) *env {
	f := newFakeGL(t, false)
	return &env{gl: f, b: citest.Start(t, gl.New, cfg)}
}

var buildSeq atomic.Int32

func (e *env) build(t *testing.T, sha string, opts map[string]string) ([]*builderv1.BuildResponse, *builderv1.BuildResult, error) {
	t.Helper()
	if opts == nil {
		opts = map[string]string{}
	}
	if _, ok := opts["job"]; !ok {
		opts["job"] = "build"
	}
	id := fmt.Sprintf("b-%s-%d", sha[:3], buildSeq.Add(1))
	return e.b.Build(t, id, citest.Source(e.gl.repoURL(), "refs/heads/main", sha, token), opts)
}

func wantErr(t *testing.T, err error, evs []*builderv1.BuildResponse, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("want an error with %q, got none\n%s", parts, citest.Logs(evs))
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error lacks %q: %v", p, err)
		}
	}
}

// ---- edge cases (docs/30-p3b-build.md, forgebuild) ----

// 1: a running pipeline is waited for; the timeout names the fix.
func TestWaitsForPipeline(t *testing.T) {
	e := setup(t, nil)
	evs, res, err := e.build(t, shaOK, map[string]string{"port": "8080"})
	if err != nil {
		t.Fatalf("build: %v\n%s", err, citest.Logs(evs))
	}
	out := citest.Logs(evs)
	for _, want := range []string{"[kild:ci]job build of pipeline #100 · pending · ", "· running · ", "/acme/hello/-/jobs/1001", "statically linked", "checksum sha256:"} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lack %q:\n%s", want, out)
		}
	}
	if res.Skipped || !strings.HasPrefix(res.Digest, "sha256:") || res.ExternalUrl != e.gl.api.URL+"/acme/hello/-/pipelines/100" {
		t.Fatalf("result: %v", res)
	}
	if res.StartCommand != "/app/hello" || !slices.Equal(res.Ports, []uint32{8080}) || res.Plan.GetOptions()["job"] != "build" || res.Plan.GetOptions()["executable"] != "hello" {
		t.Errorf("result: %v", res)
	}
	if len(res.BaseImages) != 1 || res.BaseImages[0].Ref != "tiny:1" {
		t.Errorf("base images (D204): %v", res.BaseImages)
	}
	if e.gl.noToken.Load() != 0 {
		t.Errorf("%d API calls went without the token", e.gl.noToken.Load())
	}

	slow := setup(t, map[string]any{"waitTimeoutSeconds": 1})
	evs, _, err = slow.build(t, shaRunning, nil)
	var ce *connect.Error
	if !errors.As(err, &ce) || ce.Code() != connect.CodeDeadlineExceeded {
		t.Fatalf("timeout: %v\n%s", err, citest.Logs(evs))
	}
	wantErr(t, err, evs, "job build of pipeline #180 is still running", "raise waitTimeoutSeconds", "/pipelines/180")
}

// 2: a failed, cancelled or manual job skips the deployment (cancellation from GitLab's side).
func TestFailedPipelineSkips(t *testing.T) {
	e := setup(t, nil)
	for sha, want := range map[string]string{shaFail: "failed: there is nothing to deploy", shaCancel: "was cancelled on GitLab", shaManual: "manual job nobody started"} {
		evs, res, err := e.build(t, sha, nil)
		if err != nil {
			t.Fatalf("%s: %v\n%s", want, err, citest.Logs(evs))
		}
		if !res.Skipped || !strings.Contains(res.SkipReason, want) || res.Digest != "" || !strings.Contains(res.ExternalUrl, "/pipelines/") {
			t.Errorf("%s: %v", want, res)
		}
	}
}

// 3: several pipelines for one commit: the newest successful one.
func TestPicksPipeline(t *testing.T) {
	e := setup(t, nil)
	evs, res, err := e.build(t, shaMulti, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, citest.Logs(evs))
	}
	if !strings.HasSuffix(res.ExternalUrl, "/pipelines/110") {
		t.Errorf("picked %s, want the older successful pipeline 110 over the newer failed 111", res.ExternalUrl)
	}
}

// 4: a wrong job name lists the jobs.
func TestJobNotFound(t *testing.T) {
	e := setup(t, nil)
	evs, _, err := e.build(t, shaNoJob, nil)
	wantErr(t, err, evs, `has no job "build"`, "lint, test")
}

// 5: the executable is not in the archive: the top entries are listed.
func TestBinaryNotFound(t *testing.T) {
	e := setup(t, nil)
	evs, _, err := e.build(t, shaOK, map[string]string{"executable": "bin/server"})
	wantErr(t, err, evs, "no file bin/server", "README.txt", "hello")
}

// 6: expired artifacts skip the deployment with "run the pipeline again".
func TestArtifactsExpired(t *testing.T) {
	e := setup(t, nil)
	for _, sha := range []string{shaExpired, shaGone} {
		evs, res, err := e.build(t, sha, nil)
		if err != nil {
			t.Fatalf("%v\n%s", err, citest.Logs(evs))
		}
		if !res.Skipped || !strings.Contains(res.SkipReason, "Run the pipeline again") {
			t.Errorf("%s: %v", sha[:1], res)
		}
	}
}

// 7: the redirect to object storage carries no token.
func TestRedirectDropsToken(t *testing.T) {
	e := setup(t, nil)
	if _, _, err := e.build(t, shaRace2, nil); err != nil {
		t.Fatal(err)
	}
	if e.gl.storages.Load() == 0 || e.gl.leaked.Load() != 0 {
		t.Errorf("storage requests %d, with a token %d", e.gl.storages.Load(), e.gl.leaked.Load())
	}
}

// 8: an archive over the limit, or a zip bomb, is refused.
func TestArchiveLimits(t *testing.T) {
	e := setup(t, map[string]any{"maxExtractedMB": 1})
	evs, _, err := e.build(t, shaBomb, nil)
	wantErr(t, err, evs, "unpacks to more than 1 MB", "maxExtractedMB")

	small := setup(t, map[string]any{"maxArtifactMB": 1})
	small.gl.mu.Lock()
	small.gl.pipes[0].jobs[1].sizeSkew = 2 << 20 // GitLab announces 2 MB: refused before the download
	small.gl.pipes[0].jobs[1].seq = []string{"success"}
	small.gl.mu.Unlock()
	evs, _, err = small.build(t, shaOK, nil)
	wantErr(t, err, evs, "more than maxArtifactMB (1 MB)")
}

// The archive must be as large as GitLab announced (cut or changed downloads).
func TestChecksumAndSize(t *testing.T) {
	e := setup(t, nil)
	evs, _, err := e.build(t, shaSize, nil)
	wantErr(t, err, evs, "announced", "Retry the deployment")
}

// 9: a token without the scope: the message names the scope and role.
func TestScopeMessage(t *testing.T) {
	e := setup(t, nil)
	e.gl.mode.Store("scope")
	evs, _, err := e.build(t, shaOK, nil)
	wantErr(t, err, evs, "403", "read_api", "Reporter", "/acme/hello/-/settings/access_tokens")
}

// An expired token: what, why and fix.
func TestExpiredToken(t *testing.T) {
	e := setup(t, nil)
	e.gl.mode.Store("expired")
	evs, _, err := e.build(t, shaOK, nil)
	wantErr(t, err, evs, "401", "expired", "read_api")
}

// 10: 429 with Retry-After is honoured.
func TestRateLimit(t *testing.T) {
	e := setup(t, map[string]any{"pollIntervalSeconds": 1})
	e.gl.rateLimited.Store(1)
	evs, _, err := e.build(t, shaRace2, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, citest.Logs(evs))
	}
	e.gl.mu.Lock()
	defer e.gl.mu.Unlock()
	if len(e.gl.listTimes) < 2 || e.gl.listTimes[1].Sub(e.gl.listTimes[0]) < time.Second {
		t.Errorf("the second request came %v after the 429 with Retry-After: 1", e.gl.listTimes[1].Sub(e.gl.listTimes[0]))
	}
	if !strings.Contains(citest.Logs(evs), "Retry-After") {
		t.Errorf("logs do not say why it paused:\n%s", citest.Logs(evs))
	}
}

// The CI log is copied once, resuming from the offset (Range), also when GitLab ignores Range.
func TestLogResume(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		e := setup(t, nil)
		e.gl.rangeIgnored.Store(ignore)
		evs, _, err := e.build(t, shaOK, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := citest.Logs(evs)
		for _, line := range []string{"step pending", "step running", "step success"} {
			if n := strings.Count(out, line+"\n"); n != 1 {
				t.Errorf("ignore=%v: %q appears %d times:\n%s", ignore, line, n, out)
			}
		}
		resumed := false
		e.gl.mu.Lock()
		ranges := slices.Clone(e.gl.ranges)
		e.gl.mu.Unlock()
		for _, r := range ranges {
			resumed = resumed || (r != "" && !strings.HasPrefix(r, "bytes=0-"))
		}
		if !resumed {
			t.Errorf("no request resumed from an offset: %v", ranges)
		}
	}
}

// Cancelling the deployment cancels the pipeline (cancelOnAbort); off, it does not.
func TestCancelBothWays(t *testing.T) {
	for _, on := range []bool{true, false} {
		e := setup(t, map[string]any{"cancelOnAbort": on})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, _, err := e.b.BuildCtx(ctx, t, "cancel-me", citest.Source(e.gl.repoURL(), "refs/heads/main", shaRunning, token), map[string]string{"job": "build"})
			done <- err
		}()
		deadline := time.Now().Add(10 * time.Second)
		for { // until it found the pipeline (its log is read once it did)
			e.gl.mu.Lock()
			found := len(e.gl.ranges) > 0
			e.gl.mu.Unlock()
			if found || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		for {
			res, err := e.b.Client.Cancel(context.Background(), connect.NewRequest(&builderv1.CancelRequest{BuildId: "cancel-me"}))
			if err == nil && res.Msg.Cancelled {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the build never started")
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err := <-done; err == nil {
			t.Error("the cancelled build ended without an error")
		}
		cancel()
		want := int32(0)
		if on {
			want = 1
		}
		for end := time.Now().Add(5 * time.Second); e.gl.cancels.Load() != want && time.Now().Before(end); {
			time.Sleep(50 * time.Millisecond)
		}
		if got := e.gl.cancels.Load(); got != want {
			t.Errorf("cancelOnAbort=%v: %d cancel calls to GitLab", on, got)
		}
	}
}

// A pipeline that succeeds without keeping the artifacts: a build error with the fix.
func TestSucceedsWithoutImage(t *testing.T) {
	e := setup(t, nil)
	evs, _, err := e.build(t, shaEmpty, nil)
	wantErr(t, err, evs, "succeeded but kept no artifacts", "artifacts: paths:")
}

// Two builds racing on one ref each deploy their own commit's pipeline.
func TestTwoBuildsOneRef(t *testing.T) {
	e := setup(t, nil)
	var wg sync.WaitGroup
	got := map[string]string{}
	var mu sync.Mutex
	for _, s := range []string{shaRace1, shaRace2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, res, err := e.build(t, s, nil)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			got[s] = res.ExternalUrl
			mu.Unlock()
		}()
	}
	wg.Wait()
	if !strings.HasSuffix(got[shaRace1], "/170") || !strings.HasSuffix(got[shaRace2], "/171") {
		t.Errorf("builds crossed pipelines: %v", got)
	}
}

// A self-hosted GitLab with its own CA: refused with the fix, then trusted through caCert.
func TestCustomCA(t *testing.T) {
	f := newFakeGL(t, true)
	plain := citest.Start(t, gl.New, nil)
	evs, _, err := plain.Build(t, "ca-1", citest.Source(f.repoURL(), "refs/heads/main", shaRace2, token), map[string]string{"job": "build"})
	wantErr(t, err, evs, "caCert")

	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.api.Certificate().Raw}))
	trusted := citest.Start(t, gl.New, map[string]any{"caCert": ca})
	evs, res, err := trusted.Build(t, "ca-2", citest.Source(f.repoURL(), "refs/heads/main", shaRace2, token), map[string]string{"job": "build"})
	if err != nil || res.Digest == "" {
		t.Fatalf("with caCert: %v\n%s", err, citest.Logs(evs))
	}
}

func TestDetect(t *testing.T) {
	e := setup(t, nil)
	res, err := e.b.Client.Detect(context.Background(), connect.NewRequest(&builderv1.DetectRequest{Source: citest.Source(e.gl.repoURL(), "refs/heads/main", shaOK, token)}))
	if err != nil {
		t.Fatal(err)
	}
	o := res.Msg.Plan.GetOptions()
	if !res.Msg.Matched || o["job"] != "build" || o["executable"] != "hello" || res.Msg.Plan.StartCommand != "/app/hello" {
		t.Fatalf("detect: %v", res.Msg)
	}
}

func TestValidate(t *testing.T) {
	e := setup(t, nil)
	res, err := e.b.Client.Validate(context.Background(), connect.NewRequest(&builderv1.ValidateRequest{Request: &builderv1.BuildRequest{
		Source: citest.Source(e.gl.repoURL(), "", shaOK, token), Options: map[string]string{"port": "0"}}}))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, fe := range res.Msg.Diagnostics.GetErrors() {
		paths = append(paths, fe.Path)
	}
	if !slices.Contains(paths, "/options/job") || !slices.Contains(paths, "/options/port") {
		t.Errorf("errors at %v", paths)
	}
}

func TestConformance(t *testing.T) {
	f := newFakeGL(t, false)
	reg, _ := citest.Registry(t)
	settings := config.NewResolver(nil, map[string]any{"conformance.builder.git_url": f.repoURL(), "conformance.builder.image_ref": citest.Host(reg) + "/conf/hello"})
	cfg, _ := json.Marshal(map[string]any{"registry": citest.Host(reg), "staticBase": "tiny:1", "pollIntervalSeconds": 1, "token": token})
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "builder", Settings: settings, Config: cfg,
		Definition: component.Definition{ID: gl.ID, Mode: component.ModeInProc, Factory: gl.New}})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
