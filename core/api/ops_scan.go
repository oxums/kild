package api

// Image scanning and base image watch (P3b, D203, D204; engine in core/scan).
// This file wires the scan service into the deploy engine, the gates and the
// update engine, and holds the API the Security section, the Scanning
// settings, `kild scan` and other apps use.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/autoupdate"
	"github.com/oxums/kild/core/buildnodes"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/helpers"
	"github.com/oxums/kild/core/nodes"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/scan"
	"github.com/oxums/kild/core/store"
	builderv1 "github.com/oxums/kild/gen/kild/builder/v1"
)

// scanState is the scan service and its tools.
type scanState struct {
	svc   *scan.Service
	exec  *scan.Exec
	tools *scan.Tools
}

func (s *Server) registerScan() {
	dir := filepath.Join(s.dataDir, "scan")
	if s.dataDir == "" {
		dir = filepath.Join(helpers.Default().Dir(), "..", "scan")
	}
	x := &scan.Exec{Helpers: helpers.Default(), Config: s.cfg, Dir: dir}
	s.scan = &scanState{exec: x, tools: &scan.Tools{Helpers: x.Helpers, Exec: x, Config: s.cfg, Publish: s.bus.PublishEphemeral}}
	s.scan.svc = scan.New(scan.Options{Store: s.st, Config: s.cfg, Jobs: s.jobs, Scanner: scan.Pick{Config: s.cfg, Real: x}, Locate: s.scanLocate, Login: s.scanLogin, Notify: lazyNotify{s},
		Publish: s.bus.PublishEphemeral, DeployLog: s.logs.append, DataDir: dir, Log: s.log})
	if s.gates != nil {
		s.gates.SetScan(s.scan.svc.Verdict)
	}
	deploy.ResultObserver = s.scanBuilt
	// Turning scanning on fetches what it needs (shown in the tools list).
	s.cfg.OnChange(func(ref config.Ref, key string) {
		if key == scan.SetEnabled.Key && ref.Scope == config.ScopeInstance && s.scanNeedsTools() {
			if err := s.scan.tools.DownloadAll(); err != nil && !errors.Is(err, scan.ErrToolBusy) {
				s.log.Warn("scan tools download", "err", err)
			}
		}
	})
	s.registerScanAPI()
}

func (s *Server) startScan(ctx context.Context) {
	if s.scan == nil {
		return
	}
	s.scan.tools.Start(ctx)
	if err := s.scan.svc.Start(ctx); err != nil {
		s.log.Warn("scan: daily job", "err", err)
	}
	if s.scanNeedsTools() { // on, but a tool is gone (a wiped data dir): fetch it again
		if err := s.scan.tools.DownloadAll(); err != nil && !errors.Is(err, scan.ErrToolBusy) {
			s.log.Warn("scan tools download", "err", err)
		}
	}
}

// scanNeedsTools: scanning is on with the real scanner (the fake downloads nothing).
func (s *Server) scanNeedsTools() bool {
	return scan.SetEnabled.Get(s.cfg, config.Instance) && scan.SetScanner.Get(s.cfg, config.Instance) != "fake"
}

// scanLocate finds where Syft reads image from: the embedded registry when
// it holds the image (built images, mirrored pulls), else the upstream.
func (s *Server) scanLocate(ctx context.Context, image, platform string) (scan.Image, error) {
	reg := s.cache.reg
	ref, digest, _ := strings.Cut(image, "@")
	host, repo, _ := registry.SplitImageRef(ref)
	if digest == "" {
		if reg == nil {
			return scan.Image{}, &scan.Problem{What: "the image's digest is unknown", Why: "it is referenced by tag and the embedded registry, which resolves tags, is off",
				Fix: "set registry.enabled=true and restart kild, or pin the image by digest"}
		}
		dg, err := reg.RemoteDigest(ctx, image)
		if err != nil {
			return scan.Image{}, &scan.Problem{What: "the image's digest could not be read", Why: err.Error(), Fix: "check that " + ref + " exists and this server can reach its registry"}
		}
		digest = dg
	}
	img := scan.Image{Ref: host + "/" + repo + "@" + digest, Digest: digest, Platform: platform}
	// An image with a login of its own is read from its registry, as its project may.
	own := func() bool {
		probe := img
		s.scanLogin(ctx, &probe)
		return probe.Username != ""
	}
	if reg == nil || reg.Addr() == "" {
		return img, nil
	}
	local := func(r string) bool {
		if _, err := reg.Resolve(ctx, r, digest); err != nil {
			return false
		}
		img.Ref, img.Insecure = reg.Addr()+"/"+r+"@"+digest, true
		img.Size, _ = reg.ImageSize(ctx, r, digest)
		return true
	}
	if local(repo) {
		return img, nil
	}
	if registry.MirrorEnabled(s.cfg) {
		m := registry.MirrorPrefix(s.cfg) + "/" + host + "/" + repo
		if !local(m) && !own() { // not cached yet: reading through the mirror caches it
			img.Ref, img.Insecure = reg.Addr()+"/"+m+"@"+digest, true
		}
	}
	return img, nil
}

