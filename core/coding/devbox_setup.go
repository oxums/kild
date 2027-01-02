package coding

// A dev box's setup: the steps between a running sandbox and a ready dev
// box, run in the background for one generation (devbox.go). The order
// follows the dev container lifecycle
// (https://containers.dev/implementors/spec/#lifecycle): features, then
// onCreateCommand, updateContentCommand and postCreateCommand once per new
// container, postStartCommand on every start of one. A resumed sandbox is the
// same container with its processes, so nothing runs again then.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
	sourcev1 "github.com/lu2000luk/kild/gen/kild/source/v1"
	volumev1 "github.com/lu2000luk/kild/gen/kild/volume/v1"
)

// devRun is one setup.
type devRun struct {
	d       *Devboxes
	ctx     context.Context
	env     DevEnv
	gen     int64
	r       *devRecord
	mu      sync.Mutex // the log, written by parallel commands
	flushed time.Time
	partial string                    // the stream whose last line has not ended
	persist func(cp *devRecord) error // stores the run elsewhere (a prebuild); nil: the dev box record
}

func (d *Devboxes) newRun(ctx context.Context, env DevEnv, id string, gen int64) (*devRun, error) {
	r, err := d.load(ctx, d.Store, id)
	if err != nil {
		return nil, err
	}
	if r.Gen != gen {
		return nil, errStale
	}
	return &devRun{d: d, ctx: ctx, env: env, gen: gen, r: r}, nil
}

// save writes the run's copy if the dev box is still at its generation.
func (x *devRun) save() error {
	x.mu.Lock()
	cp := *x.r
	cp.Log = append([]string(nil), x.r.Log...)
	x.flushed = time.Now()
	x.mu.Unlock()
	if x.persist != nil {
		return x.persist(&cp)
	}
	_, err := x.d.update(context.WithoutCancel(x.ctx), x.r.ID, x.gen, func(r *devRecord) { *r = cp })
	return err
}

func (x *devRun) step(state, step, msg string) error {
	x.r.State, x.r.Step, x.r.Message = state, step, msg
	x.logf("▸ %s", msg)
	return x.save()
}

func (x *devRun) logf(format string, a ...any) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.r.Log, x.partial = append(x.r.Log, fmt.Sprintf(format, a...)), ""
}

// shortcut: a longer line is cut, make it a setting when somebody needs more.
const maxLogLine = 4096

// output adds command output to the log as it arrives, saved about once a second.
// Only as much of it is held as is kept: a command may print without end.
func (x *devRun) output(stream string, b []byte) {
	if len(b) == 0 {
		return
	}
	x.mu.Lock()
	whole := b[len(b)-1] == '\n'
	for i, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if n := len(x.r.Log); i == 0 && n > 0 && x.partial == stream && stream != "" {
			l, x.r.Log = x.r.Log[n-1]+l, x.r.Log[:n-1]
		}
		if len(l) > maxLogLine {
			l = strings.ToValidUTF8(l[:maxLogLine], "")
		}
		x.r.Log = append(x.r.Log, l)
	}
	if x.partial = stream; whole {
		x.partial = ""
	}
	if mx := SetDevLogLines.Get(x.d.Config, config.Instance); len(x.r.Log) > 2*mx {
		x.r.Log = append([]string(nil), x.r.Log[len(x.r.Log)-mx:]...)
	}
	due := time.Since(x.flushed) > time.Second
	x.mu.Unlock()
	if due {
		_ = x.save()
	}
}

// fail ends the setup in setup failed, keeping the sandbox to look around in.
func (x *devRun) fail(err error) {
	if errors.Is(err, errStale) {
		return
	}
	msg := err.Error()
	switch {
	case errors.Is(x.ctx.Err(), context.DeadlineExceeded):
		msg = "Setup took longer than devbox.create.timeout and was stopped. Make the create commands faster (or use a prebuild), or raise the setting, then Rebuild."
	case errors.Is(x.ctx.Err(), context.Canceled):
		return // another operation took over
	}
	x.logf("✗ %s", msg)
	if msg = strings.TrimSpace(msg); !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	if sb, gerr := x.d.Boxes.Get(context.WithoutCancel(x.ctx), x.r.SandboxID); gerr == nil && sb.State == sandbox.StateRunning {
		msg += " Open a shell to look around, then Rebuild to try again."
	} else {
		msg += " Rebuild to try again."
	}
	x.r.State, x.r.Step, x.r.Message = DevSetupFailed, "", msg
	if serr := x.save(); serr != nil && !errors.Is(serr, errStale) {
		x.d.Log.Warn("devbox: saving a failed setup", "devbox", x.r.ID, "err", serr)
	}
}

