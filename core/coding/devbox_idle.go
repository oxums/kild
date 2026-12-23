package coding

// Dev boxes in the background (D292, D294): after a restart, setups and
// prebuilds the old process was running are failed and cleaned up; every
// devbox.idle.probe_interval running dev boxes are checked for activity the
// sandbox timer cannot see (an open connection to the editor or a forwarded
// port, busy CPU), their stored state follows a sandbox the idle timer
// paused, and owners who left the project lose their dev boxes (stopped at
// once, deleted after devbox.member_grace). The same pass finishes stops that
// got no clear answer, and forwards ports that could not be before. Shells and SSH sessions already freeze the sandbox timer
// (D151), so they need no probe.

import (
	"bufio"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// Open recovers from a restart and starts the activity probe.
func (d *Devboxes) Open(ctx context.Context) {
	d.recover(ctx)
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		for {
			every := SetDevProbeEvery.Get(d.Config, config.Instance)
			select {
			case <-d.base.Done():
				return
			case <-time.After(every):
			}
			d.Probe(d.base)
		}
	}()
}

// Close cancels setups, prebuilds and the probe, and waits for them.
func (d *Devboxes) Close() {
	d.stop()
	d.wg.Wait()
}

// recover fails what a restart interrupted: its goroutine was in the old process.
func (d *Devboxes) recover(ctx context.Context) {
	recs, err := d.list(ctx, store.RecordFilter{Kind: KindDevbox})
	if err != nil {
		d.Log.Warn("devbox: recover", "err", err)
		return
	}
	for _, r := range recs {
		switch r.State {
		case DevCreating, DevSettingUp:
			r.State, r.Step, r.Message = DevSetupFailed, "", "Kild restarted during its setup, so the setup stopped. Rebuild sets it up again (its files are kept)."
		case DevStarting:
			r.State, r.Message = DevStopped, "Kild restarted while it was starting. Start it again."
		default: // Probe finishes a stop, once what runs sandboxes is up again
			continue
		}
		r.Gen++
		if err := d.save(ctx, r); err != nil {
			d.Log.Warn("devbox: recover", "devbox", r.ID, "err", err)
		}
	}
	pbs, err := d.listPrebuilds(ctx, nil)
	if err != nil {
		d.Log.Warn("devbox: recover prebuilds", "err", err)
		return
	}
	for _, p := range pbs {
		if p.State != PrebuildBuilding {
			continue
		}
		// Its sandbox and volume hold a half-made setup: nothing of it is used.
		d.clear(ctx, p)
		now := d.Now().UTC()
		p.State, p.Step, p.FinishedAt = PrebuildFailed, "", &now
		p.Message = "Kild restarted during this prebuild, so it stopped and its half-made sandbox and volume are deleted. The next push to the branch, or Run now, prebuilds it again."
		if err := d.savePrebuild(ctx, p); err != nil {
			d.Log.Warn("devbox: recover prebuilds", "prebuild", p.ID, "err", err)
		}
	}
}

// clearLeft deletes what failed prebuilds still hold because it could not be
// deleted before (what runs sandboxes was not up yet after a restart).
func (d *Devboxes) clearLeft(ctx context.Context) {
	pbs, err := d.listPrebuilds(ctx, nil)
	if err != nil {
		d.Log.Warn("devbox: prebuilds", "err", err)
		return
	}
	for _, p := range pbs {
		if p.State == PrebuildFailed && p.holds() && d.clear(ctx, p) {
			if err := d.savePrebuild(ctx, p); err != nil {
				d.Log.Warn("devbox: saving a prebuild", "prebuild", p.ID, "err", err)
			}
		}
	}
}

