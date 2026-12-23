package index

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
)

// Release is one package that is or was installed.
type Release struct {
	Version     string                 `json:"version"`
	SHA256      string                 `json:"sha256"`
	Key         string                 `json:"key,omitempty"`    // the key that signed it
	Source      string                 `json:"source,omitempty"` // the index's id, its key: a name can be taken by another index
	Permissions []component.Permission `json:"permissions,omitempty"`
	Sandboxed   bool                   `json:"sandboxed,omitempty"` // it is WebAssembly
}

// Installed is the record of one component installed from an index.
type Installed struct {
	ID string `json:"-"`
	Release
	Index       string    `json:"index"`
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Icon        string    `json:"icon,omitempty"`
	Publisher   string    `json:"publisher"`
	PublisherID string    `json:"publisherId"`
	File        string    `json:"file"`
	Pinned      bool      `json:"pinned,omitempty"`
	At          time.Time `json:"at"`
	Previous    *Release  `json:"previous,omitempty"`
	// Pending is being installed. After a crash it is finished or undone at the next start.
	Pending *Release `json:"pending,omitempty"`
	Must    []string `json:"must,omitempty"`   // instances that served before, so they have to again
	Chosen  bool     `json:"chosen,omitempty"` // Pending is older than what could have been installed: it stays pinned
	// Before is the instances' configs from before Pending, sealed: a new version may have changed them by the time Kild is killed.
	Before string   `json:"before,omitempty"`
	Failed *Failure `json:"failed,omitempty"`
	Warned string   `json:"warned,omitempty"` // the version whose revocation was reported
	// Stopped is the version whose instances were stopped for that. One an admin starts again stays up.
	Stopped string `json:"stopped,omitempty"`

	failed *Failure // Failed from before begin
}

// Pins tells the host which package files were installed from an index: these
// bytes with this key, for this component. Everything else in the drop-in folder is judged as before.
func Pins(st Records) func(ctx context.Context, id string) []component.PackagePin {
	return func(ctx context.Context, id string) []component.PackagePin {
		r, err := st.GetRecord(ctx, kindInstalled, id)
		if err != nil {
			return nil
		}
		var in Installed
		if json.Unmarshal(r.Data, &in) != nil {
			return nil
		}
		var out []component.PackagePin
		if in.SHA256 != "" {
			out = append(out, component.PackagePin{SHA256: in.SHA256, Key: in.Key, Index: in.Index, Publisher: in.Publisher})
		}
		if in.Pending != nil {
			out = append(out, component.PackagePin{SHA256: in.Pending.SHA256, Key: in.Pending.Key, Index: in.Index, Publisher: in.Publisher})
		}
		return out
	}
}

// Phase is how far an installation is.
type Phase string

const (
	PhaseDownload Phase = "download"
	PhaseCheck    Phase = "check"
	PhaseInstall  Phase = "install"
	PhaseRestart  Phase = "restart"
	PhaseRollback Phase = "rollback"
	PhaseDone     Phase = "done"
	PhaseFailed   Phase = "failed"
	PhaseCanceled Phase = "canceled"
)

// Operation is one installation or update.
type Operation struct {
	Component  string     `json:"component"`
	Index      string     `json:"index"`
	Version    string     `json:"version"`
	From       string     `json:"from,omitempty" doc:"The version it replaces; empty: a first installation."`
	Phase      Phase      `json:"phase" enum:"download,check,install,restart,rollback,done,failed,canceled"`
	Done       int64      `json:"done" doc:"Bytes downloaded."`
	Total      int64      `json:"total" doc:"Bytes of the package."`
	Error      string     `json:"error,omitempty" doc:"What went wrong, why, what runs now and what to do."`
	Automatic  bool       `json:"automatic,omitempty"`
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
}

type running struct {
	op     Operation
	cancel context.CancelFunc
}

// Request is what to install.
type Request struct {
	Index       string
	Version     string // empty: the latest
	Consent     string
	AcceptStale bool // install although the index may be frozen
	Automatic   bool
}

// job is everything the installation needs, taken from the list while it was locked: a refresh meanwhile changes nothing.
type job struct {
	src   source
	entry Entry
	ver   Version
	pkg   Package
	pub   Publisher
	newer bool // a newer version could have been installed: this one was chosen
}

var errStopping = errors.New("kild is stopping; it goes on at the next start")