// remoteUser is who commands and the editor run as.
func (x *devRun) remoteUser() string {
	if c := x.r.Config; c != nil {
		return firstNonEmpty(c.RemoteUser, c.ContainerUser)
	}
	return ""
}

// wrapper switches to KILD_USER (when it is another user) and runs KILD_SCRIPT
// in the checkout, with the dev box's profile (features' and remoteEnv's exports).
const wrapper = `p=/etc/profile.d/kild-devbox.sh; [ -r "$p" ] && . "$p"
if [ -n "$KILD_USER" ] && [ "$KILD_USER" != "$(id -un 2>/dev/null)" ]; then
  if command -v runuser >/dev/null 2>&1; then exec runuser -u "$KILD_USER" -- /bin/sh -c "$KILD_SCRIPT" kild "$@"; fi
  exec su -s /bin/sh "$KILD_USER" -c "$KILD_SCRIPT" -- kild "$@"
fi
exec /bin/sh -c "$KILD_SCRIPT" kild "$@"`

const inner = `HOME="$(getent passwd "$(id -un)" 2>/dev/null | cut -d: -f6)"; export HOME="${HOME:-/root}"
cd "$KILD_FOLDER" 2>/dev/null || true
`

// sh runs a shell script (as user; "" or root: as the image's user, root
// for the images dev containers use) and fails on a non-zero exit.
func (x *devRun) sh(user, script string, env map[string]string) error {
	_, err := x.exec(user, inner+script, nil, env)
	return err
}

func (x *devRun) exec(user, script string, args []string, env map[string]string) (string, error) {
	e := map[string]string{"KILD_USER": user, "KILD_SCRIPT": script, "KILD_FOLDER": x.r.Folder}
	for k, v := range env {
		e[k] = v
	}
	req := sandbox.SandboxExec{Args: append([]string{"/bin/sh", "-c", wrapper, "kild"}, args...), Env: e, TimeoutMs: x.timeLeft()}
	release := x.d.Boxes.Attach(x.r.SandboxID) // a long quiet command is not idle
	defer release()
	res, err := x.d.Boxes.Run(sandbox.WithOutput(x.ctx, x.output), x.r.SandboxID, req)
	if err != nil {
		return "", err
	}
	if res.TimedOut {
		return res.Stdout, errors.New("a command ran out of time (devbox.create.timeout)")
	}
	if res.ExitCode != 0 {
		said := tail(res.Stderr+res.Stdout, 600)
		if x.r.Vars { // the message is for everyone in the project, and a command may print the service's secrets
			said = "the setup log has its output"
		}
		return res.Stdout, &exitError{code: res.ExitCode, tail: said}
	}
	return res.Stdout, nil
}

type exitError struct {
	code int32
	tail string
}

func (e *exitError) Error() string { return fmt.Sprintf("exit %d: %s", e.code, e.tail) }

func (x *devRun) timeLeft() int {
	if dl, ok := x.ctx.Deadline(); ok {
		return int(max(time.Until(dl).Milliseconds(), 1000))
	}
	return 0
}

// lifecycle runs one lifecycle command as the remote user.
func (x *devRun) lifecycle(name string, l *DevLifecycle, env map[string]string) error {
	if l.Empty() {
		return nil
	}
	if err := x.step(DevSettingUp, name, "Running "+name+"."); err != nil {
		return err
	}
	one := func(c DevLifecycle) error {
		var err error
		if len(c.Args) > 0 {
			_, err = x.exec(x.remoteUser(), inner+`exec "$@"`, c.Args, env)
		} else {
			err = x.sh(x.remoteUser(), c.Shell, env)
		}
		return err
	}
	if len(l.Parallel) == 0 {
		if err := one(*l); err != nil {
			return fmt.Errorf("%s failed (%w)", name, err)
		}
		return nil
	}
	names := make([]string, 0, len(l.Parallel))
	for k := range l.Parallel {
		names = append(names, k)
	}
	sort.Strings(names)
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, k := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = one(l.Parallel[k])
		}()
	}
	wg.Wait()
	var bad []string
	for i, err := range errs {
		if err != nil {
			bad = append(bad, names[i]+": "+err.Error())
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%s failed (%s)", name, strings.Join(bad, "; "))
	}
	return nil
}

