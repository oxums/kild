package coding

import (
	"context"
	"errors"
	"slices"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/sandbox"
	"github.com/lu2000luk/kild/core/store"
)

// Dev boxes on other machines (D350): the sandbox and its volume are on the
// same node for life. The router reaches its editor and forwarded ports, and it
// pulls the image the server built, over the network between nodes (D353, D371).
// While that is down the ports say why, and get their addresses once it is back.
// Prebuilds are saved on the server's machine, so a dev box goes to a node only
// when somebody names one.

// nodeUse says why nothing can start on the dev box's node now. fresh: a new
// sandbox, which a node closed for new work does not take.
func (d *Devboxes) nodeUse(node string, fresh bool) error {
	if node == "" || d.NodeUse == nil {
		return nil
	}
	return d.NodeUse(node, fresh)
}

// takes says why a new sandbox for r from this image cannot start now, before anything is made or deleted for it.
func (d *Devboxes) takes(ctx context.Context, env DevEnv, r *devRecord, image string) error {
	if r.Node == "" && d.BackendFits != nil {
		if err := d.BackendFits(ctx, env.sandbox(), r.VolumeDriver); err != nil {
			return err
		}
	}
	if err := d.nodeUse(r.Node, true); err != nil || r.Node == "" || d.NodeImage == nil {
		return err
	}
	_, err := d.NodeImage(r.Node, image)
	return err
}

// volumeDriver is the volume component a new dev box's files go to.
func (d *Devboxes) volumeDriver(ctx context.Context, r *devRecord) (string, error) {
	if r.Node != "" {
		return deploy.NodeInstance(r.Node, deploy.KindVolume), nil
	}
	return d.VolumeDriver(ctx, r.EnvironmentID)
}

// sandboxNode is what its sandbox is created with.
func (r *devRecord) sandboxNode() string {
	if r.Node == "" {
		return sandbox.NodeServer
	}
	return r.Node
}

// OnNodes lists the dev boxes on other machines.
func (d *Devboxes) OnNodes(ctx context.Context) ([]*Devbox, error) {
	recs, err := d.list(ctx, store.RecordFilter{Kind: KindDevbox})
	if err != nil {
		return nil, err
	}
	var out []*Devbox
	for _, r := range recs {
		if r.Node != "" {
			out = append(out, &r.Devbox)
		}
	}
	return out, nil
}

// SettingUp reports whether a dev box is being set up, which a pause would break.
func (b *Devbox) SettingUp() bool {
	switch b.State {
	case DevCreating, DevSettingUp, DevStarting, DevStopping:
		return true
	}
	return false
}

// forwardAgain gives a running dev box's ports that could not be forwarded
// their addresses, once what was in the way is gone.
func (d *Devboxes) forwardAgain(ctx context.Context, id string) {
	l := d.mutex(id)
	if !l.TryLock() {
		return // an operation is at work on it
	}
	defer l.Unlock()
	r, err := d.load(ctx, d.Store, id)
	if err != nil || !r.unforwarded() || !d.forward(ctx, r) {
		return
	}
	if err := d.save(context.WithoutCancel(ctx), r); err != nil {
		d.Log.Warn("devbox: saving its ports", "devbox", id, "err", err)
	}
}

func (r *devRecord) unforwarded() bool {
	return r.State == DevRunning && r.SandboxID != "" && slices.ContainsFunc(r.Ports, func(p DevboxPort) bool { return p.URL == "" })
}

// nodeGone reports whether the dev box's node was removed from Kild.
func (d *Devboxes) nodeGone(r *devRecord) bool {
	return r.Node != "" && d.Boxes.NodeGone(r.Node)
}

// lose lets go of the dev box's removed node: it can be set up again elsewhere, from its repository.
func (r *devRecord) lose() {
	r.Message = "Its node " + firstNonEmpty(r.NodeName, r.Node) + " was removed from Kild without stopping it, so its files are out of reach. " +
		"Rebuild sets it up again from the repository. Changes that were not pushed are only on that machine."
	r.State, r.Step, r.SandboxID, r.VolumeDriver, r.Volumes, r.Prebuild, r.Ports, r.Node, r.NodeName, r.Config = DevSetupFailed, "", "", "", nil, "", nil, "", "", nil // its new volumes come after the clone, like the first time
}

// LoseNode lets go of a node an admin removed without clearing it, whether it
// was out of reach or broken. Its dev boxes are kept.
func (d *Devboxes) LoseNode(ctx context.Context, node string) error {
	list, err := d.OnNodes(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range list {
		if b.Node != node {
			continue
		}
		errs = append(errs, func() error {
			r, unlock, err := d.begin(ctx, b.ID)
			if isNotFound(err) {
				return nil
			}
			if err != nil {
				return err
			}
			defer unlock()
			if r.Node == node { // else begin did it
				r.lose()
			}
			return d.save(ctx, r)
		}())
	}
	return errors.Join(errs...)
}