// Install starts installing or updating id and returns at once. One per component runs at a time.
func (s *Service) Install(ctx context.Context, id string, req Request) (Operation, error) {
	if !Flag.On(s.o.Config, config.Instance) {
		return Operation{}, refuse(http.StatusNotFound, "feature_off", "The component index is turned off", "Turn it on: kild config set flags.component-index true.")
	}
	lk, err := s.look(ctx)
	if err != nil {
		return Operation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || s.ctx.Err() != nil {
		return Operation{}, refuse(http.StatusServiceUnavailable, "stopping", "Kild is stopping", "Try again once it is back.")
	}
	if r := s.ops[id]; r != nil && r.op.FinishedAt == nil {
		return Operation{}, refuse(http.StatusConflict, "already_running", "Already being installed", "%s %s is being installed right now. Wait for it to finish, or cancel it while it downloads.", id, r.op.Version)
	}
	if s.held[id] {
		return Operation{}, refuse(http.StatusConflict, "already_running", "Being changed right now", "%s is being removed or its file is being replaced. Try again in a moment.", id)
	}
	l, e, err := s.find(lk, id, req.Index)
	if err != nil {
		return Operation{}, err
	}
	latest := s.latest(lk, l, e)
	if latest == nil {
		return Operation{}, refuse(http.StatusConflict, "no_version", "Nothing to install", "%s has no usable version in the index %s.", id, l.rec.Name)
	}
	v := e.version(cmp.Or(req.Version, latest.Version))
	if v == nil {
		return Operation{}, refuse(http.StatusNotFound, "not_found", "No such version", "%s has no version %s in the index %s. Its newest is %s.", id, req.Version, l.rec.Name, e.Versions[0].Version)
	}
	view := s.version(lk, l, e, v)
	in := lk.installed[id]
	switch {
	case view.Blocked != "":
		return Operation{}, refuse(http.StatusConflict, "cannot_install", view.BlockedTag, "%s %s cannot be installed. %s", e.Name, v.Version, view.Blocked)
	case view.Installed && s.installedView(lk, in).Error == "":
		return Operation{}, refuse(http.StatusConflict, "already_installed", "Already installed", "%s %s is installed and loaded.", e.Name, v.Version)
	case s.state(l) == StateFrozen && !req.AcceptStale:
		return Operation{}, refuse(http.StatusConflict, "index_frozen", "The list may be out of date",
			"The index %s expired on %s and was not renewed, so a warning about %s may be missing. Check again first; to install anyway, repeat with acceptStale=true.", l.rec.Name, l.doc.Expires.UTC().Format("2 Jan 2006"), e.Name)
	case !req.Automatic && req.Consent == "":
		return Operation{}, refuse(http.StatusUnprocessableEntity, "consent_needed", "Review the permissions first", "Read what %s asks for (permissions of the version) and send that version's consent value with the request.", e.Name)
	case !req.Automatic && req.Consent != view.Consent:
		return Operation{}, refuse(http.StatusConflict, "review_again", "It changed since you looked", "The package, its key or its permissions are not the ones you were shown. Look at %s again and confirm once more.", e.Name)
	}
	j := job{src: l.src, entry: *e, ver: *v, pkg: *v.pkg(component.Platform()), pub: l.doc.Publishers[e.Publisher], newer: latest.Blocked == "" && compare(latest.Version, v.Version) > 0}
	op := Operation{Component: id, Index: l.rec.Name, Version: v.Version, Phase: PhaseDownload, Total: j.pkg.Size, Automatic: req.Automatic, StartedAt: s.o.Now()}
	if in != nil {
		op.From = in.Version
	}
	// The request ends long before the installation does; who asked stays in the context for the audit log.
	run, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(s.ctx, cancel)
	r := &running{op: op, cancel: cancel}
	s.ops[id] = r
	s.wg.Go(func() {
		defer stop()
		defer cancel()
		s.run(run, r, j)
	})
	return op, nil
}

func (s *Service) run(ctx context.Context, r *running, j job) {
	s.o.Changed(ctx, &r.op)
	err := s.install(ctx, r, j)
	phase, text := PhaseDone, ""
	switch {
	case err == nil:
	case s.ctx.Err() != nil:
		phase, text = PhaseFailed, errStopping.Error()
	case ctx.Err() != nil:
		phase = PhaseCanceled
	default:
		phase, text = PhaseFailed, sentence(err.Error())
	}
	op := s.step(context.WithoutCancel(ctx), r, func(op *Operation) {
		now := s.o.Now()
		op.Phase, op.Error, op.FinishedAt = phase, text, &now
	})
	bg := context.WithoutCancel(ctx)
	if phase == PhaseCanceled || s.ctx.Err() != nil {
		return
	}
	action, what := "component.index.installed", "installed"
	if op.From != "" {
		action, what = "component.index.updated", "updated from "+op.From
	}
	if err != nil {
		s.log.Warn("component from the index not installed", "component", op.Component, "version", op.Version, "err", err)
		s.o.Audit(bg, "component.index.failed", op.Component, map[string]any{"version": op.From}, map[string]any{"version": op.Version, "index": op.Index, "error": text})
		if op.Automatic {
			s.o.Notify(bg, Notice{Kind: "update_failed", Title: fmt.Sprintf("%s was not updated to %s", j.entry.Name, op.Version), Body: text})
		}
		return
	}
	s.log.Info("component from the index "+what, "component", op.Component, "version", op.Version, "index", op.Index)
	s.o.Audit(bg, action, op.Component, map[string]any{"version": op.From}, map[string]any{"version": op.Version, "index": op.Index, "sha256": j.pkg.SHA256, "automatic": op.Automatic})
	if op.Automatic {
		s.o.Notify(bg, Notice{Kind: "updated", Title: fmt.Sprintf("%s was updated to %s", j.entry.Name, op.Version), Body: cmp.Or(j.ver.Changes, "Its publisher does not say what changed.")})
	}
}

// step changes the operation and tells who watches.
func (s *Service) step(ctx context.Context, r *running, f func(*Operation)) Operation {
	s.mu.Lock()
	f(&r.op)
	op := r.op
	s.mu.Unlock()
	s.o.Changed(ctx, &op)
	return op
}

func (s *Service) install(ctx context.Context, r *running, j job) error {
	id := j.entry.ID
	phase := func(p Phase) { s.step(ctx, r, func(op *Operation) { op.Phase = p }) }

	// Download into quarantine and check there. Nothing of the package runs before all of it holds.
	quarantine := filepath.Join(s.dir, "quarantine")
	disk := func(err error) error {
		return fmt.Errorf("this server could not write to %s: %w. Nothing was changed. Check its free space (df -h) and that the kild user may write there, then try again", s.dir, err)
	}
	if err := os.MkdirAll(quarantine, 0o750); err != nil {
		return disk(err)
	}
	tmp, err := os.CreateTemp(quarantine, "*"+component.PackageExt)
	if err != nil {
		return disk(err)
	}
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmp.Name()) }()
	var last time.Time
	every := setProgress.Get(s.o.Config, config.Instance)
	err = s.download(ctx, s.places(j.src, &j.pkg), &j.pkg, tmp.Name(), func(done int64) {
		if now := time.Now(); done == 0 || now.Sub(last) >= every {
			last = now
			s.step(ctx, r, func(op *Operation) { op.Done = min(done, op.Total) })
		}
	})
	if errors.Is(err, errChecksum) {
		return fmt.Errorf("the package was refused: %w. Nothing was installed. The publisher replaced the file, or somebody on the way did; tell the index's owner", err)
	}
	if errors.Is(err, errDisk) {
		return disk(err)
	}
	if err != nil {
		return fmt.Errorf("the package could not be downloaded: %w. Nothing was changed. Check this server's connection, or put the file into component.index.mirror as %s%s", err, j.pkg.SHA256, component.PackageExt)
	}
	s.step(ctx, r, func(op *Operation) { op.Phase, op.Done = PhaseCheck, op.Total })
	signedBy, err := s.check(tmp.Name(), j)
	if err != nil {
		return fmt.Errorf("the package was refused: %w. Nothing was installed", err)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// From here a crash leaves Pending behind, and resume finishes or undoes it.
	phase(PhaseInstall)
	next := Release{Version: j.ver.Version, SHA256: j.pkg.SHA256, Key: signedBy, Source: j.src.id(), Permissions: j.ver.Permissions, Sandboxed: j.pkg.wasm()}
	must, before := s.o.Host.Serving(id), s.o.Host.InstancesOf(id)
	sealed, err := s.seal(ctx, before)
	if err != nil {
		return fmt.Errorf("the configuration of its instances could not be saved for the way back: %w. Nothing was changed", err)
	}
	rec, err := s.begin(ctx, id, len(must) > 0, func(in *Installed) {
		if in.File == "" {
			in.File = strings.ReplaceAll(id, "/", "-") + "." + r.op.Index + component.PackageExt
		}
		in.Index, in.Kind, in.Name, in.Icon = r.op.Index, j.entry.Kind, j.entry.Name, j.entry.Icon
		in.Publisher, in.PublisherID = cmp.Or(j.pub.Name, j.entry.Publisher), j.entry.Publisher
		if in.Pending == nil { // else a way back that failed is still open, and its configs are the ones to return to
			in.Before = sealed
		}
		in.Pending, in.Must, in.Chosen, in.Failed = &next, must, j.newer, nil
	})
	if err != nil {
		return err
	}
	before = s.before(ctx, rec)
	st, err := s.o.Host.PlacePackage(ctx, tmp.Name(), j.pkg.SHA256, rec.File)
	if err != nil && rec.SHA256 != "" && s.o.Host.PackageIs(rec.File, rec.SHA256) { // it never took the old one's place
		bg := context.WithoutCancel(ctx)
		if e := s.undo(bg, rec); e != nil {
			err = errors.Join(err, e)
		}
		return fmt.Errorf("the package could not be put in place: %w. Nothing was changed and %s keeps running. Check the free space and the permissions of %s, then try again", err, rec.Version, s.o.Host.PackagesDir())
	}
	if err == nil && st.State != component.PackageLoaded {
		err = errors.New(st.Error)
	}
	if err == nil {
		phase(PhaseRestart)
		err = s.o.Host.RestartOnto(ctx, id, must, setStart.Get(s.o.Config, config.Instance), setSettle.Get(s.o.Config, config.Instance))
	}
	if s.ctx.Err() != nil {
		return errStopping
	}
	// Past this point nothing is canceled: half an update is worse than either version.
	ctx = context.WithoutCancel(ctx)
	if err != nil {
		phase(PhaseRollback)
		return s.rollback(ctx, rec, before, err)
	}
	return s.commit(ctx, rec)
}

