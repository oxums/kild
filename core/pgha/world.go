package pgha

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/pitr"
	"github.com/lu2000luk/kild/core/store"
)

// Containers is World over the container backends and volume drivers.
type Containers struct {
	Backups *backup.Service
	Store   store.Store
	// Grace is how long a server gets to end cleanly.
	Grace func(ctx context.Context, projectID, envID string) time.Duration
	// Node is the machine a resource runs on, "" for the server's own.
	Node func(ctx context.Context, envID, resID string) string
}

// ready is a database that can be asked.
func (c Containers) ready(ctx context.Context, envID, resID string) (*backup.Live, *backup.Workload, error) {
	l, err := c.Backups.LiveMember(ctx, envID, resID)
	if err != nil {
		return nil, nil, err
	}
	switch {
	case !l.Postgres:
		return nil, nil, refuse("not_postgres", l.Name+" is not a Postgres database", "Groups are for Postgres. Other engines have templates with replicas of their own.", "Look for one in the catalog (kild templates --category database).", nil)
	case l.VolumeKey == "":
		return nil, nil, refuse("no_volume", l.Name+" has no volume", "Its data lives in its container and is gone with it.", "Attach a volume, deploy, then try again.", nil)
	case l.DeploymentID == "" || l.Asleep:
		return nil, nil, refuse("not_running", l.Name+" is not running", "The check asks the running database.", "Start it (deploy it, or resume it), then try again.", nil)
	}
	w, err := l.Workload(ctx)
	return l, w, err
}

func run(ctx context.Context, w *backup.Workload, script string, env map[string]string, in string) (string, error) {
	var out bytes.Buffer
	code, stderr, err := w.Exec(ctx, script, env, strings.NewReader(in), &out, nil)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("it answered with an error: %s", short(stderr))
	}
	return strings.TrimSpace(out.String()), nil
}

// Facts implements World.
func (c Containers) Facts(ctx context.Context, envID, resID string) (*Facts, error) {
	l, w, err := c.ready(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	env, err := l.Vars(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := run(ctx, w, scriptSQL, env, factsSQL)
	if err != nil {
		return nil, refuse("login_failed", "Kild can't ask "+l.Name+" about itself", err.Error(), "Look at its logs, and check that POSTGRES_USER and POSTGRES_PASSWORD are what the database has, then try again.", err)
	}
	f, err := readFacts(raw)
	if err != nil {
		return nil, err
	}
	f.Name, f.Image, f.DeploymentID, f.VolumeID, f.MountPath, f.Node = l.Name, l.Image, l.DeploymentID, l.VolumeID(), l.MountPath, c.Node(ctx, envID, resID)
	with := func(k, v string) map[string]string {
		m := map[string]string{k: v}
		for k, v := range env {
			m[k] = v
		}
		return m
	}
	if raw, err = run(ctx, w, scriptExtensions, with("KILD_SQL", extensionsSQL), ""); err != nil {
		return nil, fmt.Errorf("list the extensions of %s: %w", l.Name, err)
	}
	for _, line := range strings.Split(raw, "\n") {
		var p [2]string
		if json.Unmarshal([]byte(line), &p) == nil && p[1] != "" {
			f.Extensions[p[1]] = append(f.Extensions[p[1]], p[0])
		}
	}
	if raw, err = run(ctx, w, scriptLibc, map[string]string{"KILD_DIR": f.DataDir}, ""); err != nil {
		return nil, err
	}
	f.Libc, _, _ = strings.Cut(raw, "\n")
	f.WalLink, f.Cluster = strings.Contains(raw, "wal-link"), l.InCluster()
	f.Used, f.Size, f.Free, _ = l.Usage(ctx) // a driver that can't tell stops nothing
	return f, nil
}

func helperID(resID string) string { return "kild-ha-" + strings.ToLower(resID) }

// helper runs f in a container of image next to a resource, with its volume when mount is set.
func (c Containers) helper(ctx context.Context, l *backup.Live, member, image string, mount bool, f func(w *backup.Workload) (string, error)) (string, error) {
	id := helperID(member)
	mounts := []backup.HelperMount{{Volume: l.VolumeKey}} // on its machine, which has the image then
	if mount {
		mounts[0].Path = l.MountPath
	}
	if err := l.DropHelper(ctx, id, ""); err != nil { // an earlier try left it
		return "", err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := l.DropHelper(cctx, id, ""); err == nil && mount {
			_ = l.Release(cctx, l.VolumeKey, id)
		}
	}()
	if mount {
		_ = l.Release(ctx, l.VolumeKey, id)
	}
	w, err := l.Helper(ctx, id, id, image, mounts)
	if err != nil {
		return "", err
	}
	return f(w)
}

// Image implements World.
func (c Containers) Image(ctx context.Context, envID, resID, image string, f *Facts) (*ImageFacts, error) {
	l, err := c.Backups.LiveMember(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	raw, err := c.helper(ctx, l, resID, image, false, func(w *backup.Workload) (string, error) { return run(ctx, w, scriptImage, nil, "") })
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, refuse("image_missing", "The group's image can't be started: "+image, err.Error(),
			"Check that it is published and that this machine may pull it. "+f.build(), err)
	}
	return readImage(raw), nil
}

func readImage(raw string) *ImageFacts {
	f := &ImageFacts{}
	for _, line := range strings.Split(raw, "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch k {
		case "patroni":
			f.Patroni = v
		case "major":
			_, _ = fmt.Sscanf(v, "%d", &f.Major)
		case "libc":
			f.Libc = v
		case "control":
			f.Controls = append(f.Controls, v)
		case "library":
			f.Libraries = append(f.Libraries, v)
		}
	}
	return f
}

// Backup implements World.
func (c Containers) Backup(ctx context.Context, envID, resID, id string) (string, bool, error) {
	if id == "" {
		b, _, err := c.Backups.BackupNow(ctx, backup.Request{EnvironmentID: envID, ResourceID: resID, Note: "Before high availability"})
		if err != nil {
			return "", false, err
		}
		return b.ID, false, nil
	}
	b, err := c.Store.GetBackup(ctx, id)
	if err != nil {
		return id, false, err
	}
	switch b.State {
	case store.BackupSucceeded:
		_, err := c.Backups.Pin(ctx, id, true)
		return id, true, err
	case store.BackupQueued, store.BackupRunning:
		return id, false, nil
	}
	why := string(b.State)
	if b.Error != nil {
		why = b.Error.What + ". " + b.Error.Why + " " + b.Error.Fix
	}
	return id, false, refuse("backup_failed", "The backup before the conversion failed", why, "Fix that (kild backup show "+id+"), then start again. Nothing was changed.", nil)
}

// Inside implements World.
func (c Containers) Inside(ctx context.Context, envID, member, script string, env map[string]string) (string, error) {
	l, err := c.Backups.LiveMember(ctx, envID, member)
	if err != nil {
		return "", err
	}
	w, err := l.Workload(ctx)
	if err != nil {
		return "", err
	}
	return run(ctx, w, script, env, "")
}

// SQL implements World.
func (c Containers) SQL(ctx context.Context, envID, member, sql string) (string, error) {
	l, err := c.Backups.LiveMember(ctx, envID, member)
	if err != nil {
		return "", err
	}
	w, err := l.Workload(ctx)
	if err != nil {
		return "", err
	}
	env, err := l.Vars(ctx)
	if err != nil {
		return "", err
	}
	return run(ctx, w, scriptSQL, env, sql)
}

// Lines implements World.
func (c Containers) Lines(ctx context.Context, envID string, parts []string) (Dial, error) {
	live, err := c.Backups.LiveMembers(ctx, envID, parts)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, part string, port uint32) (net.Conn, error) {
		l := live[part]
		if l == nil {
			return nil, fmt.Errorf("%w: %s is not in the project", store.ErrNotFound, part)
		}
		w, err := l.Workload(ctx)
		if err != nil {
			return nil, err
		}
		return pitr.Dial(ctx, w, port)
	}, nil
}

