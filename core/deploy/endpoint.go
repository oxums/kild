package deploy

import (
	"context"
	"fmt"

	"github.com/lu2000luk/kild/core/domain"
)

// Endpoint is how the server itself reaches a running deployment on the
// private network: the database explorer (core/dbx) and database backups
// connect through it. Added by the data agent (P2) as a seam; it only reads.
type Endpoint struct {
	IP  string            // private IPv4 of the first replica
	Env map[string]string // the run environment it was started with, sealed values opened
}

// Endpoint returns d's address and run environment. It fails when the
// network component is down or the replica is not attached (not running).
func (e *Engine) Endpoint(ctx context.Context, d *domain.Deployment) (*Endpoint, error) {
	snap := ReadSnapshot(d)
	nid := snap.Bindings[KindNetwork]
	if nid == "" {
		return nil, fmt.Errorf("deployment %s has no network binding", d.ID)
	}
	addrs, err := e.attachments(ctx, nid)
	if err != nil {
		return nil, err
	}
	ip := addrs[workloadID(d.ID, 0)]
	if ip == "" {
		return nil, fmt.Errorf("deployment %s is not attached to network %s (not running)", d.ID, nid)
	}
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		return nil, err
	}
	return &Endpoint{IP: ip, Env: env}, nil
}