// Probe runs one activity and membership pass (Open runs it every devbox.idle.probe_interval).
func (d *Devboxes) Probe(ctx context.Context) {
	recs, err := d.list(ctx, store.RecordFilter{Kind: KindDevbox})
	if err != nil {
		d.Log.Warn("devbox: probe", "err", err)
		return
	}
	d.clearLeft(ctx)
	ws := map[string]string{} // project → workspace, one read per project
	allowed := map[string]bool{}
	for _, r := range recs {
		if ctx.Err() != nil {
			return
		}
		w, ok := ws[r.ProjectID]
		if !ok {
			if env, err := d.envOf(ctx, r.ProjectID, r.EnvironmentID); err == nil {
				w = env.WorkspaceID
			}
			ws[r.ProjectID] = w
		}
		env := r.env(w)
		if d.nodeGone(r) {
			_, _ = d.change(ctx, r.ID, func(*devRecord) {}) // begin lets go of it
			continue
		}
		if d.member(ctx, r, env, allowed) {
			d.activity(ctx, r, env)
		}
		if r.unforwarded() {
			d.wg.Go(func() { d.forwardAgain(ctx, r.ID) })
		}
		if r.State == DevStopping {
			d.wg.Go(func() { d.stopAgain(ctx, r.ID, env) }) // saving one can take long, and must not hold up the others
		}
	}
}

// stopAgain finishes a stop that got no clear answer, or that a restart cut off.
func (d *Devboxes) stopAgain(ctx context.Context, id string, env DevEnv) {
	l := d.mutex(id)
	if !l.TryLock() {
		return // an operation is at work on it
	}
	defer l.Unlock()
	r, err := d.load(ctx, d.Store, id)
	if err != nil || r.State != DevStopping {
		return
	}
	before := r.State + r.Message
	err = d.stopNow(ctx, env, r, r.State)
	if before == r.State+r.Message {
		return
	}
	if err != nil {
		d.Log.Info("devbox: stopping it again", "devbox", id, "state", r.State, "err", err)
	}
	if err := d.save(context.WithoutCancel(ctx), r); err != nil {
		d.Log.Warn("devbox: saving a stop", "devbox", id, "err", err)
	}
}

// member applies membership (D294); false: the dev box was stopped or deleted.
func (d *Devboxes) member(ctx context.Context, r *devRecord, env DevEnv, cache map[string]bool) bool {
	if d.Allowed == nil {
		return true
	}
	k := r.OwnerID + "|" + r.EnvironmentID
	ok, seen := cache[k]
	if !seen {
		var err error
		if ok, err = d.Allowed(ctx, r.OwnerID, r.EnvironmentID); err != nil {
			return true // unknown: change nothing
		}
		cache[k] = ok
	}
	if ok {
		if r.RemovedAt != nil { // they came back
			_, _ = d.change(ctx, r.ID, func(r *devRecord) {
				if r.RemovedAt = nil; r.State == DevStopped {
					r.Message = stoppedMsg
				}
			})
		}
		return true
	}
	now := d.Now().UTC()
	grace := SetDevMemberGrace.Get(d.Config, env.chain())
	if r.RemovedAt == nil {
		r.RemovedAt = &now
		if c, err := d.change(ctx, r.ID, func(r *devRecord) {
			if r.RemovedAt = &now; r.State != DevStopped {
				r.State, r.Step, r.Message = DevStopping, "", "Its owner no longer has access to the project. Saving its memory and files."
			}
		}); err == nil {
			r.State = c.State // Probe stops it next
		}
	}
	if now.Sub(*r.RemovedAt) >= grace {
		if err := d.Delete(ctx, r.ID); err != nil {
			d.Log.Warn("devbox: deleting a removed member's dev box", "devbox", r.ID, "err", err)
		}
	}
	return false
}