// scanLogin is what Syft reads img with: Kild's own registry takes its own
// login and never a project's, any other the one of the context's project.
func (s *Server) scanLogin(ctx context.Context, img *scan.Image) {
	if img.Insecure {
		img.Username, img.Password = s.cache.reg.Credentials()
		return
	}
	if a, err := s.regs.For(ctx, registry.Project(ctx), img.Ref); err == nil && a != nil && a.Username != "" { // shortcut: not with an identity token, which Syft cannot take
		img.Username, img.Password = a.Username, a.Password
	}
}

// scanBuilt records the base images of a finished build (base image watch).
func (s *Server) scanBuilt(ctx context.Context, d *domain.Deployment, snap *deploy.Snapshot, _ string, res *builderv1.BuildResult) {
	if len(res.GetBaseImages()) == 0 {
		return
	}
	node := ""
	if on := snap.BuiltOn; on != nil && on.Node != nodes.ServerID {
		node = on.Node
	}
	named, ask := res.GetBaseImages(), registry.InProject(ctx, snap.ProjectID)
	if fork, err := fromFork(ctx, s.st, d.EnvironmentID); fork || err != nil { // not known: it may be one
		named = named[:min(len(named), buildnodes.SetBases.Get(s.cfg, config.Instance))]
		var cancel context.CancelFunc
		ask, cancel = context.WithTimeout(registry.ForFork(ctx), autoupdate.CheckTimeout(s.cfg)) // for all of them: the deployment waits for this
		defer cancel()
	}
	bases := make([]autoupdate.BaseImage, 0, len(named))
	for _, b := range named {
		bi := autoupdate.BaseImage{Ref: b.GetRef(), Digest: b.GetDigest(), Pinned: b.GetDigest() != "", Node: node}
		if bi.Digest == "" {
			if s.cache.reg == nil {
				return // nothing reads registries: base image watch needs the embedded registry
			}
			dg, err := s.cache.reg.RemoteDigest(bi.Asking(ask), bi.Ref)
			if err != nil { // not watched until a later build reads it; a guessed digest would announce a false move
				s.log.Info("scan: base image digest unknown", "deployment", d.ID, "image", bi.Ref, "err", err)
				continue
			}
			bi.Digest = dg
		}
		bases = append(bases, bi)
		s.logs.append(d.ResourceID, d.ID, "system", "Base image: "+bi.Ref+"@"+bi.Digest) // the build summary names it
	}
	if node == "" {
		s.learnSources(ctx, snap.ProjectID, d.EnvironmentID, bases, res.GetPlatforms())
	}
	raw, _ := json.Marshal(bases)
	id := d.EnvironmentID + "/" + d.ResourceID
	if err := s.st.PutRecord(ctx, &store.Record{Kind: scan.KindBase, ID: id, Scope: "environment", ScopeID: d.EnvironmentID, Data: raw}); err != nil {
		s.log.Warn("scan: base images not recorded", "deployment", d.ID, "err", err)
	}
}

// learnSources finds out which layers of an image that was built here the other
// machines get from where its base images are from (Smart layer transfer, D506). The
// deployment waits for it: it is the next to send the image.
func (s *Server) learnSources(ctx context.Context, project, environment string, bases []autoupdate.BaseImage, platforms []string) {
	if s.cache.reg == nil || !s.fleet.Exists() {
		return
	}
	pr, err := s.st.GetProject(ctx, project)
	if err != nil || !buildnodes.SetSmart.Get(s.cfg, append(s.chainProject(pr), config.Ref{Scope: config.ScopeEnvironment, ID: environment})) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, autoupdate.CheckTimeout(s.cfg)) // for all of them
	defer cancel()
	for _, b := range bases[:min(len(bases), buildnodes.SetBases.Get(s.cfg, config.Instance))] {
		for _, p := range platforms {
			if err := s.cache.reg.Learn(ctx, b.Ref+"@"+b.Digest, strings.TrimPrefix(p, "linux/")); err != nil {
				s.log.Info("the layers of a base image are sent to nodes from here", "image", b.Ref, "err", err)
			}
		}
	}
}