// phase runs a lifecycle step: the features' commands in install order, then devcontainer.json's.
func (x *devRun) phase(name string, feats []DevLifecycle, own *DevLifecycle) error {
	for i := range feats {
		if err := x.lifecycle(name+" (feature)", &feats[i], nil); err != nil {
			return err
		}
	}
	return x.lifecycle(name, own, nil)
}

// ---- the steps ----

// setup takes a dev box from a starting sandbox to ready. pb: it started
// from that prebuild's snapshot. notice: shown once it runs (a cold start).
func (d *Devboxes) setup(ctx context.Context, env DevEnv, id string, gen int64, pb *Prebuild, notice string) {
	x, err := d.newRun(ctx, env, id, gen)
	if err != nil {
		return
	}
	if err := x.all(pb, notice); err != nil {
		x.fail(err)
	}
}

func (x *devRun) all(pb *Prebuild, notice string) error {
	r := x.r
	if err := x.step(DevCreating, "boot", "Starting its sandbox."); err != nil {
		return err
	}
	if err := x.d.waitRunning(x.ctx, r.SandboxID); err != nil {
		err = fmt.Errorf("its sandbox did not start: %w", err)
		def := SetDevImage.Get(x.d.Config, x.env.chain())
		if r.Image == def && r.Prebuild == "" && !r.GPU || x.ctx.Err() != nil { // somebody else may have been quicker with the GPU
			return err
		}
		// Its image is gone or wrong, or its prebuild does not start any more: the
		// default one reads devcontainer.json again, which may say something else by now.
		x.logf("Note: %v. Starting on %s instead.", err, def)
		r.Prebuild = ""
		if x.start(def) != nil {
			return err
		}
	}
	if r.Prebuild != "" && pb != nil {
		fresh, err := x.fromPrebuild(pb)
		if err != nil {
			return err
		}
		if fresh {
			return x.finish(notice, true)
		}
		notice = firstNonEmpty(notice, "Its prebuild was older than the dev container files or a lockfile, so it was set up from scratch.")
	}
	if err := x.clone(); err != nil {
		return err
	}
	if err := x.readConfig(); err != nil {
		return err
	}
	if err := x.image(); err != nil {
		return err
	}
	if err := x.create(); err != nil {
		return err
	}
	return x.finish(notice, true)
}

// clone checks the repository out on the volume unless it is there already.
func (x *devRun) clone() error {
	r := x.r
	if err := x.step(DevSettingUp, "clone", "Checking out "+r.Repository+"."); err != nil {
		return err
	}
	out, err := x.exec("", `[ -d "$KILD_FOLDER/.git" ] && echo present || true`, nil, x.atRoot())
	if err != nil {
		return fmt.Errorf("could not look for the checkout: %w", err)
	}
	if strings.TrimSpace(out) == "present" {
		x.logf("The checkout is on the volume already.")
		return nil
	}
	// Next to where it goes, then moved there whole: a clone that was cut off is
	// never taken for a checkout.
	const part = devKildDir + "/clone"
	cmd, err := x.d.cloneCommand(x.ctx, r, part)
	if err != nil {
		return err
	}
	if err := x.sh("", "rm -rf "+part+" && "+cmd, nil); err != nil {
		return fmt.Errorf("git clone of %s failed (%w). Check that the repository and branch exist and that the image has git (devbox.default_image)", r.Repository, err)
	}
	if _, err := x.exec("", moveCheckout, []string{part, r.checkout()}, nil); err != nil {
		return fmt.Errorf("could not put the checkout in %s (%w). Something else is there: move it away in a shell", r.checkout(), err)
	}
	return nil
}

// moveCheckout moves folder $1 to $2, which may be there and empty.
const moveCheckout = `mkdir -p "$(dirname "$2")"; rmdir "$2" 2>/dev/null
[ ! -e "$2" ] || { echo "$2 exists and is not empty" >&2; exit 1; }
mv "$1" "$2"`

// checkout is the repository's folder: the one the dev box opens, or the one
// above it when workspaceFolder names a folder inside the repository.
func (r *devRecord) checkout() string {
	if root := DevVolumePath + "/" + repoBase(r.Repository); strings.HasPrefix(r.Folder, root+"/") {
		return root
	}
	return r.Folder
}

// atRoot makes a command run at the root of the checkout, not in workspaceFolder.
func (x *devRun) atRoot() map[string]string {
	return map[string]string{"KILD_FOLDER": x.r.checkout()}
}