// Hurry implements World.
func (c Containers) Hurry(ctx context.Context, envID, resID, dataDir string) (func(context.Context), error) {
	l, err := c.Backups.LiveMember(ctx, envID, resID)
	if err != nil {
		return nil, err
	}
	w, err := l.Workload(ctx)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) {
		_, _ = run(ctx, w, scriptHurry, map[string]string{"KILD_DATA": dataDir}, "")
	}, nil // it ends with the container
}

// stopped is a resource whatever its last deployment is now; with a volume, as
// it last had that one: after a change that was undone its newest had another.
func (c Containers) stopped(ctx context.Context, envID, resID, volume string) (*backup.Live, error) {
	ds, err := c.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID}, store.Page{Limit: 20})
	if err != nil {
		return nil, err
	}
	for _, d := range ds.Items { // the newest one that got as far as a container
		if d.State == domain.DeployCancelled || d.State == domain.DeploySkipped {
			continue
		}
		if l, err := c.Backups.LiveOf(ctx, envID, resID, d.ID); err != nil || volume == "" || l.VolumeID() == volume {
			return l, err
		}
	}
	return nil, fmt.Errorf("%w: %s was never deployed", store.ErrNotFound, resID)
}

// Gone implements World.
func (c Containers) Gone(ctx context.Context, envID, resID string) error {
	ds, err := c.Store.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID}, store.Page{Limit: 20})
	if err != nil {
		return err
	}
	for i, d := range ds.Items {
		if d.State == domain.DeployCancelled || d.State == domain.DeploySkipped || i > 0 && d.State.Terminal() && d.State != domain.DeployRemoved {
			continue
		}
		l, err := c.Backups.LiveOf(ctx, envID, resID, d.ID)
		if err != nil {
			return err
		}
		if err := l.StopRest(ctx, c.Grace(ctx, l.ProjectID, envID)); err != nil {
			return err
		}
	}
	return nil
}

// Volume implements World.
func (c Containers) Volume(ctx context.Context, envID string, member Part, image, script string, env map[string]string) (string, error) {
	l, err := c.stopped(ctx, envID, member.ID, member.Volume)
	if err != nil {
		return "", err
	}
	return c.helper(ctx, l, member.ID, image, true, func(w *backup.Workload) (string, error) { return run(ctx, w, script, env, "") })
}

// DropVolumes implements World.
func (c Containers) DropVolumes(ctx context.Context, envID, resID string, volumes []string) error {
	l, err := c.stopped(ctx, envID, resID, "") // the database may be out of the project already
	if err != nil {
		if errors.Is(err, store.ErrNotFound) { // and its environment with it
			return nil
		}
		return err
	}
	var errs []error
	for _, v := range volumes {
		if err := l.DeleteVolume(ctx, v); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
