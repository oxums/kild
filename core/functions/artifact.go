package functions

// Artifacts (D335): runners that say capabilities.artifacts (f/wasm) take a
// function's code as one compiled binary. It lives in Kild's own registry as
// an OCI artifact, one repository per function (functions/<resource id>), and
// the spec names it by digest. A deployment's snapshot therefore pins the
// exact bytes it ran: a rollback, or a runner that lost the function, gets the
// same component again without building or pulling anything.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/gen/kild/function/v1/functionv1connect"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

// SetArtifactMax bounds a function's compiled code.
var SetArtifactMax = config.NewInt("functions.artifact.max_bytes", 64<<20, config.UnitOf("B"), config.Range(1024, 1<<30), config.GroupOf("Functions"),
	config.Desc("WebAssembly component size", "The largest .wasm component a function may have, uploaded, pulled from a registry or taken from a repository. The runner has a limit of its own (maxArtifactBytes); the lower one counts."))

// SetPrecompiled is a list of digests and not a switch: a .cwasm is native code
// that runs in the process of every project's functions, so an admin has to
// trust each file, and nobody else's upload ever counts.
var SetPrecompiled = config.NewString("functions.wasm.allow_precompiled", "", config.GroupOf("Functions"), config.IsAdvanced(), config.IsDangerous(), config.CheckedBy(checkDigests),
	config.Desc("Trusted precompiled components", "Digests (sha256:…, separated by spaces or commas) of precompiled .cwasm files that f/wasm may run. They are native code outside the sandbox: a bad one can read every function's variables and calls on the server. Add only files you compiled yourself, with f-wasm compile. Empty: none."))

