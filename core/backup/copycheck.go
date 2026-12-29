package backup

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/registry"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// CopyCheck is a database whose volumes were cloned from their snapshots.
type CopyCheck struct {
	Owner string // the record it is for (LabelBackup): what a crash leaves behind is found by it
	ID    string // of its container
	// Whose image, variables and mounts it starts with.
	EnvironmentID, ResourceID, DeploymentID string
	// Volumes is the driver's id of the clone of each volume that deployment mounted.
	Volumes map[string]string
	// Login gives the database that deployment's own password (Postgres; the others keep what they have).
	Login bool
}

// CheckCopy starts the database on its clones once, out of everybody's reach,
// and stops it again. Clones are what a power cut would leave: a database recovers
// from that, and one that does not has to be found while the one in use still runs.
//
// Postgres starts with the quiet settings a restored copy has (core/pitr). MySQL,
// MariaDB and MongoDB start as their service does, in a container without a
// network. The others are left alone: their servers begin with nothing rather
// than complain, so a start would prove nothing.
func (s *Service) CheckCopy(ctx context.Context, q CopyCheck) (found string, err error) {
	l, err := s.LiveOf(ctx, q.EnvironmentID, q.ResourceID, q.DeploymentID)
	if err != nil {
		return "", err
	}
	t := l.t
	eng, _ := Detect(t.res, t.image)
	if eng == nil || eng.Mode != "exec" {
		return "", nil
	}
	postgres := eng.Name == "postgres"
	if postgres && s.pitr == nil {
		return "", errNoPITR
	}
	cc, _, err := s.container(t)
	if err != nil {
		return "", err
	}
	v, _, err := s.volumes(t)
	if err != nil {
		return "", err
	}
	env, err := s.openEnvOf(ctx, t)
	if err != nil {
		return "", err
	}
	var mounts []HelperMount
	for _, m := range t.snap.Volumes {
		if q.Volumes[m.VolumeID] == "" {
			return "", problemf("copy_incomplete", "The copy of "+t.res.Name+" is not complete", "There is no copy of its volume "+m.Name+", so it can't be started.", "Pick a moment that has all of its volumes.", nil)
		}
		mounts = append(mounts, HelperMount{Volume: q.Volumes[m.VolumeID], Path: m.MountPath, ReadOnly: m.ReadOnly})
	}
	set := s.settings(ctx, t.env.ProjectID, t.env.ID)
	ready := setReadyTimeout.Get(s.cfg, set)
	drop := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ready)
		defer cancel()
		err := l.DropHelper(ctx, q.Owner, q.ID)
		for _, m := range mounts {
			err = errors.Join(err, l.Release(ctx, m.Volume, q.ID))
		}
		return err
	}
	if err := drop(); err != nil { // one that ran when Kild stopped
		return "", err
	}
	defer func() { err = errors.Join(err, drop()) }()
	proc := deploy.ProcessOf(t.res)
	if postgres {
		proc = runs(sleeper)
	}
	w, err := s.startMounted(registry.InProject(ctx, t.env.ProjectID), cc, v, q.ID, t.image, env, proc, mounts, q.Owner, t.resID, runsAs(t), setStartTimeout.Get(s.cfg, set))
	if err != nil {
		return "", err
	}
	look := func() error {
		if eng.Facts == "" {
			return nil
		}
		out, r, err := execText(ctx, cc, w.handle, eng.Facts, nil, nil)
		if err != nil {
			return err
		}
		if r.Code != 0 && postgres { // the others may only refuse the password: they answer, which is what counts
			return problemf("copy_unreadable", "The copy of "+t.res.Name+" can't be read", lastLines(r.Stderr, 3), "Pick another moment.", nil)
		}
		found = strings.TrimSpace(out)
		if !q.Login || eng.Post == "" {
			return nil
		}
		if r, err := execIn(ctx, cc, w.handle, eng.Post, nil, nil, nil, nil); err != nil {
			return err
		} else if r.Code != 0 {
			return problemf("post_restore_failed", t.res.Name+"'s password could not be set in the copy", lastLines(r.Stderr, 3), "Check its variables, then start again.", nil)
		}
		return nil
	}
	if postgres {
		return found, s.pitr.Try(ctx, l, &Workload{Client: cc, Handle: w.handle}, q.ID, commandSettings(specOf(t.res).Config.StartCommand), look)
	}
	if err := s.waitReady(ctx, cc, w.handle, eng, nil, ready); err != nil {
		return "", err
	}
	if err := look(); err != nil {
		return "", err
	}
	// It writes its pages out before it ends.
	if _, err := cc.Stop(ctx, connect.NewRequest(&containerv1.StopRequest{Handle: w.handle, GracePeriodMs: uint32(min(ready, time.Hour).Milliseconds())})); err != nil { //nolint:gosec // capped
		return "", fmt.Errorf("stop the copy of %s: %s", t.res.Name, connectMsg(err))
	}
	return found, nil
}

// reSetting is a server setting on Postgres' command line that it may not start without.
var reSetting = regexp.MustCompile(`(?:-c\s*|--)(shared_preload_libraries|max_prepared_transactions)\s*=\s*("[^"]*"|'[^']*'|\S+)`)

func commandSettings(cmd string) map[string]string {
	out := map[string]string{}
	for _, m := range reSetting.FindAllStringSubmatch(cmd, -1) {
		out[m[1]] = strings.Trim(m[2], `"'`)
	}
	return out
}
