package build

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/gen/kild/builder/v1/builderv1connect"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	"github.com/lu2000luk/kild/gen/kild/source/v1/sourcev1connect"
)

// Host is the part of the component host builds use.
type Host interface {
	List() []component.Snapshot
	Conn(id string) (component.Conn, error)
}

// SourceClient connects to a source provider instance.
func SourceClient(h Host, id string) (sourcev1connect.SourceServiceClient, error) {
	c, err := h.Conn(id)
	if err != nil {
		return nil, err
	}
	return sourcev1connect.NewSourceServiceClient(c.HTTPClient, c.BaseURL), nil
}

// BuilderClient connects to a builder instance.
func BuilderClient(h Host, id string) (builderv1connect.BuilderServiceClient, error) {
	c, err := h.Conn(id)
	if err != nil {
		return nil, err
	}
	return builderv1connect.NewBuilderServiceClient(c.HTTPClient, c.BaseURL), nil
}

// Instances lists serving instances of a kind, real components before fakes.
func Instances(h Host, kind string) []component.Snapshot {
	var out []component.Snapshot
	for _, s := range h.List() {
		if s.Kind == kind && s.State == component.StateServing {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return !isFake(out[i].Component) && isFake(out[j].Component) })
	return out
}

func isFake(component string) bool { return strings.HasSuffix(component, "/fake") }

// ResolveSource turns a service's repository into a builder source: an
// upload provider's archive, a forge's repository with fresh single-repo
// clone credentials, or (when no provider knows it) an anonymous https clone,
// which works for public repositories.
func ResolveSource(ctx context.Context, h Host, repo, ref, commit string) (*builderv1.Source, []string, error) {
	var notes []string
	for _, inst := range Instances(h, "source") {
		src, err := SourceClient(h, inst.ID)
		if err != nil {
			continue
		}
		v, err := src.Validate(ctx, connect.NewRequest(&sourcev1.ValidateRequest{Repository: repo, Ref: ref}))
		if err != nil || len(v.Msg.Diagnostics.GetErrors()) > 0 {
			continue
		}
		caps, err := src.GetCapabilities(ctx, connect.NewRequest(&sourcev1.GetCapabilitiesRequest{}))
		if err != nil {
			continue
		}
		creds, err := src.IssueCloneCredentials(ctx, connect.NewRequest(&sourcev1.IssueCloneCredentialsRequest{Repository: repo}))
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s knows %s but issued no clone credentials: %s", inst.Name, repo, connectMessage(err)))
			continue
		}
		if caps.Msg.Capabilities.GetUploads() {
			u := creds.Msg.CloneUrl
			i := strings.LastIndex(u, "/")
			digest := strings.TrimSuffix(u[i+1:], ".tar.gz") // the newest upload's archive is named by its digest
			if commit != "" {
				digest = commit
				creds.Msg.CloneUrl = u[:i+1] + commit + ".tar.gz"
			}
			return &builderv1.Source{Kind: &builderv1.Source_Archive{Archive: &builderv1.ArchiveSource{Url: creds.Msg.CloneUrl, Digest: "sha256:" + digest}}}, notes, nil
		}
		return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: creds.Msg.CloneUrl, Ref: ref, Commit: commit,
			Username: creds.Msg.Username, Password: creds.Msg.Password, SshPrivateKey: creds.Msg.SshPrivateKey, SshKnownHosts: creds.Msg.SshKnownHosts}}}, notes, nil
	}
	url := strings.TrimSuffix(repo, "/")
	if !strings.Contains(url, "://") {
		if strings.Count(url, "/") < 2 {
			return nil, notes, fmt.Errorf("no source provider knows %q. Connect GitHub (Settings → Components → g/github), upload the source, or give a full URL like github.com/owner/name", repo)
		}
		url = "https://" + url
	}
	if !strings.HasSuffix(url, ".git") {
		url += ".git"
	}
	notes = append(notes, "no source provider knows this repository: cloning it anonymously, which works for public repositories only")
	return &builderv1.Source{Kind: &builderv1.Source_Git{Git: &builderv1.GitSource{Url: url, Ref: ref, Commit: commit}}}, notes, nil
}

func connectMessage(err error) string {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Message()
	}
	return err.Error()
}

// DetectInput is what the dashboard knows before the first build.
type DetectInput struct {
	Repo           string            `json:"repo" doc:"github.com/owner/name, a clone URL, or an upload name." minLength:"1"`
	Branch         string            `json:"branch,omitempty" doc:"Empty: the default branch."`
	Commit         string            `json:"commit,omitempty"`
	RootDirectory  string            `json:"rootDirectory,omitempty"`
	DockerfilePath string            `json:"dockerfilePath,omitempty"`
	Builder        string            `json:"builder,omitempty" enum:"auto,dockerfile,buildpacks,railpack,static,actions,nixpacks" doc:"The service's builder setting. Default auto: a Dockerfile if there is one, else Nixpacks when a nixpacks.toml is there, else Railpack. actions: b/gh (a GitHub Actions artifact). nixpacks: b/nixpacks."`
	Options        map[string]string `json:"options,omitempty" doc:"The service's builder options (BuildRequest.options; b/gh: workflow, artifact, executable)."`
}

