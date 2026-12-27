package deploy_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	"github.com/lu2000luk/kild/gen/kild/buildcache/v1/buildcachev1connect"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"

	_ "github.com/lu2000luk/kild/plugins/source/upload"
)

func (s *spy) Builder(id string) (builderv1connect.BuilderServiceClient, error) {
	c, err := s.HostComponents.Builder(id)
	return &spyBuilder{c, s}, err
}

func (s *spy) Cache(id string) (buildcachev1connect.BuildCacheServiceClient, error) {
	c, err := s.HostComponents.Cache(id)
	return &spyCache{c, s}, err
}

func (s *spy) lastBuild(t *testing.T) *builderv1.BuildRequest {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.builds) == 0 {
		t.Fatal("the builder was never called")
	}
	return s.builds[len(s.builds)-1]
}

type spyBuilder struct {
	builderv1connect.BuilderServiceClient
	s *spy
}

func (b *spyBuilder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest]) (*connect.ServerStreamForClient[builderv1.BuildResponse], error) {
	b.s.mu.Lock()
	b.s.builds = append(b.s.builds, proto.CloneOf(req.Msg)) // the engine changes it for the next try
	b.s.mu.Unlock()
	if b.s.onBuild != nil {
		b.s.onBuild(req.Msg)
	}
	return b.BuilderServiceClient.Build(ctx, req)
}

func (b *spyBuilder) GetCapabilities(ctx context.Context, req *connect.Request[builderv1.GetCapabilitiesRequest]) (*connect.Response[builderv1.GetCapabilitiesResponse], error) {
	b.s.mu.Lock()
	defer b.s.mu.Unlock()
	if b.s.limits != nil {
		return connect.NewResponse(&builderv1.GetCapabilitiesResponse{Capabilities: b.s.limits}), nil
	}
	return b.BuilderServiceClient.GetCapabilities(ctx, req)
}

type spyCache struct {
	buildcachev1connect.BuildCacheServiceClient
	s *spy
}

func (c *spyCache) Resolve(ctx context.Context, req *connect.Request[buildcachev1.ResolveRequest]) (*connect.Response[buildcachev1.ResolveResponse], error) {
	c.s.mu.Lock()
	c.s.scopes = append(c.s.scopes, req.Msg.Scope)
	c.s.mu.Unlock()
	return c.BuildCacheServiceClient.Resolve(ctx, req)
}

// TestBuildRequest: the cache scope is complete and build secrets travel as values, never as build args.
func TestBuildRequest(t *testing.T) {
	w := newWorld(t)
	w.doc.Resources[w.resID].Variables = map[string]domain.Variable{
		"TOKEN": {Value: "s3cret", Sealed: true, Scope: domain.VarBuild},
		"MODE":  {Value: "prod", Scope: domain.VarBuild},
	}
	w.boot(nil)
	d := w.deploy("first")
	d = w.waitState(d.ID, domain.DeployActive, 10*time.Second)

	req := w.spy.lastBuild(t)
	if len(req.Secrets) != 1 || req.Secrets[0].Id != "TOKEN" || req.Secrets[0].Value != "s3cret" || req.Secrets[0].Ref != "" {
		t.Fatalf("secrets %v", req.Secrets)
	}
	if _, ok := req.BuildArgs["TOKEN"]; ok || req.BuildArgs["MODE"] != "prod" {
		t.Fatalf("build args %v", req.BuildArgs)
	}
	if g := req.Source.GetGit(); g == nil || g.Ref != "refs/heads/main" || !strings.Contains(g.Url, "acme/web") || g.Password == "" { // g/fake knows acme/web: its credentials
		t.Fatalf("source %v", req.Source)
	}
	w.spy.mu.Lock()
	sc := w.spy.scopes
	w.spy.mu.Unlock()
	if len(sc) == 0 {
		t.Fatal("the build cache was never asked")
	}
	s := sc[len(sc)-1]
	if s.WorkspaceId != w.proj.WorkspaceID || s.ProjectId != w.proj.ID || s.ServiceId != w.resID || s.Branch != "main" ||
		s.DefaultBranch != "main" || s.Architecture != runtime.GOARCH {
		t.Fatalf("scope %v", s)
	}

	// The registry's protect hook keeps the image the active deployment runs.
	protect, err := deploy.ProtectedImages(w.st)(w.ctx)
	must(t, err)
	_, digest, _ := strings.Cut(d.ImageDigest, "@")
	if digest == "" || !protect("any", digest) || protect("any", "sha256:0000") {
		t.Fatalf("protect %q", d.ImageDigest)
	}
}