// unpend takes back what begin wrote.
func unpend(in *Installed) { in.Pending, in.Must, in.Before, in.Chosen = nil, nil, "", false }

// undo is unpend for an installation that changed nothing: what failed before still counts.
func (s *Service) undo(ctx context.Context, rec *Installed) error {
	_, err := s.edit(ctx, rec.ID, false, func(in *Installed) { unpend(in); in.Failed = rec.failed })
	return err
}

// before opens the configs from before what rec has pending.
func (s *Service) before(ctx context.Context, rec *Installed) (out []component.Record) {
	if rec.Before == "" {
		return nil
	}
	b, err := s.o.Open(ctx, rec.Before)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err != nil {
		s.log.Error("the configuration from before an update cannot be read; the instances keep the one they have", "component", rec.ID, "err", err)
	}
	return out
}

// begin writes down what is about to be installed and makes sure there is a way back. From here a crash
// leaves Pending behind, and resume finishes or undoes it. serving: instances run the version of now.
func (s *Service) begin(ctx context.Context, id string, serving bool, f func(*Installed)) (*Installed, error) {
	s.kept.Lock() // pruneKept must not see the record without the copy, or the other way round
	defer s.kept.Unlock()
	var failed *Failure
	rec, err := s.edit(ctx, id, true, func(in *Installed) { failed = in.Failed; f(in) })
	if err != nil {
		return nil, fmt.Errorf("the installation could not be written down: %w. Nothing was changed. Try again; if it stays, check Kild's database and its free space", err)
	}
	rec.failed = failed
	undo := func(err error) (*Installed, error) {
		if rec.SHA256 == "" {
			return nil, errors.Join(err, s.o.Store.DeleteRecord(ctx, kindInstalled, id))
		}
		return nil, errors.Join(err, s.undo(ctx, rec))
	}
	if have, err := s.o.Host.Package(rec.File); err == nil && have.ID != "" && have.ID != id {
		return undo(fmt.Errorf("the drop-in folder already has a file %s with another component in it (%s). Nothing was changed. Rename or remove that file, then try again", rec.File, have.ID))
	}
	if rec.SHA256 != "" {
		// With nothing running there is nothing to lose, and installing again is the repair.
		if err := s.keep(rec); err != nil && serving {
			return undo(fmt.Errorf("the version before could not be kept, so there would be no way back: %w. Nothing was changed. Free some space, or stop its instances and try again", err))
		}
	}
	return rec, nil
}