func digests(list string) []string {
	return strings.FieldsFunc(list, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

func checkDigests(list string) error {
	for _, d := range digests(list) {
		if b, err := hex.DecodeString(strings.TrimPrefix(d, "sha256:")); err != nil || len(b) != sha256.Size || !strings.HasPrefix(d, "sha256:") || strings.ToLower(d) != d {
			return fmt.Errorf("%q is not a digest: write sha256: and the 64 lowercase hex digits that sha256sum prints for the .cwasm file", d)
		}
	}
	return nil
}

// trusted are the .cwasm files an admin allows.
func (s *Service) trusted() []string { return digests(SetPrecompiled.Get(s.Config, config.Instance)) }

// mediaWasm is what a WebAssembly component is stored and sent as.
const mediaWasm = "application/wasm"

// chunkBytes is one message of PutArtifact, well below Connect's and gRPC's usual 4 MiB.
const chunkBytes = 256 << 10

// ArtifactStore keeps the components (*registry.Registry).
type ArtifactStore interface {
	PushWasm(ctx context.Context, repo string, body io.Reader, limit int64, title string, native ...string) (registry.Wasm, error)
	PullWasm(ctx context.Context, ref, repo string, limit int64, native ...string) (registry.Wasm, error)
	OpenWasm(ctx context.Context, repo, manifest string) (registry.Wasm, io.ReadCloser, error)
}

// Artifact is a function's code as one WebAssembly component.
type Artifact struct {
	Digest   string `json:"digest" doc:"SHA-256 of the component's bytes: sha256:<64 hex>."`
	Size     int64  `json:"size,omitempty" doc:"Bytes. Set by Kild."`
	Manifest string `json:"manifest" doc:"The OCI manifest that holds it in Kild's registry (repository functions/{id}). Deployments and rollbacks run exactly this one."`
	Name     string `json:"name,omitempty" doc:"The file it came from. Set by Kild."`
}

func artifactOf(w registry.Wasm) *Artifact {
	return &Artifact{Digest: w.Digest, Size: w.Size, Manifest: w.Manifest, Name: w.Title}
}

var errRegistryOff = fmt.Errorf("%w: Kild's image registry is off, and it is where the components of WebAssembly functions are kept: turn on registry.enabled, restart Kild, then try again", store.ErrInvalid)

func artifactRepo(resID string) string { return "functions/" + resID }

// ArtifactLimit is the largest component a runner with caps takes here.
func (s *Service) ArtifactLimit(caps *functionv1.Capabilities) int64 {
	n := int64(SetArtifactMax.Get(s.Config, config.Instance))
	if m := caps.GetMaxBundleBytes(); m > 0 && m < uint64(n) { //nolint:gosec // config range
		n = int64(m) //nolint:gosec // smaller than n
	}
	return n
}

// Upload keeps body as a component of function resID. It is not deployed: the
// spec has to name what is returned.
func (s *Service) Upload(ctx context.Context, caps *functionv1.Capabilities, resID string, body io.Reader, name string) (*Artifact, error) {
	if s.Artifacts == nil {
		return nil, errRegistryOff
	}
	limit := s.ArtifactLimit(caps)
	w, err := s.Artifacts.PushWasm(ctx, artifactRepo(resID), body, limit, name, s.trusted()...)
	if err != nil {
		return nil, s.artifactErr(err, limit)
	}
	return artifactOf(w), nil
}

// artifactErr says what to do about a component that was not kept.
func (s *Service) artifactErr(err error, limit int64) error {
	switch {
	case errors.Is(err, registry.ErrTooLarge):
		return fmt.Errorf("%w: the component is over %d bytes: build it with optimizations and without debug information (wasm-tools strip), or raise functions.artifact.max_bytes and the runner's maxArtifactBytes", store.ErrInvalid, limit)
	case errors.Is(err, registry.ErrNotWasm):
		return fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	return err
}

// OpenArtifact opens function resID's component a; the caller closes it. A
// copy of a function (a preview environment, a copied environment) names the
// original's: it is taken over from that function's repository when it belongs
// to the same project.
func (s *Service) OpenArtifact(ctx context.Context, projectID, resID string, a *Artifact) (*Artifact, io.ReadCloser, error) {
	if s.Artifacts == nil {
		return nil, nil, errRegistryOff
	}
	w, f, err := s.Artifacts.OpenWasm(ctx, artifactRepo(resID), a.Manifest)
	if errors.Is(err, registry.ErrNotFound) {
		if cw, cf, cerr := s.Artifacts.OpenWasm(ctx, compileRepo(resID), a.Manifest); cerr == nil { // a compile of the editor
			w, f, err = cw, cf, nil
		} else if aerr := s.adoptArtifact(ctx, projectID, resID, a); aerr == nil {
			w, f, err = s.Artifacts.OpenWasm(ctx, artifactRepo(resID), a.Manifest)
		} else if !errors.Is(aerr, registry.ErrNotFound) {
			return nil, nil, aerr
		}
	}
	if errors.Is(err, registry.ErrNotFound) {
		return nil, nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	} else if err != nil {
		return nil, nil, err
	}
	if w.Digest != a.Digest {
		_ = f.Close() // read-only
		return nil, nil, fmt.Errorf("%w: artifact.digest is %s, but the manifest %s holds %s: send both as the upload returned them", store.ErrInvalid, a.Digest, a.Manifest, w.Digest)
	}
	return artifactOf(w), f, nil
}

// adoptArtifact copies a into function resID's repository from another
// function of the project whose spec names it.
func (s *Service) adoptArtifact(ctx context.Context, projectID, resID string, a *Artifact) error {
	envs, err := s.Store.ListEnvironments(ctx, projectID)
	if err != nil {
		return err
	}
	for _, e := range envs {
		// shortcut: one query per environment, and only when a copied function first deploys.
		rev, err := s.Store.GetRevision(ctx, e.ID, 0)
		if err != nil {
			return err
		}
		for id, r := range rev.Document.Resources {
			if o := Of(r).Artifact; id == resID || o == nil || o.Manifest != a.Manifest {
				continue
			}
			w, f, err := s.Artifacts.OpenWasm(ctx, artifactRepo(id), a.Manifest)
			if errors.Is(err, registry.ErrNotFound) {
				continue
			} else if err != nil {
				return err
			}
			_, err = s.Artifacts.PushWasm(ctx, artifactRepo(resID), f, w.Size, w.Title, s.trusted()...)
			_ = f.Close() // read-only
			return err
		}
	}
	return registry.ErrNotFound
}

// HandOver gives function to the component r names, which function from has.
// A copy of an environment as it was names one that nobody's settings do any
// more, so adoptArtifact would not find it.
func (s *Service) HandOver(ctx context.Context, projectID, from, to string, r *domain.Resource) error {
	a := Of(r).Artifact
	if a == nil || from == to {
		return nil
	}
	got, f, err := s.OpenArtifact(ctx, projectID, from, a)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only
	_, err = s.Artifacts.PushWasm(ctx, artifactRepo(to), f, got.Size, got.Name, s.trusted()...)
	return err
}

// CheckCode makes sure a runner with caps can take the code of function resID,
// and that it may run the component sp names; it fills in what only Kild knows
// about that one.
func (s *Service) CheckCode(ctx context.Context, caps *functionv1.Capabilities, projectID, resID string, sp *Spec) error {
	if err := checkRunner(caps, sp); err != nil || sp.Artifact == nil {
		return err
	}
	a, v, err := s.Component(ctx, caps, projectID, resID, sp.Artifact)
	if err != nil {
		return err
	}
	if why := v.refusal(); why != "" {
		return fmt.Errorf("%w: %s", store.ErrInvalid, why)
	}
	sp.Artifact = a
	return nil
}

// checkRunner says why a runner with caps cannot take sp's kind of code.
func checkRunner(caps *functionv1.Capabilities, sp *Spec) error {
	fetched := sp.Fetched() && sp.Origin == nil // its code comes with the deployment
	switch {
	case sp.Limits.Fuel > 0 && !caps.GetFuel():
		return fmt.Errorf("%w: this runner does not count fuel, so limits.fuel would not stop anything: set it to 0, or pick f/wasm for this function", store.ErrInvalid)
	case caps.GetArtifacts() && len(sp.Files) > 0 && presets.Of(sp.Preset) == nil:
		return fmt.Errorf("%w: this runner runs WebAssembly, and Kild compiles only %s to it: set spec.preset to the language of these files, upload a compiled .wasm file instead (PUT /v1/functions/{id}/artifact), or pick f/deno, f/workerd or f/source for them", store.ErrInvalid, strings.Join(presets.IDs(), ", "))
	case caps.GetArtifacts() && sp.Artifact == nil && len(sp.Files) == 0 && !fetched:
		return fmt.Errorf("%w: the function has no code yet: write it in one of the languages Kild compiles, upload its .wasm component (PUT /v1/functions/{id}/artifact), or set its source to an OCI reference or a repository", store.ErrInvalid)
	case !caps.GetArtifacts() && sp.Artifact != nil:
		return fmt.Errorf("%w: this runner runs source files, not a WebAssembly component: pick f/wasm for this function, or replace the component with files", store.ErrInvalid)
	case !caps.GetArtifacts() && sp.Source != nil && sp.Source.Kind == SourceOCI:
		return fmt.Errorf("%w: an OCI reference is a source of WebAssembly components, which this runner does not run: pick f/wasm, or set the source to manual, git or build", store.ErrInvalid)
	}
	return nil
}

// putArtifact sends the component m names to a runner that lacks it.
func (s *Service) putArtifact(ctx context.Context, c functionv1connect.FunctionServiceClient, m *functionv1.Manifest, a *Artifact) error {
	_, f, err := s.OpenArtifact(ctx, m.ProjectId, strings.TrimSuffix(unversioned(m.FunctionId), devSuffix), a)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }() // read-only
	return send(ctx, c, m.Artifact, f)
}

type artifactTaker interface {
	PutArtifact(context.Context) *connect.ClientStreamForClient[functionv1.PutArtifactRequest, functionv1.PutArtifactResponse]
}

// send uploads the bytes f reads, which art describes, to a runner.
func send(ctx context.Context, c artifactTaker, art *functionv1.Artifact, f io.Reader) error {
	st := c.PutArtifact(ctx)
	err := st.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Artifact{Artifact: art}})
	buf := make([]byte, chunkBytes)
	for err == nil {
		n, rerr := io.ReadFull(f, buf)
		if n > 0 {
			err = st.Send(&functionv1.PutArtifactRequest{Msg: &functionv1.PutArtifactRequest_Chunk{Chunk: buf[:n]}})
		}
		if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
			break
		}
		if rerr != nil {
			return fmt.Errorf("read the component from where Kild keeps it: %w", rerr) // the unfinished upload is thrown away by the runner
		}
	}
	// Send's own error is only io.EOF when the runner hung up: its answer says why.
	if _, cerr := st.CloseAndReceive(); cerr != nil {
		return connect.NewError(connect.CodeOf(cerr), fmt.Errorf("sending it the component failed: %s", msgOf(cerr)))
	}
	return nil
}

