package deploy

import (
	"context"
	"fmt"

	"github.com/oxums/kild/core/domain"
)

// Endpoint is how the server itself reaches a running deployment on the
// private network: the database explorer (core/dbx) and database backups
// connect through it. Added by the data agent (P2) as a seam; it only reads.
// Pass every URL made from IP through Reach before opening it.
type Endpoint struct {
	IP  string            // private IPv4 of the first replica
	Env map[string]string // the run environment it was started with, sealed values opened

	reach func(port int) (string, error) // set when it runs in a cluster (Reach, foreign.go)
}

// Endpoint returns d's address and run environment. It fails when the
// network component is down or the replica is not attached (not running).
func (e *Engine) Endpoint(ctx context.Context, d *domain.Deployment) (*Endpoint, error) {
	snap := ReadSnapshot(d)
	if snap.Foreign {
		env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
		if err != nil {
			return nil, err
		}
		return &Endpoint{IP: noAddress, Env: env, reach: func(port int) (string, error) {
			return e.forward(forwardKey{snap.Bindings[KindContainer], workloadID(d.ID, 0), port})
		}}, nil
	}
	nid := snap.Bindings[KindNetwork]
	if nid == "" {
		return nil, fmt.Errorf("deployment %s has no network binding", d.ID)
	}
	addrs, err := e.attachments(ctx, nid)
	if err != nil {
		return nil, err
	}
	ip := ""
	if set := e.inRotation(d.ID, e.startSet(d, &snap)); len(set) > 0 { // their numbers do not always start with the first
		ip = addrs[replicaID(d, &snap, set[0])]
	}
	if ip == "" {
		return nil, fmt.Errorf("deployment %s is not attached to network %s (not running)", d.ID, nid)
	}
	env, err := e.openEnv(ctx, d, snap.Env, snap.SecretEnv)
	if err != nil {
		return nil, err
	}
	return &Endpoint{IP: ip, Env: env}, nil
}