// change runs f on the dev box as an operation: under its lock, after its job.
func (d *Devboxes) change(ctx context.Context, id string, f func(r *devRecord)) (*devRecord, error) {
	r, unlock, err := d.begin(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	f(r)
	return r, d.save(ctx, r)
}

// activity keeps a running dev box up while something uses it, and records
// that the idle timer stopped it.
func (d *Devboxes) activity(ctx context.Context, r *devRecord, env DevEnv) {
	if r.State != DevRunning || r.SandboxID == "" {
		return
	}
	sb, err := d.Boxes.Get(ctx, r.SandboxID)
	if err != nil {
		return
	}
	switch sb.State {
	case sandbox.StatePaused:
		d.syncStopped(ctx, r, "Stopped after it was idle for devbox.idle_timeout. Start picks up where it left off.")
		return
	case sandbox.StateFailed, sandbox.StateStopped:
		d.syncStopped(ctx, r, "Its sandbox "+sb.State+" ("+sb.Message+"). Start sets it up again from "+r.source()+".")
		return
	case sandbox.StateRunning:
	default:
		return
	}
	if sb.Timer == nil || sb.Timer.State != sandbox.TimerTicking {
		return // a shell, SSH session or hold already keeps it up
	}
	if busy, _ := d.busy(ctx, r, sb, env); busy {
		if _, err := d.Boxes.KeepAlive(ctx, r.SandboxID); err != nil {
			d.Log.Debug("devbox: keep alive", "devbox", r.ID, "err", err)
		}
	}
}

// syncStopped records a stop the sandbox did on its own (so quotas count it).
func (d *Devboxes) syncStopped(ctx context.Context, r *devRecord, msg string) {
	unlock := d.lock(r.ID)
	defer unlock()
	cur, err := d.load(ctx, d.Store, r.ID)
	if err != nil || cur.State != DevRunning || cur.SandboxID != r.SandboxID {
		return
	}
	now := d.Now().UTC()
	cur.State, cur.Message, cur.StoppedAt = DevStopped, msg, &now
	_ = d.save(ctx, cur)
}

// busy reports why a dev box is in use: "cpu" or "port N" ("" : idle).
func (d *Devboxes) busy(ctx context.Context, r *devRecord, sb *sandbox.Sandbox, env DevEnv) (bool, string) {
	chain := env.chain()
	if min := SetDevCPUActive.Get(d.Config, chain); min > 0 && d.CPU != nil {
		if v, ok := d.CPU(sb.ID); ok && v >= min {
			return true, "cpu"
		}
	}
	if !SetDevPortsActive.Get(d.Config, chain) || len(r.Ports) == 0 {
		return false, ""
	}
	ports := map[int]bool{}
	for _, p := range r.Ports {
		ports[p.Port] = true
	}
	res, err := d.Boxes.Run(ctx, sb.ID, sandbox.SandboxExec{Args: []string{"cat", "/proc/net/tcp", "/proc/net/tcp6"}, TimeoutMs: 10_000, Quiet: true})
	if err != nil || res == nil {
		return false, ""
	}
	if p := establishedOn(res.Stdout, ports); p != 0 {
		return true, "port " + strconv.Itoa(p)
	}
	return false, ""
}

// establishedOn answers the first port of ports with an established TCP
// connection in /proc/net/tcp{,6} text (0: none). Lines look like
// "  0: 0100007F:3419 0100007F:C2D6 01 ...": local address, remote, state (01 = ESTABLISHED).
func establishedOn(procNet string, ports map[int]bool) int {
	sc := bufio.NewScanner(strings.NewReader(procNet))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 4 || f[3] != "01" {
			continue
		}
		i := strings.LastIndexByte(f[1], ':')
		if i < 0 {
			continue
		}
		p, err := strconv.ParseUint(f[1][i+1:], 16, 16)
		if err == nil && ports[int(p)] {
			return int(p)
		}
	}
	return 0
}

// ---- git credential helper ----

// ErrBadDevToken: the helper's token is not a dev box's current one.
var ErrBadDevToken = errors.New("bad dev box token")

