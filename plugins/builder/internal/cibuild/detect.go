package cibuild

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
)

// Detect reads the newest successful CI runs of the branch, proposes the job
// or workflow that kept artifacts and the executable in them. Anything that
// makes the builder unusable is matched=false with a warning saying why.
func (b *Builder) Detect(ctx context.Context, req *connect.Request[builderv1.DetectRequest]) (*connect.Response[builderv1.DetectResponse], error) {
	no := func(format string, a ...any) (*connect.Response[builderv1.DetectResponse], error) {
		return connect.NewResponse(&builderv1.DetectResponse{Matched: false, Plan: &builderv1.Plan{Builder: b.d.ID, Warnings: []string{fmt.Sprintf(format, a...)}}}), nil
	}
	c := b.cfg.Get()
	git := req.Msg.GetSource().GetGit()
	if git == nil {
		return no("%s needs a git source on %s: it deploys what %s built for a commit", b.d.ID, b.d.Forge, b.d.CI)
	}
	plan := &builderv1.Plan{Builder: b.d.ID, Language: "binary", Options: map[string]string{}}
	warn := func(format string, a ...any) { plan.Warnings = append(plan.Warnings, fmt.Sprintf(format, a...)) }
	f, err := b.d.Connect(ctx, c, git, func(s string) { warn("%s", s) })
	if err != nil {
		return no("%v", err)
	}
	o := b.optionsOf(nil, req.Msg.GetOptions())
	arch := b.target(nil).Arch
	q := Query{SHA: git.GetCommit(), Branch: branchOf(o, git), Arch: arch}
	latest, err := f.Latest(ctx, q)
	if err != nil {
		return no("%v", err)
	}
	names := make([]string, 0, len(latest))
	for n := range latest {
		names = append(names, n)
	}
	slices.Sort(names)
	name := o.Name
	switch {
	case name != "":
	case len(names) == 0:
		warn("no successful %s run kept artifacts yet: set %s, and the first deployment waits for a run", b.d.CI, b.d.Name)
	default:
		name = names[0]
		for _, n := range names {
			if l := strings.ToLower(n); strings.Contains(l, "build") || strings.Contains(l, "release") || hasArch(l, arch) {
				name = n
				break
			}
		}
		if len(names) > 1 {
			warn("several of the last runs kept artifacts (%s); proposing %s: change %s if another one builds the app", strings.Join(names, ", "), name, b.d.Name)
		}
	}
	exe := o.Executable
	if r := latest[strings.ReplaceAll(name, "{arch}", arch)]; r != nil && exe == "" {
		exe = b.propose(ctx, f, r, Query{Name: name, Arch: arch, Artifact: strings.ReplaceAll(o.Artifact, "{arch}", arch)}, warn)
	}
	if name != "" {
		if strings.Contains(name, arch) {
			name = strings.ReplaceAll(name, arch, "{arch}") // one job or workflow per architecture
		}
		plan.Options[b.d.Name] = name
	}
	if exe != "" {
		plan.Options["executable"] = exe
	}
	args, _ := artifact.SplitArgs(o.Args)
	plan.Steps = b.steps(name)
	if exe != "" {
		plan.StartCommand = artifact.ShellJoin(append([]string{path.Join(c.AppDir, exe)}, args...))
	}
	plan.Ports = ports(o)
	if len(plan.Ports) == 0 {
		warn("no port set: Kild uses the PORT variable or the service's port setting")
	}
	return connect.NewResponse(&builderv1.DetectResponse{Matched: true, Plan: plan}), nil
}

// propose downloads a run's artifacts (up to detectDownloadMB) to find the executable.
func (b *Builder) propose(ctx context.Context, f Forge, r *Run, q Query, warn func(string, ...any)) string {
	c := b.cfg.Get()
	if c.DetectDownloadMB == 0 {
		return ""
	}
	all, err := f.Artifacts(ctx, r, q)
	if err != nil {
		warn("could not list the artifacts of %s: %v", r.Label, err)
		return ""
	}
	a, err := pick(all, q.Artifact, b.d.CI, r.Label)
	if err != nil {
		warn("%v", err)
		return ""
	}
	if a.Size > int64(c.DetectDownloadMB)<<20 {
		warn("the artifacts of %s are %s, more than detectDownloadMB: set executable yourself, or the first build picks one", r.Label, artifact.HumanSize(a.Size))
		return ""
	}
	dir, err := b.scratch("detect")
	if err != nil {
		warn("%v", err)
		return ""
	}
	defer func() { _ = os.RemoveAll(dir) }()
	zip := filepath.Join(dir, "a.zip")
	dctx, cancel := context.WithTimeout(ctx, time.Duration(c.DownloadTimeoutSeconds)*time.Second)
	defer cancel()
	if _, err := f.Download(dctx, a, zip, int64(c.DetectDownloadMB)<<20); err != nil {
		warn("%v", err)
		return ""
	}
	tree, err := artifact.Unpack(zip, filepath.Join(dir, "files"), b.limits())
	if err != nil {
		warn("%v", err)
		return ""
	}
	if k := artifact.ImageArchive(tree.Dir); k != "" {
		warn("the artifacts of %s are an image archive (%s): it is deployed as it is, and executable, args and baseImage do not apply", r.Label, k)
		return ""
	}
	found := findExecutables(tree.Dir, f.Repo())
	if len(found) == 0 {
		warn("the artifacts of %s hold no Linux executable: build for Linux in CI, or set executable", r.Label)
		return ""
	}
	if len(found) > 1 {
		warn("the artifacts hold %d executables (%s); proposing %s", len(found), strings.Join(found, ", "), found[0])
	}
	return found[0]
}
