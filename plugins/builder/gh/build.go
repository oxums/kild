package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
)

func (b *builder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], stream *connect.ServerStream[builderv1.BuildResponse]) error {
	r := req.Msg
	if r.BuildId == "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("build_id is required"))
	}
	if d := b.validate(r); len(d.Errors) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(d.Errors[0].Path+": "+d.Errors[0].Message))
	}
	return b.runs.Build(ctx, r.BuildId, func(ctx context.Context, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
		return b.build(ctx, r, emit)
	}, stream.Send)
}

func (b *builder) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: b.runs.Cancel(req.Msg.BuildId)}), nil
}

// step runs f as one named step with its own StepStarted/StepFinished.
func step(emit func(*builderv1.BuildResponse), id, name string, f func(log func(string)) error) error {
	start := time.Now()
	emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: id, Name: name}}})
	err := f(func(text string) {
		emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: id, Text: text, Stream: "stdout"}}})
	})
	fin := &builderv1.StepFinished{StepId: id, DurationMs: time.Since(start).Milliseconds()}
	if err != nil {
		fin.Error = err.Error()
	}
	emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepFinished{StepFinished: fin}})
	return err
}

// wrap gives a step's error the contract's code unless it is a cancel or has one.
func wrap(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("the build ran out of time (buildTimeoutSeconds or the request's timeout): %w", err))
		}
		return ctx.Err()
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return err
	}
	return connect.NewError(connect.CodeAborted, err)
}

