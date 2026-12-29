package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"strings"

	"github.com/lu2000luk/kild/core/activator"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Workflows (core/workflows, D380) ask one deployment and no other: the steps
// of a run belong to the code they began with.

// Current is the deployment in which a service's new workflow runs begin: the
// newest one that serves. While a release moves traffic in steps that is the
// old version, which stays when the release is aborted. ErrNotServing: none
// (never deployed, paused, crashed).
func (e *Engine) Current(ctx context.Context, envID, resID string) (*domain.Deployment, error) {
	list, err := e.st.ListDeployments(ctx, store.DeploymentFilter{EnvironmentID: envID, ResourceID: resID,
		States: []domain.DeploymentState{domain.DeployActive, domain.DeploySleeping}}, store.Page{Limit: 2})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, ErrNotServing
	}
	if len(list.Items) > 1 {
		live, err := e.liveRollouts(ctx, envID)
		if err != nil {
			return nil, err
		}
		for _, r := range live {
			if !r.Terminal() && r.ID == list.Items[0].ID && r.Stable == list.Items[1].ID {
				return list.Items[1], nil
			}
		}
	}
	return list.Items[0], nil
}

// SameCode reports whether two deployments of a service run the same program.
// After a rollback, a changed variable, a new secret or a move to another
// machine they do, and a run that began in one goes on in the other. What
// cannot be told counts as different: an image named only by its tag may be
// another one by now (so it gets its digest where that can be looked up, pin).
func SameCode(a, b *domain.Deployment) bool {
	x := codeOf(a)
	return x != "" && x == codeOf(b)
}

func codeOf(d *domain.Deployment) string {
	snap := ReadSnapshot(d)
	var sp struct {
		Function struct {
			Tier              string          `json:"tier"`
			Entry             string          `json:"entry"`
			Files             json.RawMessage `json:"files"`
			Artifact          json.RawMessage `json:"artifact"`
			CompatibilityDate string          `json:"compatibilityDate"`
		} `json:"function"`
	}
	if snap.Resource != nil {
		_ = json.Unmarshal(snap.Resource.Spec, &sp) // then it has no function
	}
	var code any
	if fn := sp.Function; fn.Tier == "isolate" { // it runs what its spec holds, wherever that was fetched from
		if len(fn.Files)+len(fn.Artifact) == 0 {
			return ""
		}
		code = fn
	} else {
		_, digest, ok := strings.Cut(firstOf(d.ImageDigest, snap.Image), "@")
		if !ok {
			return ""
		}
		for i, f := range snap.Files {
			if f.Sealed != "" { // a secret is no program, and is sealed anew every time
				snap.Files[i] = SnapFile{Path: f.Path, Mode: f.Mode}
			}
		}
		code = []any{digest, specOf(snap.Resource).Config.StartCommand, snap.Files}
	}
	b, _ := json.Marshal(code) // it was JSON
	return string(b)
}

// AddressOf is where deployment depID answers HTTP on port, and wakes it first
// if it sleeps. A sleep schedule that forbids that answers with its reason. With
// several replicas the same key leads to the same one: it may still work on what
// it was asked before Kild was started again.
func (e *Engine) AddressOf(ctx context.Context, depID string, port int, key string) (string, error) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return e.wakeReplica(ctx, activator.Key{Deployment: depID, Port: port, Proto: "http"}, h.Sum64(), true)
}

// swapping is the mark of a function whose runner is getting a new version.
func swapping(resID string) string { return "swap/" + resID }

// resting is the mark of an old version that is being put to rest.
func resting(depID string) string { return "rest/" + depID }

// Ended says why deployment depID broke off an answer, if that was not the
// doing of its app. Its state changes before its containers stop, so that is
// known by then. Only a function's runner is faster, and an old version is at the
// same step until all of it has stopped, so both are marked before.
// Empty: it should be running, so the app itself has failed.
func (e *Engine) Ended(ctx context.Context, depID string) (string, error) {
	d, err := e.st.GetDeployment(ctx, depID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return "The version of the app that did the step was deleted.", nil
	case err != nil:
		return "", err
	case Kept(d): // an old version that is kept for its runs (hold.go)
		if stop, err := e.down(ctx, d.EnvironmentID, d.ResourceID); err != nil {
			return "", err
		} else if stop != nil {
			return sentence(stop.Error()) + ".", nil
		}
		if d.Step != stepAwake || e.Restarting(resting(d.ID)) {
			return "The version of the app that did the step was put to sleep.", nil
		}
		return "", nil
	case d.State == domain.DeployDraining || d.State == domain.DeployRemoved || e.Restarting(swapping(d.ResourceID)):
		return "The version of the app that did the step was replaced.", nil
	case d.State == domain.DeployPaused:
		return "The service was paused while it did the step.", nil
	case d.State == domain.DeploySleeping:
		return "The service was put to sleep while it did the step.", nil
	case e.Restarting(d.ResourceID):
		return "The service was restarted while it did the step.", nil
	}
	return "", nil
}

// Busy keeps deployment depID awake until done is called. A step that runs
// for long makes no traffic, so the idle check does not see it.
func (e *Engine) Busy(depID string) (done func()) {
	s := &e.sleep
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy == nil {
		s.busy = map[string]int{}
	}
	s.busy[depID]++
	return func() {
		s.touch(depID) // the idle time begins now
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.busy[depID]--; s.busy[depID] <= 0 {
			delete(s.busy, depID)
		}
	}
}

// IsBusy reports whether a step runs in deployment depID.
func (e *Engine) IsBusy(depID string) bool { return e.sleep.isBusy(depID) }

func (s *sleepState) isBusy(depID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.busy[depID] > 0
}
