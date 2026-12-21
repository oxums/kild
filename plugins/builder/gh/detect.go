package gh

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
)

// Detect checks the workflow exists, uploads an artifact and has a recent
// successful run, and proposes workflow, artifact and executable in
// Plan.options. Anything that makes b/gh unusable is matched=false with a
// warning saying why.
func (b *builder) Detect(ctx context.Context, req *connect.Request[builderv1.DetectRequest]) (*connect.Response[builderv1.DetectResponse], error) {
	no := func(format string, a ...any) (*connect.Response[builderv1.DetectResponse], error) {
		return connect.NewResponse(&builderv1.DetectResponse{Matched: false, Plan: &builderv1.Plan{Builder: ID, Warnings: []string{fmt.Sprintf(format, a...)}}}), nil
	}
	c := b.cfg.Get()
	git := req.Msg.GetSource().GetGit()
	if git == nil {
		return no("b/gh needs a git source on GitHub: it deploys what GitHub Actions built for a commit")
	}
	rp, err := parseRepo(git.GetUrl(), c.APIURL)
	if err != nil {
		return no("%v", err)
	}
	gh := b.client(rp, git)
	o := optionsOf(nil, req.Msg.GetOptions())
	plan := &builderv1.Plan{Builder: ID, Language: "binary", Options: map[string]string{}}
	warn := func(format string, a ...any) { plan.Warnings = append(plan.Warnings, fmt.Sprintf(format, a...)) }
	ref := git.GetCommit()
	if ref == "" {
		ref = git.GetRef()
	}

	all, err := gh.workflows(ctx)
	if err != nil {
		return no("%s is not a GitHub repository Kild can read: %v", rp, err)
	}
	var wf *workflow
	if o.Workflow != "" {
		for i, w := range all {
			if w.file() == o.Workflow || w.Path == o.Workflow || strings.EqualFold(w.Name, o.Workflow) {
				wf = &all[i]
			}
		}
		if wf == nil {
			return no("%s has no workflow %q (it has %s): set workflow to one of them", rp, o.Workflow, listOr(files(all), "none"))
		}
		if body, err := gh.file(ctx, wf.Path, ref); err == nil && !uploads(body) {
			warn("%s has no actions/upload-artifact step: Kild can only deploy what the workflow uploads", wf.Path)
		}
	} else {
		var found []*workflow
		for i := range all {
			if len(found) >= c.DetectWorkflows {
				break
			}
			if all[i].State != "" && all[i].State != "active" {
				continue
			}
			if body, err := gh.file(ctx, all[i].Path, ref); err == nil && uploads(body) {
				found = append(found, &all[i])
			}
		}
		if len(found) == 0 {
			return no("no workflow in %s uploads an artifact: add an actions/upload-artifact step that uploads the built executable", rp)
		}
		wf = found[0]
		for _, w := range found {
			if n := strings.ToLower(w.file()); strings.Contains(n, "build") || strings.Contains(n, "release") {
				wf = w
				break
			}
		}
		if len(found) > 1 {
			warn("several workflows upload artifacts (%s); proposing %s: change workflow if another one builds the app", listOr(filesOf(found), ""), wf.file())
		}
	}
	plan.Options["workflow"] = wf.file()
	if wf.State != "" && wf.State != "active" {
		warn("%s is %s on GitHub: enable it, or it will never run", wf.file(), wf.State)
	}

	art := o.Artifact
	exe := o.Executable
	q := url.Values{"status": {"success"}}
	if br := branchOf(o, git); br != "" {
		q.Set("branch", br)
	}
	rs, err := gh.runs(ctx, wf.ID, q)
	switch {
	case err != nil:
		warn("could not read %s's runs: %v", wf.file(), err)
	case len(rs) == 0:
		warn("%s has no successful run yet%s: the first deployment waits for one", wf.file(), onBranch(q.Get("branch")))
	default:
		if age := time.Since(rs[0].CreatedAt); age > 30*24*time.Hour {
			warn("%s's last successful run is %d days old: its artifacts may have expired", wf.file(), int(age.Hours()/24))
		}
		art, exe = b.propose(ctx, gh, &rs[0], o, warn)
	}
	if art != "" {
		plan.Options["artifact"] = art
	}
	if exe != "" {
		plan.Options["executable"] = exe
	}
	args, _ := artifact.SplitArgs(o.Args)
	plan.Steps = steps(wf.file(), art)
	plan.StartCommand = startCommand(c.AppDir, exe, args)
	plan.Ports = ports(o)
	if len(plan.Ports) == 0 {
		warn("no port set: Kild uses the PORT variable or the service's port setting")
	}
	return connect.NewResponse(&builderv1.DetectResponse{Matched: true, Plan: plan}), nil
}