func (s *Service) seal(ctx context.Context, before []component.Record) (string, error) {
	if len(before) == 0 {
		return "", nil
	}
	b, err := json.Marshal(before)
	if err != nil {
		return "", err
	}
	return s.o.Seal(ctx, b)
}

// check holds the downloaded file against the index: whose signature, which component, which version, which permissions.
// It returns the key that signed it.
func (s *Service) check(path string, j job) (string, error) {
	c, err := s.o.Host.CheckPackage(path)
	if err != nil {
		return "", err
	}
	if c.SHA256 != j.pkg.SHA256 {
		return "", fmt.Errorf("%w: the index lists sha256 %s and the file has %s", errChecksum, j.pkg.SHA256, c.SHA256)
	}
	return Match(c, j.entry, j.ver, j.pub)
}

// Match checks that a package is what the index says it is and returns the key that signed it.
// The index's own check uses it too.
func Match(c *component.CheckedPackage, e Entry, v Version, p Publisher) (string, error) {
	m := c.Manifest
	switch {
	case m.ID != e.ID || m.Kind != e.Kind:
		return "", fmt.Errorf("the index lists it as %s (%s) and the package says it is %s (%s)", e.ID, e.Kind, m.ID, m.Kind)
	case m.Version != v.Version:
		return "", fmt.Errorf("the index lists version %s and the package is version %s", v.Version, m.Version)
	}
	// Kild calls a package sandboxed by what the index says of its platforms, so that has to be true.
	// Every entry with these bytes counts: one that is right must not cover for one that is not.
	if i := slices.IndexFunc(v.Packages, func(p Package) bool { return p.SHA256 == c.SHA256 && p.wasm() != (m.Run.Mode == component.ModeWasm) }); i >= 0 {
		return "", fmt.Errorf("the index lists it for %s and the package has run.mode %s: wasm stands for WebAssembly, which runs in a sandbox, and for nothing else", strings.Join(v.Packages[i].Platforms, ", "), m.Run.Mode)
	}
	if more := component.MorePermissions(v.Permissions, m.Permissions); len(more) > 0 {
		return "", fmt.Errorf("the package asks for more than the index shows: %s", Describe(more))
	}
	who := cmp.Or(p.Name, e.Publisher)
	if p.signer(&v) == "" {
		if c.Signed {
			return "", errors.New("it is signed, but the index lists no key for its publisher")
		}
		return "", nil // the host refuses it unless component.packages.allow_unsigned is on
	}
	want, err := component.ParseMinisignKey(p.signer(&v))
	if err != nil {
		return "", fmt.Errorf("the index lists a key for %s that cannot be read: %w", who, err)
	}
	if !c.Signed {
		return "", fmt.Errorf("it is not signed, and %s signs this version with key %s", who, want.KeyID())
	}
	if k, err := c.SignedBy([]component.MinisignKey{want}); err != nil {
		return "", fmt.Errorf("it is not signed by %s: the signature is from key %s and the index lists %s (%w)", who, k.KeyID(), want.KeyID(), err)
	}
	return want.String(), nil
}