// GitCredential answers git's credential helper (git-credential(1) format:
// key=value lines) for the dev box whose token this is. op is the helper's
// action (empty: get). get: its owner's personal credential for the host
// (D306, within devbox.git.personal_scope), so pushes work, else a fresh
// short-lived read credential from its source provider, only for its own
// repository's host and path; another host or repository gets an empty
// answer, so git asks its next helper. erase (git got a 401 with it) marks
// the personal credential refused; store (it worked) clears that. Git
// ignores what store and erase answer.
func (d *Devboxes) GitCredential(ctx context.Context, token, op, input string) (string, error) {
	id, _, ok := strings.Cut(strings.TrimPrefix(token, "kdbx_"), ".")
	if !strings.HasPrefix(token, "kdbx_") || !ok || id == "" {
		return "", ErrBadDevToken
	}
	r, err := d.load(ctx, d.Store, id)
	if err != nil {
		return "", ErrBadDevToken
	}
	if r.TokenHash == "" || subtle.ConstantTimeCompare([]byte(tokenHash(token)), []byte(r.TokenHash)) != 1 || r.RemovedAt != nil {
		return "", ErrBadDevToken
	}
	if d.Allowed != nil {
		if ok, err := d.Allowed(ctx, r.OwnerID, r.EnvironmentID); err != nil || !ok {
			return "", ErrBadDevToken
		}
	}
	in := map[string]string{}
	for _, l := range strings.Split(input, "\n") {
		if k, v, ok := strings.Cut(strings.TrimRight(l, "\r"), "="); ok {
			in[strings.TrimSpace(k)] = v
		}
	}
	personal, host, plain, err := d.personalFor(ctx, r, in)
	if err != nil {
		return "", err
	}
	now := d.Now().UTC()
	switch op {
	case "", "get":
	case "erase", "store":
		if personal == nil || !tokenMatches(in["password"], plain) {
			return "", nil
		}
		return "", d.touchGitCred(ctx, r.OwnerID, host, personal.Token, func(c *gitCredRecord) (bool, bool) {
			if op == "erase" {
				c.RejectedAt = &now
				return true, true
			}
			if c.RejectedAt == nil {
				return false, false
			}
			c.RejectedAt = nil
			return true, true
		})
	default:
		return "", nil // git-credential(1): ignore what is not supported
	}
	if personal != nil {
		if personal.LastUsedAt == nil || now.Sub(*personal.LastUsedAt) >= SetDevGitUsedEvery.Get(d.Config, config.Instance) {
			if err := d.touchGitCred(ctx, r.OwnerID, host, personal.Token, func(c *gitCredRecord) (bool, bool) { c.LastUsedAt = &now; return true, false }); err != nil {
				d.Log.Warn("could not save a git credential's last use", "user", r.OwnerID, "host", host, "err", err)
			}
		}
		return fmt.Sprintf("username=%s\npassword=%s\n", firstNonEmpty(personal.Username, DefaultGitUsername), plain), nil
	}
	cred, err := d.credential(ctx, r.Source, r.Repository)
	if err != nil {
		return "", err
	}
	if !credentialFor(cred.CloneUrl, in) {
		return "", nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "username=%s\npassword=%s\n", cred.Username, cred.Password)
	if cred.ExpiresAtMs > 0 {
		fmt.Fprintf(&b, "password_expiry_utc=%d\n", cred.ExpiresAtMs/1000)
	}
	return b.String(), nil
}

// credentialFor reports whether git asks for the clone URL's host (and its
// path, when git sends one: credential.useHttpPath).
func credentialFor(cloneURL string, in map[string]string) bool {
	rest, ok := strings.CutPrefix(cloneURL, "https://")
	if !ok || in["protocol"] != "https" {
		return false
	}
	host, p, _ := strings.Cut(rest, "/")
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	}
	if !strings.EqualFold(host, in["host"]) {
		return false
	}
	want, ok := in["path"]
	if !ok {
		return true
	}
	norm := func(s string) string { return strings.ToLower(strings.TrimSuffix(strings.Trim(s, "/"), ".git")) }
	return norm(want) == norm(p)
}