// cloneCommand is a clone with the source's short-lived read credential as a
// one-shot header: never in the environment, the disk or .git/config.
func (d *Devboxes) cloneCommand(ctx context.Context, r *devRecord, into string) (string, error) {
	cred, err := d.credential(ctx, r.Source, r.Repository)
	if err != nil {
		return "", err
	}
	clone := "git"
	if cred.Password != "" {
		clone += cloneAuth(cred)
	}
	clone += " clone --quiet"
	if r.Branch != "" {
		clone += " --branch " + shellQuote(r.Branch)
	}
	return "mkdir -p " + shellQuote(path.Dir(into)) + " && " + clone + " -- " + shellQuote(cred.CloneUrl) + " " + shellQuote(into), nil
}

func (d *Devboxes) credential(ctx context.Context, source, repo string) (*sourcev1.IssueCloneCredentialsResponse, error) {
	src, err := d.Sources.Source(source)
	if err != nil {
		return nil, fmt.Errorf("source provider %s is not running (%v): start it in Settings → Components", source, err)
	}
	cred, err := src.IssueCloneCredentials(ctx, connect.NewRequest(&sourcev1.IssueCloneCredentialsRequest{Repository: repo}))
	if err != nil {
		return nil, fmt.Errorf("%s could not issue clone credentials for %s: %s", source, repo, connectMsg(err))
	}
	if cred.Msg.SshPrivateKey != "" {
		return nil, fmt.Errorf("%s clones %s over SSH with a deploy key, which dev boxes do not use yet: connect the repository over HTTPS", source, repo)
	}
	return cred.Msg, nil
}

// readConfig finds and parses devcontainer.json in the checkout.
func (x *devRun) readConfig() error {
	r := x.r
	find := `for p in ` + strings.Join(ConfigPaths, " ") + ` .devcontainer/*/devcontainer.json; do [ -f "$p" ] && { echo "$p"; exit 0; }; done; true`
	p, err := x.exec("", inner+find, nil, x.atRoot())
	if err != nil {
		return fmt.Errorf("could not look for devcontainer.json: %w", err)
	}
	p = strings.TrimSpace(p)
	if p == "" {
		x.logf("No devcontainer.json: using devbox.default_image.")
		r.Config = &Devcontainer{}
		return nil
	}
	res, err := x.d.Boxes.Run(x.ctx, r.SandboxID, sandbox.SandboxExec{Args: []string{"cat", "--", path.Join(r.checkout(), p)}, TimeoutMs: 30_000})
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("could not read %s: %s", p, tail(res.Stderr, 300))
	}
	dc, err := ParseDevcontainer(p, []byte(res.Stdout), DevVars{WorkspaceFolder: DevVolumePath + "/" + repoBase(r.Repository), DevcontainerID: r.ID})
	if err != nil {
		return err
	}
	x.logf("Read %s.", p)
	for _, n := range dc.Notes {
		x.logf("Note: %s", n)
	}
	r.Config = dc
	if to := dc.WorkspaceFolder; to != "" && to != r.Folder {
		if !strings.HasPrefix(to, DevVolumePath+"/") || to == devKildDir || strings.HasPrefix(to, devKildDir+"/") {
			return fmt.Errorf("workspaceFolder %s is not a folder of its own under %s, where the dev box's volume is: use one, e.g. %s/%s", to, DevVolumePath, DevVolumePath, repoBase(r.Repository))
		}
		was, from := r.Folder, r.checkout()
		r.Folder = to
		if at := r.checkout(); at != from {
			if _, err := x.exec("", moveCheckout, []string{from, at}, nil); err != nil {
				r.Folder = was
				return fmt.Errorf("could not move the checkout to workspaceFolder %s: %w", to, err)
			}
		}
		if _, err := x.exec("", `[ -d "$1" ] || { echo "no such folder" >&2; exit 1; }`, []string{to}, nil); err != nil {
			r.Folder = r.checkout()
			return fmt.Errorf("workspaceFolder %s is not in the repository (%w): correct it in %s", to, err, p)
		}
	}
	x.sizes()
	if why := x.d.giveGPU(x.ctx, x.env, r, dc, x.save); why != "" {
		if dc.GPU == gpuRequired {
			return fmt.Errorf("%s asks for a GPU (hostRequirements.gpu), and there is none for this dev box: %s. Rebuild it once that changed. If it can do without, write \"optional\" there", p, strings.TrimSuffix(why, "."))
		}
		x.logf("Note: it has no GPU: %s. Rebuild it to try again.", strings.TrimSuffix(why, "."))
	}
	return nil
}

