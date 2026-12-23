package functions

// Egress of functions a runner connects for itself (D336, D341). A runner with
// capabilities.egress_policy gets the project's whole policy (D89) and
// enforces it on every connection. Traffic that must leave through an egress
// gateway takes the gateway's tunnel, which the network component brings up
// on this host (NetworkService.SetHostPaths): the runner binds its sockets to
// that device, so a call fails when the tunnel is gone and never leaves from
// this host's own address.
//
// Each function on a runner is a holder of its own. What it needs is asked for
// before the runner is told to use it, and given back only after the runner
// stopped using it.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
)

// sentEgress is what a function's runner was last given.
type sentEgress struct {
	version string // the deployment
	key     string // its policy (egressKey)
	path    *networkv1.EgressPath
	tidy    bool // tunnels it does not use may still be up for it
	at      time.Time
}

// egressKey tells policies apart. eg has no device yet: a path's content decides that.
func egressKey(eg *functionv1.Egress, path *networkv1.EgressPath) string {
	o := proto.MarshalOptions{Deterministic: true}
	a, _ := o.Marshal(eg)
	b, _ := o.Marshal(path)
	return string(a) + "\x00" + string(b)
}

// setEgress writes the policy of r into m the way its runner takes it. path is
// the tunnel m's connections must use; the deploy brings it up.
func (s *Service) setEgress(ctx context.Context, caps *functionv1.Capabilities, m *functionv1.Manifest, r *domain.Resource) (path *networkv1.EgressPath, err error) {
	if deploy.EgressPolicy == nil {
		return nil, nil
	}
	pol, err := deploy.EgressPolicy(ctx, m.ProjectId, m.EnvironmentId, r)
	if err != nil {
		return nil, err
	}
	if !caps.GetEgressPolicy() {
		m.EgressAllow, err = isolateEgress(pol)
		return nil, err
	}
	m.Egress = &functionv1.Egress{Allowlist: pol.GetAllowlist(), AllowCidrs: pol.GetAllowCidrs(), AllowDomains: pol.GetAllowDomains()}
	if pol.GetPath() == nil {
		return nil, nil
	}
	if pol.Path.Wireguard == nil {
		return nil, errors.New("this project's traffic leaves through a proxy (e/ts), which a function runner on this host cannot use: " +
			"pick a WireGuard gateway (e/gateway) in Project → Egress, give this function another egress instance, or run it on a process runner (f/source, f/oci)")
	}
	return pol.Path, nil
}

// hostNetwork is the network component that brings tunnels up on this host.
func (s *Service) hostNetwork(ctx context.Context) (networkv1connect.NetworkServiceClient, error) {
	comps := s.Engine.Components()
	list, err := comps.Instances(ctx, deploy.KindNetwork)
	if err != nil {
		return nil, err
	}
	var last error
	for _, ci := range list {
		if !ci.Enabled {
			continue
		}
		n, err := comps.Network(ci.ID)
		if err != nil {
			last = err
			continue
		}
		res, err := n.GetCapabilities(ctx, connect.NewRequest(&networkv1.GetCapabilitiesRequest{}))
		if err != nil {
			last = err
			continue
		}
		if res.Msg.GetCapabilities().GetHostPaths() {
			return n, nil
		}
	}
	if last != nil {
		return nil, fmt.Errorf("the network component does not answer (%s): check it in Settings → Components", msgOf(last))
	}
	return nil, errNoHostPaths
}

var errNoHostPaths = errors.New("no network component here can bring the egress gateway's tunnel up for a function runner: update net/bridge (Settings → Components), or run the function on a process runner (f/source, f/oci)")

func holder(runner, fid string) string { return runner + "/" + fid }