// Describe lists permissions in a few words, for messages and the CLI.
func Describe(ps []component.Permission) string {
	var out []string
	for _, p := range ps {
		s := p.Name
		if p.Write {
			s += " (write)"
		}
		if len(p.Values) > 0 {
			s += " " + strings.Join(p.Values, " ")
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

// keep saves the installed package file for the way back. A good copy that is there already wins:
// the file in the drop-in folder may have been replaced by hand.
func (s *Service) keep(in *Installed) error {
	dir := filepath.Join(s.dir, "kept")
	dst := filepath.Join(dir, in.SHA256+component.PackageExt)
	if f, err := os.Open(dst); err == nil {
		h := sha256.New()
		_, err := io.Copy(h, f)
		_ = f.Close()
		if err == nil && hex.EncodeToString(h.Sum(nil)) == in.SHA256 {
			return nil
		}
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	src, err := os.Open(filepath.Join(s.o.Host.PackagesDir(), in.File))
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	b, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(b, h), src)
	if err = errors.Join(err, b.Sync(), b.Close()); err == nil && hex.EncodeToString(h.Sum(nil)) != in.SHA256 {
		err = fmt.Errorf("%s was replaced by hand since it was installed", in.File)
	}
	if err == nil {
		err = os.Rename(b.Name(), dst)
	}
	if err != nil {
		_ = os.Remove(b.Name())
	}
	return err
}

// commit makes what rec has pending the installed release.
func (s *Service) commit(ctx context.Context, rec *Installed) error {
	mine := false
	in, err := s.edit(ctx, rec.ID, false, func(in *Installed) {
		if mine = in.Pending != nil && in.Pending.SHA256 == rec.Pending.SHA256; !mine {
			return
		}
		if in.SHA256 != "" && in.SHA256 != in.Pending.SHA256 {
			old := in.Release
			in.Previous = &old
		}
		in.Release, in.Failed, in.Warned, in.Stopped, in.At = *in.Pending, nil, "", "", s.o.Now()
		in.Pinned = in.Pinned || in.Chosen // an older version was picked on purpose: the next automatic update must not undo that
		unpend(in)
	})
	if err == nil && !mine {
		err = errors.New("its record was changed meanwhile")
	}
	if err != nil {
		return fmt.Errorf("it runs, but that could not be saved: %w. Kild checks it again at its next start", err)
	}
	keep := []string{in.SHA256}
	if in.Previous != nil {
		keep = append(keep, in.Previous.SHA256)
	}
	s.o.Host.PruneUnpacked(rec.ID, keep...)
	s.pruneKept(ctx)
	return nil
}

// rollback puts the version before back and says what happened. rec is the record with Pending still set.
func (s *Service) rollback(ctx context.Context, rec *Installed, before []component.Record, cause error) error {
	failed := &Failure{Version: rec.Pending.Version, Error: sentence(cause.Error()), At: s.o.Now()}
	h := s.o.Host
	if rec.SHA256 == "" { // a first installation: nothing was here
		err := h.TakePackage(ctx, rec.File)
		if err == nil {
			err = s.o.Store.DeleteRecord(ctx, kindInstalled, rec.ID)
		}
		if err != nil {
			return fmt.Errorf("%w. Removing it again failed too: %w. Delete %s in the drop-in folder", cause, err, rec.File)
		}
		return fmt.Errorf("%w. It was removed again", cause)
	}
	// Said first: after a crash resume knows that this was the way back. Without it, it goes back all the same.
	if _, err := s.edit(ctx, rec.ID, false, func(in *Installed) { in.Failed = failed }); err != nil {
		s.log.Error("a failed update could not be written down", "component", rec.ID, "err", err)
	}
	st, err := h.PlacePackage(ctx, filepath.Join(s.dir, "kept", rec.SHA256+component.PackageExt), rec.SHA256, rec.File)
	if err == nil && st.State != component.PackageLoaded {
		err = errors.New(st.Error)
	}
	if err == nil {
		_, err = h.RestoreConfigs(ctx, before)
	}
	open := err != nil // the file or a config is not back: what is needed for that stays, for the next start
	if err == nil {
		err = s.restart(ctx, rec)
	}
	if s.ctx.Err() != nil {
		return errStopping // the next start finds the old file and what is pending, and goes on
	}
	if !open {
		if _, e := s.edit(ctx, rec.ID, false, unpend); e != nil {
			err = errors.Join(err, e)
		}
	} else {
		err = fmt.Errorf("%w. Kild tries again at its next start: check the free space, then restart it (sudo systemctl restart kild)", err)
	}
	if err != nil {
		s.o.Notify(ctx, Notice{Kind: "update_failed", Critical: true, Title: rec.Name + " could not go back to " + rec.Version,
			Body: fmt.Sprintf("The update to %s failed (%s) and so did the way back: %s. Look at its instances in Settings, Components.", failed.Version, failed.Error, err)})
		return fmt.Errorf("%s did not work: %w. Going back to %s failed too: %w. Look at its instances in Settings, Components", failed.Version, cause, rec.Version, err)
	}
	return fmt.Errorf("%s did not work: %w. Kild went back to %s, which runs again. Tell the publisher, or wait for the next version", failed.Version, cause, rec.Version)
}

// restart brings the instances up on the version from before. It gives up when Kild stops.
func (s *Service) restart(ctx context.Context, rec *Installed) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	return s.o.Host.RestartOnto(ctx, rec.ID, rec.Must, setStart.Get(s.o.Config, config.Instance), 0)
}

// interrupted is an installation a crash or a stop left behind.
type interrupted struct {
	rec *Installed
	run *running
}

// claim takes every interrupted installation, so nobody starts another one for the same component before resume is through.
func (s *Service) claim(ctx context.Context) []interrupted {
	all, err := s.installed(ctx)
	if err != nil {
		s.log.Error("installed components could not be read; an interrupted update is looked at at the next start", "err", err)
		return nil
	}
	var out []interrupted
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, in := range all {
		if in.Pending == nil {
			continue
		}
		r := &running{op: Operation{Component: in.ID, Index: in.Index, Version: in.Pending.Version, From: in.Version, Phase: PhaseRestart, StartedAt: s.o.Now()}, cancel: func() {}}
		s.ops[in.ID] = r
		out = append(out, interrupted{in, r})
	}
	return out
}

// resume finishes what claim took, or undoes it. The host has started its instances by now, with
// whichever file is in the folder.
func (s *Service) resume(ctx context.Context, all []interrupted) {
	for _, i := range all {
		err := s.finish(ctx, i.rec)
		if ctx.Err() != nil || s.ctx.Err() != nil {
			return
		}
		s.step(ctx, i.run, func(op *Operation) {
			now := s.o.Now()
			op.Phase, op.FinishedAt = PhaseDone, &now
			if err != nil {
				op.Phase, op.Error = PhaseFailed, "Kild was stopped in the middle of it. "+sentence(err.Error())
			}
		})
		if err != nil {
			s.log.Warn("interrupted component update", "component", i.rec.ID, "version", i.rec.Pending.Version, "err", err)
		}
	}
	s.pruneKept(ctx)
}

func (s *Service) finish(ctx context.Context, in *Installed) error {
	h := s.o.Host
	st, err := h.Package(in.File)
	arrived := err == nil && st.SHA256 == in.Pending.SHA256
	if !arrived && in.SHA256 == "" {
		return errors.Join(s.o.Store.DeleteRecord(ctx, kindInstalled, in.ID), errors.New("nothing was installed. Install it again"))
	}
	before := s.before(ctx, in)
	bg := context.WithoutCancel(ctx)
	if !arrived { // stopped before the new file came, or on the way back
		n, err := h.RestoreConfigs(bg, before)
		if err != nil { // still pending, so the next start tries again
			return fmt.Errorf("the configuration from before could not be restored: %w. Kild tries again at its next start; check the free space, then restart it (sudo systemctl restart kild)", err)
		}
		if n > 0 {
			err = s.restart(bg, in)
		}
		if s.ctx.Err() != nil {
			return errStopping
		}
		if _, e := s.edit(bg, in.ID, false, unpend); err != nil || e != nil {
			return fmt.Errorf("%s could not be brought back completely: %w. Look at its instances in Settings, Components", in.Version, errors.Join(err, e))
		}
		if in.Failed != nil && in.Failed.Version == in.Pending.Version {
			return fmt.Errorf("%s did not work: %s Kild went back to %s", in.Pending.Version, in.Failed.Error, in.Version)
		}
		return fmt.Errorf("%s was not put in place and %s runs as before. Update it again", in.Pending.Version, in.Version)
	}
	if st.State == component.PackageLoaded {
		err = h.WaitServing(ctx, in.Must, time.Time{}, setStart.Get(s.o.Config, config.Instance), setSettle.Get(s.o.Config, config.Instance))
	} else {
		err = errors.New(st.Error)
	}
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err == nil:
		return s.commit(bg, in)
	}
	if err = s.rollback(bg, in, before, err); s.ctx.Err() == nil {
		s.o.Notify(ctx, Notice{Kind: "update_failed", Title: in.Name + " was not updated to " + in.Pending.Version, Body: "Kild was stopped in the middle of the update. " + sentence(err.Error())})
	}
	return err
}

// pruneKept removes kept packages nothing goes back to.
func (s *Service) pruneKept(ctx context.Context) {
	s.kept.Lock()
	defer s.kept.Unlock()
	all, err := s.installed(ctx)
	if err != nil {
		return
	}
	ents, _ := os.ReadDir(filepath.Join(s.dir, "kept"))
	for _, e := range ents {
		sha := strings.TrimSuffix(e.Name(), component.PackageExt)
		if !slices.ContainsFunc(all, func(in *Installed) bool {
			return in.Previous != nil && in.Previous.SHA256 == sha || in.Pending != nil && in.SHA256 == sha
		}) {
			_ = os.Remove(filepath.Join(s.dir, "kept", e.Name()))
		}
	}
}

// edit changes the record of id under a lock. create: also when there is none.
func (s *Service) edit(ctx context.Context, id string, create bool, f func(*Installed)) (*Installed, error) {
	s.records.Lock()
	defer s.records.Unlock()
	in := &Installed{}
	r, err := s.o.Store.GetRecord(ctx, kindInstalled, id)
	switch {
	case err == nil:
		if err := json.Unmarshal(r.Data, in); err != nil {
			return nil, fmt.Errorf("the record of %s is damaged: %w", id, err)
		}
	case !errors.Is(err, domain.ErrNotFound) || !create:
		return nil, err
	}
	in.ID = id
	f(in)
	return in, s.put(ctx, kindInstalled, id, in)
}

// Cancel stops a download. Later there is nothing safe to cancel.
func (s *Service) Cancel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.ops[id]
	switch {
	case r == nil || r.op.FinishedAt != nil:
		return refuse(http.StatusConflict, "not_running", "Nothing to cancel", "%s is not being installed.", id)
	case r.op.Phase != PhaseDownload:
		return refuse(http.StatusConflict, "too_late", "Too late to cancel", "%s is downloaded and being put in place. If it does not work, Kild goes back on its own.", id)
	}
	r.cancel()
	return nil
}

