package cibuild

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/logmark"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	"github.com/lu2000luk/kild/plugins/builder/internal/artifact"
	"github.com/lu2000luk/kild/plugins/builder/internal/bk"
	"github.com/lu2000luk/kild/plugins/builder/internal/runs"
)

func (b *Builder) Build(ctx context.Context, req *connect.Request[builderv1.BuildRequest], stream *connect.ServerStream[builderv1.BuildResponse]) error {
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

func (b *Builder) Cancel(_ context.Context, req *connect.Request[builderv1.CancelRequest]) (*connect.Response[builderv1.CancelResponse], error) {
	return connect.NewResponse(&builderv1.CancelResponse{Cancelled: b.runs.Cancel(req.Msg.BuildId)}), nil
}

func logEvent(id, text string) *builderv1.BuildResponse {
	return &builderv1.BuildResponse{Event: &builderv1.BuildResponse_Log{Log: &builderv1.BuildLog{StepId: id, Text: text, Stream: "stdout"}}}
}

// step runs f as one named step with its own StepStarted/StepFinished.
func step(emit func(*builderv1.BuildResponse), id, name string, f func(log func(string)) error) error {
	start := time.Now()
	emit(&builderv1.BuildResponse{Event: &builderv1.BuildResponse_StepStarted{StepStarted: &builderv1.StepStarted{StepId: id, Name: name}}})
	err := f(func(text string) { emit(logEvent(id, text)) })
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

func (b *Builder) build(ctx context.Context, r *builderv1.BuildRequest, emit func(*builderv1.BuildResponse)) (*builderv1.BuildResult, error) {
	c := b.cfg.Get()
	o := b.optionsOf(r.GetPlan(), r.GetOptions())
	git := r.GetSource().GetGit()
	plat := b.target(r.Platforms)
	args, _ := artifact.SplitArgs(o.Args) // validated
	q := Query{SHA: git.GetCommit(), Branch: branchOf(o, git), Name: strings.ReplaceAll(o.Name, "{arch}", plat.Arch), Arch: plat.Arch,
		Artifact: strings.ReplaceAll(o.Artifact, "{arch}", plat.Arch)}

	var f Forge
	var run *Run
	if err := step(emit, "run", "wait for "+q.Name+" on "+b.d.CI, func(log func(string)) error {
		var err error
		if f, err = b.d.Connect(ctx, c, git, log); err != nil {
			return err
		}
		run, err = b.wait(ctx, f, q, log)
		if err == nil {
			log(logmark.CI(run.Label, run.Status, run.URL, run.JobURL))
		}
		return err
	}); err != nil {
		if ctx.Err() != nil && !errors.Is(context.Cause(ctx), runs.ErrCutOff) && run != nil && run.State == Waiting && c.CancelOnAbort {
			b.cancelRemote(f, run, emit)
		}
		return nil, wrap(ctx, err)
	}
	skip := func(why string) (*builderv1.BuildResult, error) {
		return &builderv1.BuildResult{Skipped: true, ExternalUrl: run.URL,
			SkipReason: fmt.Sprintf("%s for %s %s", run.Label, ShortSHA(run.SHA), why)}, nil
	}
	if run.State == Done {
		return skip(run.Why)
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
	var art *Artifact
	expired := ""
	if err := step(emit, "artifact", "download the artifacts", func(log func(string)) error {
		all, err := f.Artifacts(ctx, run, q)
		if err == nil {
			art, err = pick(all, q.Artifact, b.d.CI, run.Label)
		}
		if errors.Is(err, ErrExpired) {
			expired = err.Error()
			log(expired)
			return nil
		}
		if err != nil {
			return err
		}
		if limit := int64(c.MaxArtifactMB) << 20; art.Size > limit {
			return fmt.Errorf("the artifacts %s are %s, more than maxArtifactMB (%d MB): raise the limit or keep less in them", art.Name, artifact.HumanSize(art.Size), c.MaxArtifactMB)
		}
		log(fmt.Sprintf("downloading %s (%s)", art.Name, artifact.HumanSize(art.Size)))
		zip := filepath.Join(dir, "artifact.zip")
		dctx, dcancel := context.WithTimeout(ctx, time.Duration(c.DownloadTimeoutSeconds)*time.Second)
		sum, err := f.Download(dctx, art, zip, int64(c.MaxArtifactMB)<<20)
		dcancel()
		if errors.Is(err, ErrExpired) {
			expired = err.Error()
			log(expired)
			return nil
		}
		if err != nil {
			return err
		}
		log("checksum " + sum)
		tree, err = artifact.Unpack(zip, filepath.Join(dir, "files"), b.limits())
		_ = os.Remove(zip)
		return err
	}); err != nil {
		return nil, wrap(ctx, err)
	}
	if expired != "" {
		return skip("kept artifacts that have expired or were deleted: there is nothing to deploy. Run the pipeline again, or keep artifacts longer (GitLab: artifacts:expire_in)")
	}

	kind := artifact.ImageArchive(tree.Dir)
	base := o.BaseImage
	if err := step(emit, "inspect", "inspect the executable", func(log func(string)) error {
		if kind != "" {
			log("the artifact is an image archive (" + kind + "): it is pushed as it is")
			return nil
		}
		if o.Executable == "" {
			found := findExecutables(tree.Dir, f.Repo())
			if len(found) == 0 {
				return fmt.Errorf("the artifacts of %s hold no Linux executable (at the top: %s): build for Linux in CI, or set executable to the file to run", run.Label, topEntries(tree.Dir, 10))
			}
			o.Executable = found[0]
			log(fmt.Sprintf("executable not set; using %s (set executable to choose another)", o.Executable))
		}
		p := filepath.Join(tree.Dir, filepath.FromSlash(o.Executable))
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return fmt.Errorf("the artifacts have no file %s (at the top: %s; executables: %s): fix the executable setting, or the paths the CI job keeps",
				o.Executable, topEntries(tree.Dir, 10), listOr(findExecutables(tree.Dir, f.Repo()), "none"))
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
			return fmt.Errorf("%s is built for %s, but the service runs on %s: build it for %s in CI, or keep one artifact per architecture and put {arch} in the %s setting", o.Executable, bin.Arch, plat, plat.Arch, b.d.Name)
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
				Executable: o.Executable, Args: args, Port: portOf(o), Created: run.Created, Target: target, Tag: tag, TempDir: dir, Log: log,
				Labels: map[string]string{"org.opencontainers.image.revision": run.SHA, "dev.kild.ci-run": run.URL}})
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
	plan.Builder, plan.Language = b.d.ID, "binary"
	if plan.Options == nil {
		plan.Options = map[string]string{}
	}
	plan.Options[b.d.Name] = o.Name
	if art != nil && o.Artifact != "" {
		plan.Options["artifact"] = o.Artifact
	}
	if o.Executable != "" {
		plan.Options["executable"] = o.Executable
	}
	if len(plan.Steps) == 0 {
		plan.Steps = b.steps(o.Name)
	}
	plan.StartCommand, plan.Ports = img.StartCommand(), img.Ports
	res := &builderv1.BuildResult{ImageRef: ref, Digest: img.Digest.String(), Platforms: []string{img.Platform}, SizeBytes: uint64(img.Size), //nolint:gosec // sizes are non-negative
		StartCommand: img.StartCommand(), Ports: img.Ports, User: img.User, Plan: plan, ExternalUrl: run.URL}
	if kind == "" {
		res.BaseImages = []*builderv1.BaseImage{{Ref: base}} // base image watch (D204)
	}
	return res, nil
}

// cancelRemote cancels the CI run after the deployment was cancelled (cancelOnAbort).
func (b *Builder) cancelRemote(f Forge, run *Run, emit func(*builderv1.BuildResponse)) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(b.cfg.Get().RequestTimeoutSeconds)*time.Second)
	defer cancel()
	if err := f.Cancel(ctx, run); err != nil {
		emit(logEvent("run", fmt.Sprintf("could not cancel %s on %s: %v", run.Label, b.d.Forge, err)))
		return
	}
	emit(logEvent("run", fmt.Sprintf("cancelled %s on %s (cancelOnAbort)", run.Label, b.d.Forge)))
}

// pick is the one archive to deploy.
func pick(all []Artifact, name, ci, label string) (*Artifact, error) {
	var live []string
	for i := range all {
		if !all[i].Expired {
			live = append(live, all[i].Name)
			if name != "" && all[i].Name == name {
				return &all[i], nil
			}
		}
	}
	switch {
	case name != "" && len(live) > 0:
		return nil, fmt.Errorf("%s kept no artifact named %q (it kept %s): fix the artifact setting", label, name, strings.Join(live, ", "))
	case len(live) == 0 && len(all) > 0:
		return nil, fmt.Errorf("%w: %s's artifacts have expired on %s", ErrExpired, label, ci)
	case len(live) == 0:
		return nil, fmt.Errorf("%s succeeded but kept no artifacts, so there is no image to make: keep the built executable as an artifact in CI (GitLab: artifacts: paths:, Forgejo: actions/upload-artifact)", label)
	case len(live) > 1:
		return nil, fmt.Errorf("%s kept %d artifacts (%s): keep one, or one per architecture with {arch} in its name", label, len(live), strings.Join(live, ", "))
	}
	for i := range all {
		if !all[i].Expired {
			return &all[i], nil
		}
	}
	return nil, errors.New("unreachable")
}

func portOf(o options) uint32 {
	if p := ports(o); len(p) > 0 {
		return p[0]
	}
	return 0
}

// transient reports whether a failed call may succeed when asked again.
func transient(err error) bool {
	if strings.Contains(err.Error(), "x509:") { // an untrusted certificate stays untrusted (caHint names the fix)
		return false
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated, connect.CodePermissionDenied, connect.CodeNotFound, connect.CodeInvalidArgument, connect.CodeFailedPrecondition:
		return false
	}
	return true
}

// wait finds the run for the commit and polls it until it finishes. The
// interval grows by half while nothing changes (pollMaxSeconds), a 429
// pauses for its Retry-After, and transient errors back off (retryLimit in a
// row). The CI log is copied from where the last poll stopped.
func (b *Builder) wait(ctx context.Context, f Forge, q Query, log func(string)) (*Run, error) {
	c := b.cfg.Get()
	base, ceiling := time.Duration(c.PollIntervalSeconds)*time.Second, time.Duration(c.PollMaxSeconds)*time.Second
	ceiling = max(ceiling, base)
	interval := base
	start := time.Now()
	appear, timeout := time.Duration(c.RunAppearSeconds)*time.Second, time.Duration(c.WaitTimeoutSeconds)*time.Second
	lg := &ciLog{max: int64(c.LogMaxKB) << 10, on: c.StreamLogs, log: log}
	var cur *Run
	last, fails := "", 0
	for {
		r, err := f.Poll(ctx, q, cur)
		pause := interval
		var rl *RateLimited
		switch {
		case ctx.Err() != nil:
			return cur, ctx.Err()
		case errors.As(err, &rl):
			pause = max(rl.Wait, base)
			log(fmt.Sprintf("%s: waiting %s as it asked (Retry-After)", err, pause.Round(time.Second)))
		case err != nil && !transient(err):
			return cur, err
		case err != nil:
			fails++
			if fails > c.RetryLimit {
				return cur, fmt.Errorf("%w (failed %d times in a row; retryLimit is %d)", err, fails, c.RetryLimit)
			}
			pause = min(ceiling, base<<min(fails, 10))
			log(fmt.Sprintf("%s request failed, retrying in %s: %v", b.d.Forge, pause, err))
		default:
			fails = 0
			interval = nextInterval(interval, base, ceiling, r != nil && (cur == nil || r.Status != cur.Status || r.ID != cur.ID))
			pause = interval
			if r != nil {
				cur = r
			}
		}
		if cur != nil {
			lg.pull(ctx, f, cur, cur.State != Waiting)
		}
		if cur != nil && cur.State != Waiting {
			return cur, nil
		}
		msg := fmt.Sprintf("Waiting for %s to start for %s…", q.Name, ShortSHA(q.SHA))
		if cur != nil { // the deployment page shows it as a card with the run's links
			msg = logmark.CI(cur.Label, cur.Status, cur.URL, cur.JobURL)
		}
		if msg != last {
			log(msg)
			last = msg
		}
		waited := time.Since(start)
		if cur == nil && waited > min(appear, timeout) {
			on := ""
			if q.Branch != "" {
				on = " on " + q.Branch
			}
			return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("no %s run with %s for commit %s%s appeared within %s: check CI runs for this branch and that the commit was pushed, or raise runAppearSeconds",
				b.d.CI, q.Name, ShortSHA(q.SHA), on, min(appear, timeout)))
		}
		if waited > timeout {
			return cur, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("%s is still %s after %s: check it at %s, or raise waitTimeoutSeconds", cur.Label, cur.Status, timeout, cur.URL))
		}
		select {
		case <-ctx.Done():
			return cur, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// nextInterval is the poll interval after a poll: back to base when
// something changed, else half as long again, up to ceiling.
func nextInterval(cur, base, ceiling time.Duration, changed bool) time.Duration {
	if changed {
		return base
	}
	return min(ceiling, cur*3/2)
}

// ciLog copies a CI log into the build log, complete lines only while the
// job runs, from the offset reached so far, up to max bytes.
type ciLog struct {
	on      bool
	max     int64
	off     int64
	partial []byte
	runID   string
	done    bool
	log     func(string)
}

func (l *ciLog) pull(ctx context.Context, f Forge, r *Run, final bool) {
	if !l.on || l.done {
		return
	}
	if r.ID != l.runID { // another run: its own log from the start
		l.runID, l.off, l.partial = r.ID, 0, nil
	}
	room := l.max - l.off
	if room <= 0 {
		l.done = true
		l.log(fmt.Sprintf("(CI log cut at %d KB, logMaxKB: the rest is at %s)", l.max>>10, cmpOr(r.JobURL, r.URL)))
		return
	}
	b, err := f.Log(ctx, r, l.off, room)
	if err != nil || b == nil {
		return // the log is a courtesy: the run's state decides the build
	}
	l.off += int64(len(b))
	l.partial = append(l.partial, b...)
	cut := bytes.LastIndexByte(l.partial, '\n')
	if final {
		cut = len(l.partial)
	}
	if cut < 0 {
		return
	}
	for _, line := range strings.Split(strings.TrimRight(string(l.partial[:cut]), "\n"), "\n") {
		if line != "" {
			l.log(line)
		}
	}
	l.partial = append(l.partial[:0], l.partial[min(cut+1, len(l.partial)):]...)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