// fetchedArtifact is fetched for a runner that takes components: files are what
// a git or build source read; an oci source pulls.
func (s *Service) fetchedArtifact(ctx context.Context, caps *functionv1.Capabilities, snap *deploy.Snapshot, resID string, files []registry.ImageFile, notes []string) (*domain.Resource, []string, string) {
	out := *Of(snap.Resource)
	src := out.Source
	out.Files, out.Entry = nil, ""
	out.Origin = &Origin{Kind: src.Kind, Repo: src.Repo, Ref: src.Ref, Branch: src.Branch, Commit: snap.CommitSha, Path: src.Path, FetchedAt: time.Now().UTC()}
	limit := s.ArtifactLimit(caps)
	repo := artifactRepo(resID)
	var w registry.Wasm
	var err error
	if src.Kind == SourceOCI {
		w, err = s.Artifacts.PullWasm(registry.InProject(ctx, snap.ProjectID), src.Ref, repo, limit, s.trusted()...)
		out.Origin.Image = w.Source
	} else {
		var f registry.ImageFile
		if f, err = pickWasm(files, src.Entry); err != nil {
			return nil, notes, "The fetched code has no component: " + err.Error() + ", then redeploy."
		}
		w, err = s.Artifacts.PushWasm(ctx, repo, bytes.NewReader(f.Content), limit, f.Path, s.trusted()...)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return nil, notes, fmt.Sprintf("Getting the component %s took longer than functions.source.read_timeout. Check that the registry is reachable, or raise that setting, then redeploy.", src.Ref)
	case err != nil:
		return nil, notes, sentence(invalid(s.artifactErr(err, limit))) + ". Then redeploy."
	}
	out.Artifact = artifactOf(w)
	if err := s.CheckCode(ctx, caps, snap.ProjectID, resID, &out); err != nil {
		return nil, notes, sentence(invalid(err)) + ". Then redeploy."
	}
	return withSpec(snap.Resource, &out, append(notes, fmt.Sprintf("the component is %s (%d bytes)", w.Digest, w.Size)))
}