// Pin keeps id on its version, or lets automatic updates move it again.
func (s *Service) Pin(ctx context.Context, id string, on bool) error {
	_, err := s.edit(ctx, id, false, func(in *Installed) { in.Pinned = on })
	if errors.Is(err, domain.ErrNotFound) {
		return refuse(http.StatusNotFound, "not_installed", "Not installed", "%s was not installed from an index, so there is no version to pin.", id)
	}
	if err == nil {
		s.o.Changed(ctx, nil)
	}
	return err
}

// HoldFile is Hold for the component a file in the drop-in folder belongs to: by the record of its
// installation, else id, what the file says. The file may be gone or unreadable.
func (s *Service) HoldFile(ctx context.Context, file, id string) (release func(), err error) {
	all, err := s.installed(ctx)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(all, func(in *Installed) bool { return in.File == file }); i >= 0 {
		id = all[i].ID
	}
	if id == "" {
		return func() {}, nil
	}
	return s.Hold(id)
}

// Hold keeps installations of id away until release is called, for whoever removes or replaces its file.
func (s *Service) Hold(id string) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.ops[id]; r != nil && r.op.FinishedAt == nil {
		return nil, refuse(http.StatusConflict, "already_running", "Being installed right now", "%s %s is being installed. Wait for it to finish.", id, r.op.Version)
	}
	if s.held[id] {
		return nil, refuse(http.StatusConflict, "already_running", "Being changed right now", "%s is being removed or its file is being replaced. Try again in a moment.", id)
	}
	s.held[id] = true
	return func() { s.mu.Lock(); defer s.mu.Unlock(); delete(s.held, id) }, nil
}