// lockEgress makes a function's deploys and the reconciler take turns.
func (s *Service) lockEgress(holder string) (unlock func()) {
	v, _ := s.egressLocks.LoadOrStore(holder, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (s *Service) egressOf(holder string) (sentEgress, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.egress[holder]
	return e, ok
}

func (s *Service) setEgressOf(holder string, e *sentEgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e == nil {
		delete(s.egress, holder)
		return
	}
	if s.egress == nil {
		s.egress = map[string]sentEgress{}
	}
	s.egress[holder] = *e
}

// bringUp has path up for the function and returns its device. The tunnel the
// function uses now stays up as well: it has calls on it until the deploy.
func (s *Service) bringUp(ctx context.Context, holder string, path *networkv1.EgressPath) (string, error) {
	n, err := s.hostNetwork(ctx)
	if err != nil {
		return "", err
	}
	paths := []*networkv1.EgressPath{path}
	if old, _ := s.egressOf(holder); old.path != nil && old.path.Id != path.Id {
		paths = append(paths, old.path)
	}
	res, err := n.SetHostPaths(ctx, connect.NewRequest(&networkv1.SetHostPathsRequest{Holder: holder, Paths: paths}))
	if err != nil {
		return "", errors.New(msgOf(err))
	}
	for _, p := range res.Msg.Paths {
		if p.Id == path.Id && p.Device != "" {
			return p.Device, nil
		}
	}
	return "", errors.New("the network component named no device for it: update net/bridge (Settings → Components)")
}

// keepPaths gives back every tunnel of the function but path (nil: all).
func (s *Service) keepPaths(ctx context.Context, holder string, path *networkv1.EgressPath) error {
	n, err := s.hostNetwork(ctx)
	if errors.Is(err, errNoHostPaths) && path == nil {
		return nil // it never had one
	} else if err != nil {
		return err
	}
	req := &networkv1.SetHostPathsRequest{Holder: holder}
	if path != nil {
		req.Paths = []*networkv1.EgressPath{path}
	}
	_, err = n.SetHostPaths(ctx, connect.NewRequest(req))
	return err
}

// followEgress keeps a serving function's policy current: settings changed
// since it was deployed apply without a deploy, and its tunnel is brought back
// or given back. on is what the runner has, nil when it lost the function.
// listed is when d was read as the serving deployment, with no newer one being
// put on the runner.
func (s *Service) followEgress(ctx context.Context, runner string, caps *functionv1.Capabilities, d *domain.Deployment, snap *deploy.Snapshot, on *functionv1.Deployment, listed time.Time) error {
	h := holder(runner, d.ResourceID)
	defer s.lockEgress(h)()
	old, known := s.egressOf(h)
	if known && old.version != d.ID && old.at.After(listed) {
		return nil // a newer version was deployed meanwhile
	}
	m := &functionv1.Manifest{ProjectId: snap.ProjectID, EnvironmentId: d.EnvironmentID}
	path, err := s.setEgress(ctx, caps, m, snap.Resource)
	if errors.Is(err, deploy.ErrEgressUnread) {
		return err // no reason to think that anything changed
	} else if err != nil {
		return s.shutEgress(ctx, runner, d, snap, on, err)
	}
	stale := on == nil || !known || old.version != d.ID || old.key != egressKey(m.Egress, path)
	if !stale && path != nil {
		dev, err := s.bringUp(ctx, h, path) // and every other tunnel is given back
		if err != nil {
			return err
		}
		if dev == on.EgressDevice {
			old.tidy = false
			s.setEgressOf(h, &old)
			return nil
		}
		// The network component lost its state: the old name may be another project's now.
		stale, on = true, &functionv1.Deployment{}
	}
	if stale {
		env, err := s.Engine.RunEnv(ctx, d)
		if err != nil {
			return err
		}
		if m, path, err = s.manifest(ctx, caps, snap.ProjectID, d.EnvironmentID, d.ResourceID, d.ID, snap.Resource, env); err != nil {
			return err
		}
		if _, err := s.deployLocked(ctx, runner, m, Of(snap.Resource).Artifact, path, false); err != nil {
			if path == nil {
				return err
			}
			return s.shutEgress(ctx, runner, d, snap, on, err)
		}
	}
	now, _ := s.egressOf(h)
	if path == nil && !now.tidy {
		return nil
	}
	if err := s.keepPaths(ctx, h, path); err != nil {
		return err
	}
	now.tidy = false
	s.setEgressOf(h, &now)
	return nil
}

// shutEgress lets a function connect to nothing while the way its traffic must
// take cannot be had (why): it would go on leaving from this host's own
// address, which is what the new setting forbids. One that has a tunnel keeps
// it: its calls leave through that or fail.
func (s *Service) shutEgress(ctx context.Context, runner string, d *domain.Deployment, snap *deploy.Snapshot, on *functionv1.Deployment, why error) error {
	shut := &functionv1.Egress{Allowlist: true}
	old, _ := s.egressOf(holder(runner, d.ResourceID))
	if on == nil || on.EgressDevice != "" || old.key == egressKey(shut, nil) {
		return why
	}
	env, err := s.Engine.RunEnv(ctx, d)
	if err != nil {
		return errors.Join(why, err)
	}
	m, err := s.bareManifest(snap.ProjectID, d.EnvironmentID, d.ResourceID, d.ID, snap.Resource, env)
	if err != nil {
		return errors.Join(why, err)
	}
	m.Egress = shut
	if _, err := s.deployLocked(ctx, runner, m, Of(snap.Resource).Artifact, nil, false); err != nil {
		return errors.Join(why, fmt.Errorf("and its outbound requests could not be blocked meanwhile: %w", err))
	}
	s.Logs(d.ResourceID, d.ID, "system", "This function's outbound requests are blocked until its project's egress works, so that none leaves from this server's own address: "+invalid(why)+". Kild keeps trying")
	return why
}

// leave forgets a function that is about to be removed from runner. Its tunnel
// goes first, so that a failure leaves something to try again. ok is false
// when the function was deployed since listed.
func (s *Service) leave(ctx context.Context, runner, fid string, listed time.Time) (ok bool, err error) {
	h := holder(runner, fid)
	defer s.lockEgress(h)()
	old, known := s.egressOf(h)
	if known && old.at.After(listed) {
		return false, nil
	}
	if !known || old.path != nil || old.tidy {
		if err := s.keepPaths(ctx, h, nil); err != nil {
			return false, err
		}
	}
	s.setEgressOf(h, nil)
	return true, nil
}

// deployOn puts m on runner: first the tunnel its traffic must take, then the
// component when the runner lacks it. An error wrapping store.ErrInvalid says
// what has to change; others may pass by themselves.
func (s *Service) deployOn(ctx context.Context, runner string, m *functionv1.Manifest, a *Artifact, path *networkv1.EgressPath) (*functionv1.Deployment, error) {
	if m.Egress != nil {
		defer s.lockEgress(holder(runner, m.FunctionId))()
	}
	return s.deployLocked(ctx, runner, m, a, path, true)
}

// deployLocked is deployOn while the caller holds the function's egress. Only with compile may it wait for a compiler: a refresh of the way its traffic takes must not.
func (s *Service) deployLocked(ctx context.Context, runner string, m *functionv1.Manifest, a *Artifact, path *networkv1.EgressPath, compile bool) (*functionv1.Deployment, error) {
	c, err := s.Client(runner)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalid, err)
	}
	h := holder(runner, m.FunctionId)
	old, known := s.egressOf(h)
	sent := sentEgress{version: m.Version, key: egressKey(m.Egress, path), path: path, tidy: !known || old.path != nil || old.tidy}
	if path != nil {
		old.tidy = true // also when the deploy fails below
		s.setEgressOf(h, &old)
		dev, err := s.bringUp(ctx, h, path)
		if err != nil {
			return nil, fmt.Errorf("%w: this project's traffic leaves through an egress gateway, and its tunnel did not come up on this host, so the function was not started (its calls would not leave from the gateway's address): %v", store.ErrInvalid, err)
		}
		m.Egress.Device = dev
	}
	s.giveToken(ctx, runner, m)
	code := s.offerCompiled(ctx, runner, m, a, compile)
	var res *connect.Response[functionv1.DeployResponse]
	for sent := false; ; {
		res, err = c.Deploy(ctx, connect.NewRequest(&functionv1.DeployRequest{Manifest: m}))
		switch {
		case err != nil:
			return nil, err
		case res.Msg.MissingArtifact && sent:
			return nil, fmt.Errorf("%w: the runner %s took the component and then did not have it: check the disk space of its state folder (Settings → Components), then redeploy", store.ErrInvalid, runner)
		case res.Msg.MissingArtifact:
			if err := s.putArtifact(ctx, c, m, a); err != nil {
				return nil, err
			}
			sent = true
			continue
		case res.Msg.MissingCompiled && m.Artifact.GetCompiled() != nil:
			if code == nil {
				m.Artifact.Compiled = nil // it took it and does not have it: it can do without
			} else if err := s.putCompiled(ctx, c, m, code); err != nil {
				s.Log.Warn("a runner did not take shared compiled code: it compiles the function itself", "runner", runner, "function", m.FunctionId, "err", err)
				m.Artifact.Compiled = nil
			}
			code = nil
			continue
		}
		break
	}
	if m.Egress != nil {
		sent.at = time.Now()
		s.setEgressOf(h, &sent)
	}
	s.setExports(m.FunctionId, res.Msg.Deployment.GetExports())
	return res.Msg.Deployment, nil
}

// invalid is a store.ErrInvalid error's own text.
func invalid(err error) string {
	return strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": ")
}