// sizes applies hostRequirements, and logs what of it the dev box does not get.
func (x *devRun) sizes() {
	r, dc := x.r, x.r.Config
	for _, n := range append(x.d.fit(x.env.chain(), r, dc), x.grow(dc.StorageBytes)) {
		if n != "" {
			x.logf("Note: %s", n)
		}
	}
}

// grow makes the dev box's volume as large as hostRequirements.storage asks, as
// far as the limits allow. It answers what it does not get.
func (x *devRun) grow(want int64) string {
	r, d, chain := x.r, x.d, x.env.chain()
	if want <= r.DiskBytes || len(r.Volumes) == 0 {
		return ""
	}
	asks := fmt.Sprintf("devcontainer.json asks for %s of disk", gibs(want))
	if r.Asked.Disk {
		return asks + ", and this dev box was created with " + gibs(r.DiskBytes) + "."
	}
	d.quota.Lock()
	defer d.quota.Unlock()
	to, limit := min(want, int64(SetDevDiskMax.Get(d.Config, chain))), "devbox.disk.max"
	if r.OwnerID != "" { // a prebuild's is nobody's
		recs, err := d.list(x.ctx, store.RecordFilter{Kind: KindDevbox, Scope: "project", ScopeIDs: []string{r.ProjectID}})
		if err != nil {
			return asks + ", and the limits could not be read: " + err.Error()
		}
		left := int64(SetDevUserDisk.Get(d.Config, chain))
		for _, o := range recs {
			if o.OwnerID == r.OwnerID && o.ID != r.ID {
				left -= o.DiskBytes
			}
		}
		if left < to {
			to, limit = left, "devbox.user.max_disk"
		}
	}
	if to > r.DiskBytes {
		v, err := d.Volumes(r.VolumeDriver)
		if err == nil {
			_, err = v.Resize(x.ctx, connect.NewRequest(&volumev1.ResizeRequest{VolumeId: r.Volumes[0].ID, SizeBytes: uint64(to)})) //nolint:gosec // positive
		}
		if err != nil {
			return asks + ", and its volume could not grow: " + connectMsg(err)
		}
		r.DiskBytes = to
		if err := x.save(); err != nil {
			return ""
		}
	}
	if r.DiskBytes < want {
		return fmt.Sprintf("%s, and it has %s, the most %s allows.", asks, gibs(r.DiskBytes), limit)
	}
	return ""
}

// image restarts the sandbox on the configuration's image (built from its
// Dockerfile when it has one) when that differs, or when containerEnv,
// mounts or hostRequirements need a new sandbox. The volume stays.
func (x *devRun) image() error {
	r, dc := x.r, x.r.Config
	want := dc.Image
	if dc.Dockerfile != "" {
		if x.d.Build == nil {
			return errors.New("build.dockerfile needs a builder, and this server has none: add one in Settings → Components (kind b), or use image instead")
		}
		if err := x.step(DevSettingUp, "build", "Building "+dc.Dockerfile+"."); err != nil {
			return err
		}
		img, err := x.d.Build(x.ctx, DevBuild{Env: x.env.sandbox(), Node: r.Node, Repository: r.Repository, Branch: r.Branch, Dockerfile: dc.Dockerfile, Context: dc.Context,
			Args: dc.BuildArgs, Tag: r.ID, Log: func(l string) { x.output("", []byte(l)) }})
		if err != nil {
			return fmt.Errorf("building %s failed: %w", dc.Dockerfile, err)
		}
		want = img
	}
	if want == "" {
		want = r.Image
	}
	if bootKey(want, dc, r.CPU, r.MemoryBytes, r.GPU) == r.BootKey {
		return nil
	}
	if err := x.step(DevCreating, "image", "Starting it on "+want+"."); err != nil {
		return err
	}
	was, def := r.SandboxID, SetDevImage.Get(x.d.Config, x.env.chain())
	err := x.start(want)
	if err == nil {
		return nil
	}
	err = fmt.Errorf("it did not start on %s: %w", want, err)
	if r.SandboxID == was || want == def && !r.GPU || x.persist != nil || x.ctx.Err() != nil || errors.Is(err, errStale) {
		return err
	}
	// Without a sandbox nobody could correct the file, or reach what is on the volume.
	if serr := x.step(DevCreating, "image", "It did not start on "+want+". Going back to "+def+"."); serr != nil {
		return serr
	}
	if x.start(def) != nil {
		return err
	}
	sep := "."
	if strings.HasSuffix(err.Error(), ".") {
		sep = ""
	}
	return fmt.Errorf("%w%s It runs on %s meanwhile, so you can correct the image in %s", err, sep, def, firstNonEmpty(dc.Path, "devcontainer.json"))
}