// Forget drops the record of a package file that is gone and says whose it was.
func (s *Service) Forget(ctx context.Context, file string) (id string, err error) {
	all, err := s.installed(ctx)
	if err != nil {
		return "", err
	}
	for _, in := range all {
		if in.File != file {
			continue
		}
		if err := s.o.Store.DeleteRecord(ctx, kindInstalled, in.ID); err != nil {
			return "", err
		}
		s.mu.Lock()
		delete(s.ops, in.ID)
		s.mu.Unlock()
		s.o.Host.PruneUnpacked(in.ID)
		s.pruneKept(ctx)
		s.o.Changed(ctx, nil)
		return in.ID, nil
	}
	return "", nil
}

// checkInstalled reports what a fresh list says about installed versions, once each.
func (s *Service) checkInstalled(ctx context.Context) {
	all, err := s.installed(ctx)
	if err != nil {
		s.log.Error("installed components could not be read; revocations are not looked at", "err", err)
		return
	}
	stop := setRevoked.Get(s.o.Config, config.Instance) == "stop"
	for _, in := range all {
		s.mu.Lock()
		rev := s.revoked(in)
		r := s.ops[in.ID]
		busy := r != nil && r.op.FinishedAt == nil
		s.mu.Unlock()
		if rev == nil || in.Version == "" || busy {
			continue
		}
		mark := in.Version + " " + rev.Type
		told, stopped := in.Warned == mark, in.Stopped == in.Version
		if told && (stopped || !stop) {
			continue
		}
		now := "It is still running, because stopping it could take your sites down. "
		if stopped {
			now = "Its instances were stopped before. "
		} else if stop {
			now, stopped = "Its instances were stopped (component.index.revoked_action). ", true
			for _, r := range s.o.Host.InstancesOf(in.ID) {
				if !r.Enabled {
					continue
				}
				if err := s.o.Host.Stop(ctx, r.ID); err != nil {
					s.log.Error("an instance of a revoked component could not be stopped; the next check tries again", "component", in.ID, "instance", r.Name, "err", err)
					now, stopped = fmt.Sprintf("Stopping %s failed (%v): stop it yourself. ", r.Name, err), false
				}
			}
		}
		if _, err := s.edit(ctx, in.ID, false, func(x *Installed) {
			if x.Warned = mark; stopped {
				x.Stopped = in.Version
			}
		}); err != nil {
			s.log.Error("a revocation was reported but not remembered", "component", in.ID, "err", err)
		}
		if told && !stopped {
			continue // said before; the log has the new failure
		}
		fix := "There is no fixed version yet. Go back to an older version or switch to another component in Settings, Components."
		if rev.Fixed != "" {
			fix = "Update to " + rev.Fixed + ": kild components update " + in.ID
		}
		if rev.Type == "malware" {
			fix = "It contains harmful code: stop it now, then change every secret it could see. " + fix
		}
		s.log.Warn("an installed component was revoked", "component", in.ID, "version", in.Version, "reason", rev.Reason)
		s.o.Notify(ctx, Notice{Kind: "revoked", Critical: true, Title: in.Name + " " + in.Version + " was withdrawn", Body: sentence(rev.Reason) + " " + now + fix})
	}
	s.mu.Lock()
	var frozen []loaded // copies: a refresh may replace what is in s.sources meanwhile
	for _, l := range s.sources {
		if s.state(l) == StateFrozen && l.rec.Frozen != l.rec.Version {
			l.rec.Frozen = l.rec.Version
			frozen = append(frozen, *l)
		}
	}
	s.mu.Unlock()
	for _, l := range frozen {
		_ = s.put(ctx, kindSource, l.src.id(), l.rec)
		s.o.Notify(ctx, Notice{Kind: "frozen", Title: "The component index " + l.rec.Name + " may be frozen",
			Body: fmt.Sprintf("It expired on %s and no newer one arrived, so new versions and safety warnings may be missing. If this server's clock is right, the index or a mirror in between is stuck. Check component.index.urls, or ask its owner. Automatic updates from it are paused.", l.doc.Expires.UTC().Format("2 Jan 2006"))})
	}
}