func (b *builder) build(ctx context.Context, r *builderv1.BuildRequest, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
	c := b.cfg.Get()
	o := optionsOf(r.GetPlan(), r.GetOptions())
	git := r.GetSource().GetGit()
	rp, err := parseRepo(git.GetUrl(), c.APIURL)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	gh := b.client(rp, git)
	plat := b.target(r.Platforms)
	args, _ := artifact.SplitArgs(o.Args) // validated

	var wf *workflow
	var run *run
	if err := step(emit, "run", "wait for "+o.Workflow+" on GitHub Actions", func(log func(string)) error {
		w, all, err := gh.findWorkflow(ctx, o.Workflow)
		if err != nil {
			return err
		}
		if w == nil {
			names := make([]string, len(all))
			for i, x := range all {
				names[i] = x.file()
			}
			return fmt.Errorf("%s has no workflow %q (it has %s): set workflow to its file name, e.g. build.yml", rp, o.Workflow, strings.Join(names, ", "))
		}
		wf = w
		run, err = b.waitRun(ctx, gh, w, git.GetCommit(), branchOf(o, git), log)
		if err == nil {
			log(fmt.Sprintf("%s run #%d finished: %s %s", w.file(), run.RunNumber, run.Conclusion, run.HTMLURL))
		}
		return err
	}); err != nil {
		return nil, wrap(ctx, err)
	}
	if run.Conclusion != "success" {
		why := "finished as " + run.Conclusion
		if run.Conclusion == "action_required" {
			why = "is waiting for approval on GitHub (action_required)"
		}
		return &builderv1.BuildResult{Skipped: true, ExternalUrl: run.HTMLURL,
			SkipReason: fmt.Sprintf("%s run #%d for %s %s: there is nothing to deploy. Fix the workflow, then push again or re-run it", wf.file(), run.RunNumber, shortSHA(run.HeadSHA), why)}, nil
	}

	timeout := time.Duration(c.BuildTimeoutSeconds) * time.Second
	if ms := r.GetResources().GetTimeoutMs(); ms > 0 {
		timeout = time.Duration(ms) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir, err := b.scratch("builds")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	var tree *artifact.Tree
	var art *artifactInfo
	if err := step(emit, "artifact", "download the artifact", func(log func(string)) error {
		all, err := gh.artifacts(ctx, run.ID)
		if err != nil {
			return err
		}
		if art, err = pickArtifact(all, o.Artifact, plat.Arch); err != nil {
			return err
		}
		if limit := int64(c.MaxArtifactMB) << 20; art.Size > limit {
			return fmt.Errorf("the artifact %s is %s, more than maxArtifactMB (%d MB): raise the limit or upload a smaller artifact", art.Name, artifact.HumanSize(art.Size), c.MaxArtifactMB)
		}
		log(fmt.Sprintf("downloading %s (%s)", art.Name, artifact.HumanSize(art.Size)))
		zip := filepath.Join(dir, "artifact.zip")
		if err := gh.download(ctx, art, zip, int64(c.MaxArtifactMB)<<20, time.Duration(c.DownloadTimeoutSeconds)*time.Second); err != nil {
			return err
		}
		tree, err = artifact.Unpack(zip, filepath.Join(dir, "files"), b.limits())
		_ = os.Remove(zip)
		return err
	}); err != nil {
		return nil, wrap(ctx, err)
	}

	kind := artifact.ImageArchive(tree.Dir)
	base := o.BaseImage
	if err := step(emit, "inspect", "inspect the executable", func(log func(string)) error {
		if kind != "" {
			log("the artifact is an image archive (" + kind + "): it is pushed as it is")
			return nil
		}
		if o.Executable == "" {
			found := findExecutables(tree.Dir, rp.Name)
			if len(found) == 0 {
				return fmt.Errorf("the artifact %s holds no Linux executable: build for Linux in the workflow, or set executable to the file to run", art.Name)
			}
			o.Executable = found[0]
			log(fmt.Sprintf("executable not set; using %s (set executable to choose another)", o.Executable))
		}
		p := filepath.Join(tree.Dir, filepath.FromSlash(o.Executable))
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			found := findExecutables(tree.Dir, rp.Name)
			return fmt.Errorf("the artifact %s has no file %s (executables in it: %s): fix the executable setting", art.Name, o.Executable, listOr(found, "none"))
		}
		bin, err := artifact.InspectELF(p)
		if err != nil {
			if base != "" {
				log(err.Error() + "; running it anyway on " + base)
				return nil
			}
			return err
		}
		if bin.Arch != plat.Arch {
			return fmt.Errorf("%s is built for %s, but the service runs on %s: build it for %s in the workflow, or upload one artifact per architecture and put {arch} in the artifact setting", o.Executable, bin.Arch, plat, plat.Arch)
		}
		def, how := baseFor(c, bin)
		log(fmt.Sprintf("%s: %s, %s", o.Executable, bin.Arch, how))
		if base == "" {
			base = def
		}
		return nil
	}); err != nil {
		return nil, wrap(ctx, err)
	}

	ref := r.ImageRef
	if ref == "" {
		ref = strings.TrimRight(c.Registry, "/") + "/kild/builds:" + r.BuildId
	}
	host, repoName, tag, err := bk.SplitRef(ref)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	var img *artifact.Image
	if err := step(emit, "image", "assemble and push the image", func(log func(string)) error {
		reg := b.registry()
		target := artifact.Repo{Host: host, Name: repoName}
		var err error
		if kind != "" {
			img, err = reg.PushArchive(ctx, tree.Dir, plat, target, tag, log)
		} else {
			mirror := ""
			if c.BaseViaMirror {
				mirror = c.MirrorPrefix
			}
			img, err = reg.Assemble(ctx, artifact.Spec{Base: base, Mirror: mirror, Platform: plat, Tree: tree, AppDir: c.AppDir,
				Executable: o.Executable, Args: args, Port: portOf(o), Created: run.CreatedAt, Target: target, Tag: tag, TempDir: dir, Log: log,
				Labels: map[string]string{"org.opencontainers.image.source": "https://" + rp.Host + "/" + rp.String(),
					"org.opencontainers.image.revision": run.HeadSHA, "dev.kild.workflow-run": run.HTMLURL}})
		}
		if err == nil {
			log(fmt.Sprintf("pushed %s@%s (%s)", ref, img.Digest, artifact.HumanSize(img.Size)))
		}
		return err
	}); err != nil {
		return nil, wrap(ctx, err)
	}

	plan := proto.Clone(r.GetPlan()).(*builderv1.Plan)
	if plan == nil {
		plan = &builderv1.Plan{}
	}
	plan.Builder, plan.Language = ID, "binary"
	if plan.Options == nil {
		plan.Options = map[string]string{}
	}
	plan.Options["workflow"], plan.Options["artifact"] = wf.file(), art.Name
	if o.Executable != "" {
		plan.Options["executable"] = o.Executable
	}
	if len(plan.Steps) == 0 {
		plan.Steps = steps(wf.file(), art.Name)
	}
	plan.StartCommand, plan.Ports = img.StartCommand(), img.Ports
	return &builderv1.BuildResult{ImageRef: ref, Digest: img.Digest.String(), Platforms: []string{img.Platform}, SizeBytes: uint64(img.Size), //nolint:gosec // sizes are non-negative
		StartCommand: img.StartCommand(), Ports: img.Ports, User: img.User, Plan: plan, ExternalUrl: run.HTMLURL}, nil
}

