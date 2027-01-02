package deploy

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/build"
	"github.com/lu2000luk/kild/core/buildhost"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// NextBuild is where the next build of something would run.
type NextBuild struct {
	buildnodes.Choice
	Architecture string               // that its image is for
	Own          bool                 // the service itself chose the list
	Inherited    buildnodes.BuildList // what it has without a choice of its own
	Set          config.Resolved      // else the setting that did
	NoBuild      string               // why there is no build to choose a machine for
	// On is what would become of it on each machine, by id, if somebody chose that one (BuildFor.Each).
	On map[string]buildnodes.Choice
}

// BuildFor is what a build is asked about. Without a Service it is one that could
// be anybody's in Workspace, for the server's own processor.
type BuildFor struct {
	Workspace string
	Env       *domain.Environment
	Doc       *domain.Document
	Service   string
	Draft     *buildnodes.BuildList // by this list, and not by the one it has
	Each      bool                  // look at every machine for itself too
}

// Next says where a build would run if it started now, and why. Nothing is started or kept.
func (e *Engine) Next(ctx context.Context, f BuildFor) (*NextBuild, error) {
	lists := e.builders.Lists()
	if lists == nil {
		return nil, errors.New("builds run on this server only: it has no data directory")
	}
	in := build.IsolatedBuild{Chain: config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeWorkspace, ID: f.Workspace}}, Log: func(string) {}}
	out := &NextBuild{Architecture: runtime.GOARCH}
	req := &builderv1.BuildRequest{Cache: &buildcachev1.CacheDescriptors{}}
	snap, builder := &Snapshot{}, ""
	if f.Env == nil {
		for _, c := range e.comps.List() {
			if builder == "" && slices.Contains(buildhost.Builders, c.Component) {
				builder = c.ID
			}
		}
	} else {
		r := f.Doc.Resources[f.Service]
		snap = &Snapshot{Resource: r, ProjectID: f.Env.ProjectID, Architecture: e.Architecture(r, f.Env.ProjectID, f.Env.ID)}
		sp := specOf(r)
		if sp.Source.Repo != "" {
			snap.Repo = strings.TrimPrefix(strings.TrimPrefix(sp.Source.Repo, "https://"), "http://")
		}
		out.Architecture = archOf(snap)
		in.Project, in.Environment, in.Service, in.List = f.Env.ProjectID, f.Env.ID, f.Service, sp.Config.BuildList
		in.Chain = append(e.chain(in.Project, in.Environment), in.Chain[1])
		if ci, ok := ciBuilders[sp.Config.Builder]; ok {
			out.NoBuild = ci.title + " builds this service, on its own machines"
		} else if sp.Source.Image != "" && sp.Source.Repo == "" {
			out.NoBuild = "This service runs an image, so nothing is built"
		}
		var err error
		if snap.Bindings, err = e.bindings(ctx, in.Chain, f.Doc, r); err != nil {
			return nil, err
		}
		builder = e.namedBuilder(ctx, snap, snap.Bindings[KindBuilder], sp.Config.Builder)
		builder, _ = e.dockerfileBuilder(ctx, snap, builder, sp.Config.Builder == "dockerfile" || sp.Config.DockerfileInline != "")
		if _, forge := e.builds(builder); forge != "" {
			out.NoBuild = forge + " builds this service, on its own machines"
		}
		if on, _ := e.UsesCache(r, in.Project, in.Environment); !on {
			req.Cache.Disabled = true
		}
		own, err := OwnCaches(ctx, e.st, in.Environment)
		if err != nil {
			return nil, err
		}
		req.Cache.Fresh = own[in.Service].Key != "" && !own[in.Service].Built
		if e.untrusted != nil {
			if in.Untrusted, err = e.untrusted(ctx, e.st, in.Environment); err != nil {
				return nil, err
			}
		}
	}
	all, err := lists.All(ctx, f.Workspace)
	if err != nil {
		return nil, err
	}
	var l buildnodes.BuildList
	l, out.Set, out.Own = buildnodes.Pick(e.cfg, all, in.Chain, in.List)
	out.Inherited, _, _ = buildnodes.Pick(e.cfg, all, in.Chain, "")
	if f.Draft != nil {
		l = *f.Draft
	}
	if out.List = l; out.NoBuild != "" {
		return out, nil
	}
	req.ImageRef, req.Platforms = e.imageRepo(snap)+"/next", []string{"linux/" + out.Architecture}
	j := e.buildJob(ctx, in, builder, nil, req, nil)
	if out.Choice = e.builders.Choice(ctx, j, &l); f.Each {
		out.On = e.builders.Each(ctx, j)
	}
	return out, nil
}

// BuildTime is how long the last build of a service took on a machine.
type BuildTime struct {
	Node     string
	Emulated bool
	Took     time.Duration
	At       time.Time
}

// BuildTimes are the last builds of a service for a processor, one for each
// machine, the newest first. Only builds that took at least one step anew say
// anything about a machine.
func BuildTimes(project, service, arch string) (out []BuildTime) {
	if BuildsOf == nil {
		return nil
	}
	for _, b := range BuildsOf(project, service) {
		if b.Node == "" || b.Architecture != arch || b.Cached >= b.Steps || slices.ContainsFunc(out, func(t BuildTime) bool { return t.Node == b.Node }) {
			continue
		}
		out = append(out, BuildTime{b.Node, b.Emulated, b.Duration, b.Started})
	}
	return out
}