// start replaces its sandbox with one on image and waits for it to run.
func (x *devRun) start(image string) error {
	if err := x.d.boot(x.ctx, x.env, x.r, nil, image, x.save); err != nil {
		return err
	}
	if err := x.save(); err != nil {
		return err
	}
	return x.d.waitRunning(x.ctx, x.r.SandboxID)
}

// create installs the features and runs the create commands (what a prebuild holds).
func (x *devRun) create() error {
	if err := x.features(); err != nil {
		return err
	}
	if err := x.own(); err != nil {
		return err
	}
	dc := x.r.Config
	if err := x.phase("onCreateCommand", dc.FeatureOnCreate, dc.OnCreate); err != nil {
		return err
	}
	return x.phase("updateContentCommand", dc.FeatureUpdateContent, dc.UpdateContent)
}

// own gives the remote user the checkout (the clone ran as root).
func (x *devRun) own() error {
	u := x.remoteUser()
	if u == "" || u == "root" {
		return nil
	}
	if _, err := x.exec("", `mkdir -p `+devKildDir+`; chown -R "$1:" "$KILD_FOLDER" `+devKildDir+` 2>/dev/null || chown -R "$1" "$KILD_FOLDER" `+devKildDir, []string{u}, x.atRoot()); err != nil {
		return fmt.Errorf("could not give %s the checkout: %w. Check that remoteUser exists in the image", u, err)
	}
	return nil
}

// finish runs what every new container of a dev box runs (postCreate when
// first, postStart), starts the editor and forwards the ports.
func (x *devRun) finish(notice string, created bool) error {
	r := x.r
	if err := x.gitHelper(); err != nil {
		return err
	}
	if dc := r.Config; dc != nil {
		if created {
			if err := x.phase("postCreateCommand", dc.FeaturePostCreate, dc.PostCreate); err != nil {
				return err
			}
		}
		if err := x.phase("postStartCommand", dc.FeaturePostStart, dc.PostStart); err != nil {
			return err
		}
	}
	x.editor()
	x.ports()
	now := x.d.Now().UTC()
	r.State, r.Step, r.Message, r.Notice, r.StartedAt, r.StoppedAt = DevRunning, "", "", notice, &now, nil
	x.logf("✓ Ready.")
	return x.save()
}

// gitHelper puts the credential helper and the dev box's token on its volume
// and points the checkout's git at it. The helper asks Kild for a credential
// on every use (the owner's own for the host, else the source's short-lived
// read one); git keeps none. It also notes the checkout's git host and, when
// its owner has no credential for it, that pushes will fail and the fix.
func (x *devRun) gitHelper() error {
	r := x.r
	r.GitHost, r.GitHelper = x.originHost(), false
	url := ""
	if x.d.KildURL != nil {
		url = strings.TrimSuffix(x.d.KildURL(), "/")
	}
	if url == "" {
		x.logf("Note: no git credential helper: server.public_url is not set, so the dev box cannot reach Kild for the repository's credential or your own. Git asks for a username and token instead. An admin sets server.public_url, then Rebuild.")
		return nil
	}
	token, hash := newDevToken(r.ID)
	script := gitHelperScript(url)
	err := x.sh("", `set -e
d=`+shellQuote(devKildDir)+`; mkdir -p "$d"; chmod 700 "$d"
umask 077; printf '%s' "$KILD_TOKEN" > "$d/token.new" && mv "$d/token.new" "$d/token"
printf '%s' "$KILD_HELPER" > "$d/git-credential-kild"; chmod 755 "$d/git-credential-kild"
if [ -n "$KILD_OWNER" ] && [ "$KILD_OWNER" != root ]; then chown -R "$KILD_OWNER" "$d"; fi
git -c safe.directory='*' -C "$KILD_FOLDER" config credential.helper "$d/git-credential-kild"
git -c safe.directory='*' -C "$KILD_FOLDER" config credential.useHttpPath true`, map[string]string{"KILD_TOKEN": token, "KILD_HELPER": script, "KILD_OWNER": x.remoteUser()})
	if err != nil {
		return fmt.Errorf("could not set up git's credential helper: %w", err)
	}
	r.TokenHash, r.GitHelper = hash, true
	if p, err := x.d.GitPush(x.ctx, &r.Devbox, r.OwnerID); err == nil && p.State != PushReady && p.State != PushUnknown {
		x.logf("Note: %s", p.Message)
	}
	return nil
}