// pickWasm is the component among fetched files: the one asked for, or the only one.
func pickWasm(files []registry.ImageFile, want string) (registry.ImageFile, error) {
	var found []registry.ImageFile
	var names []string
	for _, f := range files {
		if f.Path == want {
			return f, nil
		}
		if strings.HasSuffix(strings.ToLower(f.Path), ".wasm") {
			found, names = append(found, f), append(names, f.Path)
		}
	}
	if len(names) > 8 {
		names = append(names[:8], fmt.Sprintf("and %d more", len(found)-8))
	}
	switch {
	case want != "" && len(found) > 0:
		return registry.ImageFile{}, fmt.Errorf("the file %s is not there, but %s: fix Settings → Source → Entry", want, strings.Join(names, ", "))
	case len(found) == 1:
		return found[0], nil
	case len(found) == 0:
		return registry.ImageFile{}, errors.New("there is no .wasm file: point Settings → Source → Path at the compiled component, or at a folder with a function in Rust, Go, JavaScript or Python, which Kild compiles (name its main file in Settings → Source → Entry when it has an unusual name). Anything else needs the build source with a Dockerfile")
	}
	return registry.ImageFile{}, fmt.Errorf("there are several components (%s): name the one to run in Settings → Source → Entry", strings.Join(names, ", "))
}