// Attempt is one builder's answer.
type Attempt struct {
	Builder string `json:"builder" doc:"Component id, e.g. b/dockerfile."`
	Matched bool   `json:"matched"`
	Error   string `json:"error,omitempty"`
}

// DetectResult is the plan shown before the first build.
type DetectResult struct {
	Matched  bool            `json:"matched" doc:"False: no builder fits; see attempts and notes."`
	Builder  string          `json:"builder,omitempty" doc:"Component id of the builder that fits."`
	Instance string          `json:"instance,omitempty" doc:"Its component instance."`
	Plan     *builderv1.Plan `json:"plan,omitempty"`
	// What to save in the service's builderOptions: the options given, with the builder's proposals filling the rest.
	BuilderOptions map[string]string `json:"builderOptions,omitempty"`
	Attempts       []Attempt         `json:"attempts"`
	Notes          []string          `json:"notes,omitempty"`
	Source         *builderv1.Source `json:"-"`
}

// builderOrder is which builder components a setting tries, in order (docs/07: a Dockerfile wins, else Railpack).
func builderOrder(setting string) []string {
	switch setting {
	case "dockerfile":
		return []string{"b/dockerfile"}
	case "buildpacks", "railpack", "static":
		return []string{"b/railpack"}
	case "actions":
		return []string{"b/gh"}
	case "gitlab":
		return []string{"b/gl"}
	case "forgejo":
		return []string{"b/fj"}
	case "nixpacks":
		return []string{"b/nixpacks"}
	}
	return []string{"b/dockerfile", "b/nixpacks", "b/railpack"} // b/nixpacks matches only with a nixpacks.toml
}

// Detect asks the builders, in order, which fits the source and what it would build.
func Detect(ctx context.Context, h Host, in DetectInput) (*DetectResult, error) {
	ref := ""
	if in.Branch != "" {
		ref = "refs/heads/" + in.Branch
	}
	src, notes, err := ResolveSource(ctx, h, in.Repo, ref, in.Commit)
	if err != nil {
		return nil, err
	}
	src.RootDir, src.ConfigPath = strings.Trim(in.RootDirectory, "/"), in.DockerfilePath
	res := &DetectResult{Notes: notes, Attempts: []Attempt{}, Source: src}
	builders := Instances(h, "builder")
	var order []component.Snapshot
	for _, want := range builderOrder(in.Builder) {
		for _, b := range builders {
			if b.Component == want {
				order = append(order, b)
				break
			}
		}
	}
	if len(order) == 0 && len(builders) > 0 { // dev mode: only b/fake
		order = builders[:1]
		res.Notes = append(res.Notes, fmt.Sprintf("no %s instance is running: asking %s", strings.Join(builderOrder(in.Builder), " or "), builders[0].Component))
	}
	if len(order) == 0 {
		return nil, errors.New("no builder is running. Add a b/dockerfile or b/railpack instance in Settings → Components")
	}
	for _, b := range order {
		c, err := BuilderClient(h, b.ID)
		if err != nil {
			res.Attempts = append(res.Attempts, Attempt{Builder: b.Component, Error: err.Error()})
			continue
		}
		s := src
		if b.Component == "b/railpack" {
			s = &builderv1.Source{Kind: src.Kind, RootDir: src.RootDir} // a Dockerfile path means nothing to Railpack
		}
		opts := in.Options
		if b.Component == "b/nixpacks" && in.Builder == "nixpacks" {
			opts = maps.Clone(opts)
			if opts == nil {
				opts = map[string]string{}
			}
			opts["nixpacks"] = "explicit" // asked for: match without a nixpacks.toml
		}
		d, err := c.Detect(ctx, connect.NewRequest(&builderv1.DetectRequest{Source: s, Options: opts}))
		if err != nil {
			res.Attempts = append(res.Attempts, Attempt{Builder: b.Component, Error: connectMessage(err)})
			continue
		}
		res.Attempts = append(res.Attempts, Attempt{Builder: b.Component, Matched: d.Msg.Matched})
		if d.Msg.Matched {
			res.Matched, res.Builder, res.Instance, res.Plan = true, b.Component, b.ID, d.Msg.Plan
			res.BuilderOptions = PlanOptions(in.Options, d.Msg.Plan)
			return res, nil
		}
		if d.Msg.Plan != nil && res.Plan == nil {
			res.Plan = d.Msg.Plan // keep the first non-matching plan's warnings
		}
	}
	return res, nil
}

// PlanOptions is the service's builder options with a Detect plan's proposals
// filling the keys it leaves empty: what the service sets always wins.
func PlanOptions(given map[string]string, plan *builderv1.Plan) map[string]string {
	out := map[string]string{}
	for k, v := range plan.GetOptions() {
		out[k] = v
	}
	for k, v := range given {
		if v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