func files(ws []workflow) []string {
	out := make([]string, len(ws))
	for i := range ws {
		out[i] = ws[i].file()
	}
	return out
}

func filesOf(ws []*workflow) []string {
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = w.file()
	}
	return out
}

func onBranch(br string) string {
	if br == "" {
		return ""
	}
	return " on " + br
}

// uploads reports whether a workflow file uploads an artifact.
func uploads(body []byte) bool { return strings.Contains(string(body), "upload-artifact") }

// propose picks the artifact and executable from a successful run.
func (b *builder) propose(ctx context.Context, gh *client, r *run, o options, warn func(string, ...any)) (string, string) {
	c := b.cfg.Get()
	arch := b.target(nil).Arch
	all, err := gh.artifacts(ctx, r.ID)
	if err != nil {
		warn("could not list the artifacts of run #%d: %v", r.RunNumber, err)
		return o.Artifact, o.Executable
	}
	name := o.Artifact
	var pick *artifactInfo
	if name != "" {
		if pick, err = pickArtifact(all, name, arch); err != nil {
			warn("%v", err)
			return name, o.Executable
		}
	} else {
		var live []*artifactInfo
		for i := range all {
			if !all[i].Expired {
				live = append(live, &all[i])
			}
		}
		if len(live) == 0 {
			warn("run #%d kept no artifacts (they may have expired): the next successful run will", r.RunNumber)
			return "", o.Executable
		}
		pick = live[0]
		for _, a := range live {
			if hasArch(a.Name, arch) {
				pick = a
				break
			}
		}
		name = pick.Name
		if strings.Contains(name, arch) {
			name = strings.ReplaceAll(name, arch, "{arch}") // per-architecture artifacts
		}
		if len(live) > 1 {
			names := make([]string, len(live))
			for i, a := range live {
				names[i] = a.Name
			}
			warn("run #%d uploaded %d artifacts (%s); proposing %s", r.RunNumber, len(live), strings.Join(names, ", "), name)
		}
	}
	if o.Executable != "" || c.DetectDownloadMB == 0 {
		return name, o.Executable
	}
	if pick.Size > int64(c.DetectDownloadMB)<<20 {
		warn("the artifact %s is %s, more than detectDownloadMB: set executable yourself, or the first build picks one", pick.Name, artifact.HumanSize(pick.Size))
		return name, ""
	}
	dir, err := b.scratch("detect")
	if err != nil {
		warn("%v", err)
		return name, ""
	}
	defer func() { _ = os.RemoveAll(dir) }()
	zip := filepath.Join(dir, "a.zip")
	if err := gh.download(ctx, pick, zip, int64(c.DetectDownloadMB)<<20, time.Duration(c.DownloadTimeoutSeconds)*time.Second); err != nil {
		warn("%v", err)
		return name, ""
	}
	tree, err := artifact.Unpack(zip, filepath.Join(dir, "files"), b.limits())
	if err != nil {
		warn("%v", err)
		return name, ""
	}
	if k := artifact.ImageArchive(tree.Dir); k != "" {
		warn("the artifact %s is an image archive (%s): it is deployed as it is, and executable, args and baseImage do not apply", pick.Name, k)
		return name, ""
	}
	found := findExecutables(tree.Dir, gh.repo.Name)
	if len(found) == 0 {
		warn("the artifact %s holds no Linux executable: build for Linux in the workflow, or set executable", pick.Name)
		return name, ""
	}
	if len(found) > 1 {
		warn("the artifact holds %d executables (%s); proposing %s", len(found), strings.Join(found, ", "), found[0])
	}
	if bin, err := artifact.InspectELF(filepath.Join(tree.Dir, filepath.FromSlash(found[0]))); err == nil && bin.Arch != arch {
		warn("%s is built for %s, but services here run on %s: build for %s or upload one artifact per architecture", found[0], bin.Arch, arch, arch)
	}
	return name, found[0]
}

func hasArch(name, arch string) bool {
	n := strings.ToLower(name)
	for _, v := range archVariants[arch] {
		if strings.Contains(n, v) {
			return true
		}
	}
	return false
}