// autoUpdate starts the updates that need nobody's decision.
func (s *Service) autoUpdate(ctx context.Context) {
	if !setAuto.Get(s.o.Config, config.Instance) || !Flag.On(s.o.Config, config.Instance) {
		return
	}
	list, err := s.List(ctx)
	if err != nil {
		s.log.Error("automatic component updates", "err", err)
		return
	}
	for _, it := range list.Items {
		if why := s.holds(it, list.Sources); why != "" {
			if it.Update {
				s.log.Info("component update waits", "component", it.ID, "version", it.Latest.Version, "why", why)
			}
			continue
		}
		if _, err := s.Install(ctx, it.ID, Request{Index: it.Index, Version: it.Latest.Version, Automatic: true}); err != nil {
			s.log.Warn("automatic component update", "component", it.ID, "err", err)
		}
	}
}

// holds says why an item is not updated without being asked.
func (s *Service) holds(it Item, srcs []Source) string {
	switch {
	case !it.Update:
		return "no update"
	case it.Installed.Pinned:
		return "it is pinned"
	case len(it.Latest.New) > 0:
		return "it asks for more permissions"
	case it.KeyChanged != "":
		return "its publisher's key was replaced without the old one's signature"
	case it.Installed.Failed != nil && it.Installed.Failed.Version == it.Latest.Version:
		return "it failed before"
	case !slices.ContainsFunc(srcs, func(x Source) bool { return x.Name == it.Index && x.State == StateReady }):
		return "its index is out of date"
	case it.Installed.Revoked == nil && s.o.Now().Sub(it.Latest.Published) < setAutoDelay.Get(s.o.Config, config.Instance):
		return "it is too new (component.index.auto_update_delay)"
	}
	return ""
}

// sentence makes a Go error readable: a capital letter first.
func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