// originHost is the checkout's origin host ("" when unknown), read quietly:
// a URL with a token in it never reaches the log.
func (x *devRun) originHost() string {
	res, err := x.d.Boxes.Run(x.ctx, x.r.SandboxID, sandbox.SandboxExec{Args: []string{"git", "-c", "safe.directory=*", "-C", x.r.Folder, "config", "--get", "remote.origin.url"}, TimeoutMs: 10_000, Quiet: true})
	if err != nil || res == nil || res.ExitCode != 0 {
		return ""
	}
	u := strings.TrimSpace(res.Stdout)
	if !strings.HasPrefix(strings.ToLower(u), "https://") {
		return ""
	}
	h, err := GitHost(u)
	if err != nil {
		return ""
	}
	return h
}

func gitHelperScript(url string) string {
	return `#!/bin/sh
# Kild's git credential helper for this dev box: get asks Kild for a credential
# (your own for the host, else the repository's read-only one) on each use;
# store and erase tell Kild whether your own one worked. Git stores nothing.
case "$1" in get) ;; store|erase) exec >/dev/null 2>&1 ;; *) exit 0 ;; esac
exec curl -fsS --max-time 30 -X POST -H "X-Kild-Devbox-Token: $(cat ` + devKildDir + `/token)" -H "Content-Type: text/plain" --data-binary @- ` + shellQuote(url+"/v1/devbox-git/credential") + `"?op=$1"
`
}

// editor starts the browser editor in the background; a failure is noted, not fatal.
func (x *devRun) editor() {
	r := x.r
	chain := x.env.chain()
	if !SetDevIDE.Get(x.d.Config, chain) {
		return
	}
	var ext []string
	if r.Config != nil {
		ext = r.Config.Extensions
	}
	if r.EditorToken == "" {
		b := make([]byte, 24)
		_, _ = rand.Read(b)
		r.EditorToken = hex.EncodeToString(b)
	}
	err := x.sh(x.remoteUser(), SetDevIDECommand.Get(x.d.Config, chain), map[string]string{
		"KILD_IDE_VERSION": SetDevIDEVersion.Get(x.d.Config, chain), "KILD_IDE_PORT": strconv.Itoa(SetDevIDEPort.Get(x.d.Config, chain)),
		"KILD_EXTENSIONS": strings.Join(ext, " "), "KILD_IDE_TOKEN": r.EditorToken})
	if err != nil {
		x.logf("Note: the browser editor did not start (%v). Shells and SSH still work; check devbox.ide.command, then Rebuild.", err)
	}
}

// ports forwards the editor's port and forwardPorts, all private (only the owner gets the token).
func (x *devRun) ports() {
	r := x.r
	chain := x.env.chain()
	var want []DevboxPort
	if SetDevIDE.Get(x.d.Config, chain) {
		want = append(want, DevboxPort{Port: SetDevIDEPort.Get(x.d.Config, chain), Label: "Editor", Editor: true})
	}
	if r.Config != nil {
		for _, p := range r.Config.ForwardPorts {
			if !slicesContainsPort(want, p) {
				want = append(want, DevboxPort{Port: p, Label: r.Config.PortLabels[p]})
			}
		}
	}
	r.Ports = want
	x.d.forward(x.ctx, r)
	for _, p := range r.Ports {
		if p.URL == "" {
			x.logf("Note: port %d is not forwarded yet, and Kild tries again every devbox.idle.probe_interval. %s", p.Port, p.Message)
		}
	}
}

// forward gives the ports that have no address yet one, all private. It
// reports whether anything about them changed.
func (d *Devboxes) forward(ctx context.Context, r *devRecord) (changed bool) {
	private := false
	for i := range r.Ports {
		w := &r.Ports[i]
		if w.URL != "" {
			continue
		}
		was := *w
		if p, _, err := d.Boxes.Expose(ctx, r.SandboxID, r.OwnerID, sandbox.PortExpose{Port: w.Port, Public: &private}); err != nil {
			w.State, w.Message = sandbox.PortError, err.Error()
		} else {
			w.URL, w.State, w.Message = p.URL, p.State, p.Message
		}
		changed = changed || *w != was
	}
	return changed
}

func slicesContainsPort(ps []DevboxPort, port int) bool {
	for _, p := range ps {
		if p.Port == port {
			return true
		}
	}
	return false
}