// TestBuildEndsWithDone: the last build line says how long it took and ends
// the steps still open.
func TestBuildEndsWithDone(t *testing.T) {
	w := newWorld(t)
	sink := &logSink{}
	w.bootWithLog(sink)
	w.waitState(w.deploy("first").ID, domain.DeployActive, 10*time.Second)
	last := ""
	for _, l := range strings.Split(sink.all(), "\n") {
		if strings.HasPrefix(l, "build ") {
			last = l
		}
	}
	if !regexp.MustCompile(`^build \[kild:done\]Build succeeded in (\d+h)?(\d+m)?\d+s$`).MatchString(last) {
		t.Fatalf("last build line %q", last)
	}
}

// TestBuildUpload: a kild up archive in g/upload reaches the builder as an archive source.
func TestBuildUpload(t *testing.T) {
	w := newWorld(t)
	h := w.spy.Host
	raw, _ := json.Marshal(map[string]any{"dir": filepath.Join(t.TempDir(), "uploads")})
	up, err := h.Create(w.ctx, component.CreateRequest{Component: "g/upload", Name: "uploads", Config: raw})
	must(t, err)
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if snap, _ := h.Get(up.ID); snap.State == component.StateServing {
			break
		}
		if time.Now().After(end) {
			t.Fatal("g/upload did not start")
		}
	}

	var body bytes.Buffer
	gz := gzip.NewWriter(&body)
	tw := tar.NewWriter(gz)
	must(t, tw.WriteHeader(&tar.Header{Name: "index.html", Mode: 0o644, Size: 5}))
	_, _ = tw.Write([]byte("hello"))
	must(t, tw.Close())
	must(t, gz.Close())
	conn, err := h.Conn(up.ID)
	must(t, err)
	hreq, _ := http.NewRequestWithContext(w.ctx, http.MethodPut, conn.BaseURL+"/upload/web-up", &body)
	hreq.Header.Set("Content-Type", "application/gzip")
	res, err := conn.HTTPClient.Do(hreq)
	must(t, err)
	out, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("upload: %d %s", res.StatusCode, out)
	}
	var ev sourcev1.SourceEvent
	must(t, (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(out, &ev))

	w.boot(nil)
	var d *domain.Deployment
	must(t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		d, err = w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID,
			Title: "kild up", CommitSha: ev.Commit, Branch: "upload", Repo: ev.Repository})
		return err
	}))
	w.waitState(d.ID, domain.DeployActive, 10*time.Second)
	a := w.spy.lastBuild(t).Source.GetArchive()
	if a == nil || a.Digest != "sha256:"+ev.Commit || !strings.HasSuffix(a.Url, ev.Commit+".tar.gz") {
		t.Fatalf("source %v", w.spy.lastBuild(t).Source)
	}
	if snap := deploy.ReadSnapshot(d); snap.RepoURL != "" || snap.Repo != "web-up" {
		t.Fatalf("snapshot repo %q url %q", snap.Repo, snap.RepoURL)
	}
}

// TestBuildInlineDockerfile (D72): a service with an inline Dockerfile and no
// repository builds with an empty source; one over the size setting fails, saying which setting.
func TestBuildInlineDockerfile(t *testing.T) {
	w := newWorld(t)
	w.setSpec(`{"config":{"builder":"dockerfile","dockerfileInline":"FROM alpine:3.22\nCMD [\"sleep\",\"1d\"]\n"}}`)
	w.boot(nil)
	w.waitState(w.deploy("inline").ID, domain.DeployActive, 10*time.Second)
	req := w.spy.lastBuild(t)
	if req.Source.GetKind() != nil || req.Source.GetRootDir() != "" || !strings.HasPrefix(req.Source.GetDockerfileInline(), "FROM alpine:3.22") {
		t.Fatalf("source %v", req.Source)
	}
	w.set("deploy.build.dockerfile_inline_max_bytes", 1024)
	w.setSpec(`{"config":{"builder":"dockerfile","dockerfileInline":"FROM alpine\n#` + strings.Repeat("x", 1100) + `"}}`)
	d := w.waitState(w.deploy("too big").ID, domain.DeployFailed, 10*time.Second)
	if !strings.Contains(d.Message, "deploy.build.dockerfile_inline_max_bytes") {
		t.Fatalf("message %q", d.Message)
	}
}