func listOr(s []string, none string) string {
	if len(s) == 0 {
		return none
	}
	return strings.Join(s, ", ")
}

func portOf(o options) uint32 {
	if p := ports(o); len(p) > 0 {
		return p[0]
	}
	return 0
}

// waitRun finds the workflow run for the commit and polls it until it
// completes. Transient GitHub errors are retried (retryLimit in a row).
func (b *builder) waitRun(ctx context.Context, gh *client, wf *workflow, sha, branch string, log func(string)) (*run, error) {
	c := b.cfg.Get()
	poll := time.Duration(c.PollIntervalSeconds) * time.Second
	start := time.Now()
	appear, timeout := time.Duration(c.RunAppearSeconds)*time.Second, time.Duration(c.WaitTimeoutSeconds)*time.Second
	q := url.Values{}
	if sha != "" {
		q.Set("head_sha", sha)
	}
	if branch != "" {
		q.Set("branch", branch)
	}
	var cur *run
	last, fails := "", 0
	for {
		var err error
		if cur == nil {
			var rs []run
			if rs, err = gh.runs(ctx, wf.ID, q); err == nil && len(rs) > 0 {
				cur = &rs[0]
			}
		} else {
			var r *run
			if r, err = gh.run(ctx, cur.ID); err == nil {
				cur = r
			}
		}
		switch {
		case err != nil && (isStatus(err, http.StatusUnauthorized) || isStatus(err, http.StatusNotFound) || ctx.Err() != nil):
			return nil, err
		case err != nil:
			fails++
			if fails > c.RetryLimit {
				return nil, fmt.Errorf("%w (failed %d times in a row; retryLimit is %d)", err, fails, c.RetryLimit)
			}
			log(fmt.Sprintf("GitHub request failed, retrying: %v", err))
		default:
			fails = 0
		}
		if cur != nil && cur.Status == "completed" {
			return cur, nil
		}
		msg := fmt.Sprintf("Waiting for %s to start for %s…", wf.file(), shortSHA(sha))
		if cur != nil {
			msg = fmt.Sprintf("Waiting for %s run #%d on %s… (%s) %s", wf.file(), cur.RunNumber, shortSHA(cur.HeadSHA), cur.Status, cur.HTMLURL)
		}
		if msg != last {
			log(msg)
			last = msg
		}
		waited := time.Since(start)
		if cur == nil && waited > appear {
			on := ""
			if branch != "" {
				on = " on " + branch
			}
			return nil, fmt.Errorf("no %s run for commit %s%s appeared within %s: check the workflow's on: triggers include this branch and that the commit was pushed, or raise runAppearSeconds", wf.file(), shortSHA(sha), on, appear)
		}
		if waited > timeout && cur == nil {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("no %s run for commit %s started within %s: raise waitTimeoutSeconds", wf.file(), shortSHA(sha), timeout))
		}
		if waited > timeout {
			return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s run #%d is still %s after %s: check it at %s, or raise waitTimeoutSeconds", wf.file(), cur.RunNumber, cur.Status, timeout, cur.HTMLURL))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
}