// ---- start ----

// resume brings a stopped dev box back: its sandbox resumes where it was;
// when it cannot, a cold start from the image with the same volume.
func (d *Devboxes) resume(ctx context.Context, env DevEnv, id string, gen int64) {
	x, err := d.newRun(ctx, env, id, gen)
	if err != nil {
		return
	}
	r := x.r
	why, err := d.wake(ctx, env, r)
	if (err != nil || why != "") && errors.Is(ctx.Err(), context.Canceled) {
		return // another operation took over
	}
	if err != nil {
		r.State, r.Step, r.Message = DevStopped, "", "It did not start, and nothing of it was deleted: Start it again. "+err.Error()
		if err := x.save(); err != nil && !errors.Is(err, errStale) {
			d.Log.Warn("devbox: saving a resume", "devbox", id, "err", err)
		}
		return
	}
	if why == "" && r.StartedAt == nil { // its setup never finished: finish it in the same sandbox
		if err := x.all(nil, ""); err != nil {
			x.fail(err)
		}
		return
	}
	if why == "" {
		d.forward(ctx, r)
		now := d.Now().UTC()
		r.State, r.Step, r.Message, r.StartedAt, r.StoppedAt = DevRunning, "", "", &now, nil
		if err := x.save(); err != nil && !errors.Is(err, errStale) {
			d.Log.Warn("devbox: saving a resume", "devbox", id, "err", err)
		}
		return
	}
	d.Log.Info("devbox: cold start", "devbox", id, "why", why)
	x.logf("Cold start: %s.", why)
	notice := "It started fresh because " + why + ". "
	if len(r.Volumes) == 0 {
		notice += "Its files were only in its old sandbox, so it was set up from the repository again: changes that were not pushed are lost."
	} else {
		notice += "Your files under " + DevVolumePath + " are as you left them. Files elsewhere (such as your home folder) are new, programs that were running were stopped, and the setup ran again."
	}
	if err := x.coldBoot(); err != nil {
		x.fail(err)
		return
	}
	if err := x.all(nil, notice); err != nil {
		x.fail(err)
	}
}

// wake brings a stopped dev box's sandbox back. cold says why only a new one will
// do, which costs what was saved; an error, that this is not known, so it is kept.
func (d *Devboxes) wake(ctx context.Context, env DevEnv, r *devRecord) (cold string, err error) {
	sb, err := d.settled(ctx, r)
	if err != nil {
		return "", err
	}
	if sb == nil {
		return "its sandbox is gone", nil
	}
	switch sb.State {
	case sandbox.StateRunning:
		return "", nil
	case sandbox.StatePaused:
	case sandbox.StateCreating, sandbox.StateStopped, sandbox.StateFailed: // it holds nothing saved
		return "its sandbox " + sb.State, nil
	default:
		return "", problem(409, "conflict", "Its sandbox is "+sb.State, sb.Message)
	}
	if _, err = d.Boxes.Resume(ctx, r.SandboxID, int(SetDevIdle.Get(d.Config, env.chain())/time.Second)); err == nil {
		return "", nil
	}
	if nerr := d.nodeUse(r.Node, false); nerr != nil { // its node went away: nothing is wrong with the sandbox
		return "", nerr
	}
	if sandbox.Unclear(err) {
		return "", err
	}
	if len(r.Volumes) == 0 { // a new one would delete the only copy of its files
		return "", fmt.Errorf("%w. Its files are only in that sandbox, as this environment has no volume driver. If it never starts again, Rebuild sets it up from the repository, without your changes", err)
	}
	return "its sandbox could not resume (" + err.Error() + ")", nil
}

// cold is Rebuild: a new sandbox on the volume, set up from its devcontainer.json.
func (d *Devboxes) cold(ctx context.Context, env DevEnv, id string, gen int64, notice string) {
	x, err := d.newRun(ctx, env, id, gen)
	if err != nil {
		return
	}
	if err := x.coldBoot(); err != nil {
		x.fail(err)
		return
	}
	if err := x.all(nil, notice); err != nil {
		x.fail(err)
	}
}

func (x *devRun) coldBoot() error {
	if err := x.step(DevCreating, "boot", "Starting a new sandbox on its volume."); err != nil {
		return err
	}
	x.r.Prebuild, x.r.StartedAt = "", nil // nothing of it is set up: a stop and a start go on with the setup
	if err := x.d.boot(x.ctx, x.env, x.r, nil, x.r.Image, x.save); err != nil {
		return err
	}
	return x.save()
}