// scanBases reads the recorded base images of the services of envIDs, keyed env/resource.
func (s *Server) scanBases(ctx context.Context, envIDs []string) map[string][]autoupdate.BaseImage {
	out := map[string][]autoupdate.BaseImage{}
	for chunk := range slices.Chunk(envIDs, 500) {
		after := ""
		for {
			l, err := s.st.ListRecords(ctx, store.RecordFilter{Kind: scan.KindBase, Scope: "environment", ScopeIDs: chunk}, store.Page{After: after})
			if err != nil {
				s.log.Warn("scan: base images", "err", err)
				return out
			}
			for _, r := range l.Items {
				var b []autoupdate.BaseImage
				if json.Unmarshal(r.Data, &b) == nil {
					out[r.ID] = b
				}
			}
			if l.Next == "" {
				break
			}
			after = l.Next
		}
	}
	return out
}

// ScanToolsView is the Scanning settings' tools list.
type ScanToolsView struct {
	Enabled bool        `json:"enabled" doc:"scan.enabled."`
	Tools   []scan.Tool `json:"tools"`
}

func (s *Server) registerScanAPI() {
	tags := []string{"Image scanning"}
	ok := func(err error) error {
		switch {
		case err == nil:
			return nil
		case errors.Is(err, scan.ErrUnknownTool):
			return problem(http.StatusNotFound, "unknown_tool", "No such tool", "The tools are syft, grype and db (the vulnerability database).")
		case errors.Is(err, scan.ErrToolBusy):
			return problem(http.StatusConflict, "tool_busy", "Already downloading", "Wait for the download in progress to finish; its progress shows in Settings › Image scanning.")
		}
		return s.fail(err)
	}

	type depScan struct{ Body *scan.DeploymentScan }
	huma.Register(s.api, huma.Operation{OperationID: "get-deployment-scan", Method: http.MethodGet, Path: "/v1/deployments/{id}/scan", Tags: tags,
		Summary: "A deployment's image scan",
		Description: "The vulnerability report of the image the deployment runs, with the project's policy and active ignores applied. " +
			"A scan that could not run says why (state and problem) and is never reported as clean. Live: scan.report on env.<id>."},
		func(ctx context.Context, in *idPath) (*depScan, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.scan.svc.View(ctx, d, deploy.ReadSnapshot(d).ProjectID)
			return &depScan{v}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "rescan-deployment", Method: http.MethodPost, Path: "/v1/deployments/{id}/scan", Tags: tags,
		Summary:     "Scan a deployment's image again",
		Description: "Makes a new bill of materials and matches it (the daily re-check only matches the stored one again). The last result stays visible until the new one is done."},
		func(ctx context.Context, in *idPath) (*depScan, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			d, err := s.deployment(ctx, p, authz.Deploy, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			if !scan.SetEnabled.Get(s.cfg, config.Instance) {
				return nil, problem(http.StatusConflict, "scan_off", "Scanning is off",
					"Turn it on in Settings › Image scanning (or kild config set scan.enabled true); that downloads Syft, Grype and the database.")
			}
			if _, err := s.scan.svc.Rescan(ctx, d); err != nil {
				return nil, s.fail(err)
			}
			v, err := s.scan.svc.View(ctx, d, deploy.ReadSnapshot(d).ProjectID)
			return &depScan{v}, s.fail(err)
		})

	huma.Register(s.api, huma.Operation{OperationID: "get-environment-scan", Method: http.MethodGet, Path: "/v1/environments/{id}/scan", Tags: tags,
		Summary:     "The scan state of what an environment runs",
		Description: "One row per running service, counts after ignores, and how many reach the policy severity (the service card's shield). Live: scan.report on env.<id>."},
		func(ctx context.Context, in *idPath) (*struct{ Body *scan.EnvironmentScan }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			env, _, err := s.Authz.Env(ctx, p, authz.Read, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			v, err := s.scan.svc.Environment(ctx, env.ID, env.ProjectID)
			return &struct{ Body *scan.EnvironmentScan }{v}, s.fail(err)
		})

	type sbomIn struct {
		Digest   string `path:"digest" doc:"The image digest, sha256:…."`
		Format   string `query:"format" enum:"spdx,cyclonedx,syft" default:"spdx" doc:"SPDX 2.3 JSON, CycloneDX JSON, or Syft's own JSON."`
		Platform string `query:"platform" doc:"os/arch scanned; default: the first one scanned."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-image-sbom", Method: http.MethodGet, Path: "/v1/images/{digest}/sbom", Tags: tags,
		Summary:     "An image's bill of materials",
		Description: "Export of the bill of materials made when the image was scanned. You need read access to an environment that ran the image."},
		func(ctx context.Context, in *sbomIn) (*fileOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if !strings.HasPrefix(in.Digest, "sha256:") {
				return nil, problem(http.StatusBadRequest, "bad_digest", "Not a digest", "Send the image digest, such as sha256:4f5c…, from the deployment's Security section.")
			}
			rep, err := s.scanReport(ctx, in.Digest, in.Platform)
			if err != nil {
				return nil, s.fail(err)
			}
			allowed := false
			for _, e := range rep.Envs {
				if _, _, err := s.Authz.Env(ctx, p, authz.Read, e); err == nil {
					allowed = true
					break
				}
			}
			if !allowed {
				return nil, s.fail(store.ErrNotFound) // not telling which images exist
			}
			path, err := s.scan.svc.SBOM(rep.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			var buf bytes.Buffer
			if err := s.scan.exec.Convert(ctx, path, in.Format, &buf); err != nil {
				return nil, s.fail(scan.AsProblem(err))
			}
			name := strings.TrimPrefix(in.Digest, "sha256:")[:min(12, len(in.Digest)-7)] + "." + in.Format + ".json"
			return &fileOut{ContentType: "application/json", ContentDisposition: `attachment; filename="` + name + `"`, CacheControl: "private, max-age=300", Body: buf.Bytes()}, nil
		})

	type ignoresOut struct {
		Body struct {
			Ignores []scan.Ignore `json:"ignores" doc:"Newest expiry first; expired ones too, so they can be renewed."`
			Reasons []string      `json:"reasons"`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-scan-ignores", Method: http.MethodGet, Path: "/v1/projects/{id}/scan/ignores", Tags: tags,
		Summary: "A project's ignored vulnerabilities"},
		func(ctx context.Context, in *idPath) (*ignoresOut, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Read, in.ID); err != nil {
				return nil, s.fail(err)
			}
			l, err := s.scan.svc.Ignores(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			out := &ignoresOut{}
			out.Body.Ignores, out.Body.Reasons = append([]scan.Ignore{}, l...), scan.Reasons
			return out, nil
		})

	type ignoreIn struct {
		ID   string `path:"id" doc:"Project id."`
		Body struct {
			Vuln    string    `json:"vuln" doc:"The vulnerability id, such as CVE-2024-1234."`
			Reason  string    `json:"reason" enum:"not_used,tolerable_risk,inaccurate,fix_started,no_bandwidth"`
			Note    string    `json:"note,omitempty" maxLength:"280"`
			Expires time.Time `json:"expires" doc:"When it stops applying: at most a year ahead."`
		}
	}
	huma.Register(s.api, huma.Operation{OperationID: "add-scan-ignore", Method: http.MethodPost, Path: "/v1/projects/{id}/scan/ignores", Tags: tags,
		Summary:     "Ignore a vulnerability in a project",
		Description: "It stops counting toward the policy until it expires. A reason and an expiry are required, so it is looked at again. Needs manage on the project."},
		func(ctx context.Context, in *ignoreIn) (*struct{ Body *scan.Ignore }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			ig, err := s.scan.svc.AddIgnore(ctx, scan.Ignore{ProjectID: in.ID, Vuln: in.Body.Vuln, Reason: in.Body.Reason, Note: in.Body.Note,
				Expires: in.Body.Expires, By: p.UserID(), ByName: p.User.Name})
			return &struct{ Body *scan.Ignore }{ig}, s.fail(err)
		})

	type ignoreDel struct {
		ID     string `path:"id" doc:"Project id."`
		Ignore string `path:"ignore" doc:"Ignore id."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "remove-scan-ignore", Method: http.MethodDelete, Path: "/v1/projects/{id}/scan/ignores/{ignore}", Tags: tags,
		Summary: "Stop ignoring a vulnerability", DefaultStatus: http.StatusNoContent},
		func(ctx context.Context, in *ignoreDel) (*struct{}, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			if _, err := s.Authz.Project(ctx, p, authz.Manage, in.ID); err != nil {
				return nil, s.fail(err)
			}
			return nil, s.fail(s.scan.svc.RemoveIgnore(ctx, in.ID, in.Ignore))
		})

	// Tools: instance admins only (paths and versions are host details).
	admin := func(ctx context.Context) error {
		p, err := me(ctx)
		if err != nil {
			return err
		}
		return s.Authz.Check(ctx, p, authz.Manage, authz.Resource{Kind: authz.KindInstance})
	}
	tools := func() *struct{ Body ScanToolsView } {
		return &struct{ Body ScanToolsView }{ScanToolsView{Enabled: scan.SetEnabled.Get(s.cfg, config.Instance), Tools: s.scan.tools.List()}}
	}
	huma.Register(s.api, huma.Operation{OperationID: "list-scan-tools", Method: http.MethodGet, Path: "/v1/scan/tools", Tags: tags,
		Summary: "The scanner tools and their state",
		Description: "Syft, Grype and the vulnerability database: missing, downloading (with progress), installed, update available or failed (what, why, the fix). " +
			"Nothing is downloaded until an admin asks or turns scanning on. Live: scan.tool on instance."},
		func(ctx context.Context, _ *struct{}) (*struct{ Body ScanToolsView }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			return tools(), nil
		})
	type toolIn struct {
		Name string `path:"name" enum:"syft,grype,db"`
	}
	huma.Register(s.api, huma.Operation{OperationID: "download-scan-tool", Method: http.MethodPost, Path: "/v1/scan/tools/{name}/download", Tags: tags,
		Summary: "Download or update a scanner tool", Description: "Starts in the background; follow scan.tool events or poll the list. Checksums are verified; an interrupted download resumes."},
		func(ctx context.Context, in *toolIn) (*struct{ Body ScanToolsView }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.scan.tools.Download(in.Name); err != nil {
				return nil, ok(err)
			}
			return tools(), nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "download-all-scan-tools", Method: http.MethodPost, Path: "/v1/scan/tools/download-all", Tags: tags,
		Summary: "Download every missing, failed or outdated scanner tool"},
		func(ctx context.Context, _ *struct{}) (*struct{ Body ScanToolsView }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.scan.tools.DownloadAll(); err != nil {
				return nil, ok(err)
			}
			return tools(), nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "remove-scan-tool", Method: http.MethodDelete, Path: "/v1/scan/tools/{name}", Tags: tags,
		Summary: "Remove a scanner tool", Description: "Deletes its files. Scans show as unavailable until it is downloaded again."},
		func(ctx context.Context, in *toolIn) (*struct{ Body ScanToolsView }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			if err := s.scan.tools.Remove(in.Name); err != nil {
				return nil, ok(err)
			}
			return tools(), nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "check-scan-tool", Method: http.MethodPost, Path: "/v1/scan/tools/{name}/check", Tags: tags,
		Summary: "Check a scanner tool for updates", Description: "The database asks its listing; Syft and Grype compare what is installed with the version this Kild pins."},
		func(ctx context.Context, in *toolIn) (*struct{ Body scan.Tool }, error) {
			if err := admin(ctx); err != nil {
				return nil, s.fail(err)
			}
			t, err := s.scan.tools.Check(ctx, in.Name)
			if err != nil {
				return nil, ok(err)
			}
			return &struct{ Body scan.Tool }{t}, nil
		})
}

// scanReport finds an image's report; platform "" takes this host's, then any.
func (s *Server) scanReport(ctx context.Context, digest, platform string) (*scan.Report, error) {
	ids := []string{scan.ReportID(digest, platform)}
	if platform == "" {
		ids = []string{scan.ReportID(digest, "linux/"+runtime.GOARCH)}
		for _, a := range allArchs {
			ids = append(ids, scan.ReportID(digest, "linux/"+a))
		}
	}
	reps, err := s.scan.svc.Reports(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if r := reps[id]; r != nil {
			return r, nil
		}
	}
	return nil, store.ErrNotFound
}
