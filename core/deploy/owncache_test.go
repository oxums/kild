package deploy_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// own is the service's own cache, the zero value when it shares the common one.
func (w *world) own() deploy.OwnCache {
	w.t.Helper()
	m, err := deploy.OwnCaches(w.ctx, w.st, w.env.ID)
	must(w.t, err)
	return m[w.resID]
}

func (w *world) clearCache() (key string) {
	w.t.Helper()
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		key, err = w.engine().IgnoreCache(w.ctx, tx, w.env.ID, w.resID, "usr_test", true)
		return err
	}))
	return key
}

// built deploys, and returns what the builder was told about the cache.
func (w *world) built(noCache bool) (*buildcachev1.CacheDescriptors, *domain.Deployment) {
	w.t.Helper()
	var d *domain.Deployment
	must(w.t, w.st.Tx(w.ctx, func(tx store.Tx) (err error) {
		d, err = w.engine().Create(w.ctx, tx, deploy.Request{Project: w.proj, Env: w.env, Doc: w.doc, Revision: 1, Resource: w.resID, NoCache: noCache})
		return err
	}))
	d = w.waitState(d.ID, domain.DeployActive, 20*time.Second)
	return w.spy.lastBuild(w.t).Cache, d
}

// A build ends with the cache it began with. What was decided meanwhile counts
// for the next one: the build does not undo it, does not delete what is newer,
// and does not claim to have filled it, also when the server ends in between.
func TestClearWhileABuildRuns(t *testing.T) {
	w := newWorld(t)
	var hold atomic.Bool
	hold.Store(true)
	reached, goOn := make(chan struct{}), make(chan struct{})
	w.spy.onBuild = func(*builderv1.BuildRequest) {
		if hold.Load() {
			reached <- struct{}{}
			<-goOn
		}
	}
	w.boot(nil)
	key := ""
	for _, what := range []string{"with the common cache", "with a cache of its own"} {
		d := w.deploy(what)
		<-reached
		c := w.spy.lastBuild(t).Cache
		if c.OwnKey != key || c.Fresh != (key != "") {
			t.Errorf("%s: %v, want the key %q", what, c, key)
		}
		key = w.clearCache()
		if c.DropBefore >= key {
			t.Errorf("%s: it deletes what is newer: %q, and the new key is %q", what, c.DropBefore, key)
		}
		goOn <- struct{}{}
		w.waitState(d.ID, domain.DeployActive, 20*time.Second)
		if o := w.own(); o.Key != key || o.Built {
			t.Errorf("%s: after it the cache is %+v, want %q and not built", what, o, key)
		}
	}

	d := w.deploy("the server ends")
	<-reached
	key = w.clearCache()
	hold.Store(false)
	time.AfterFunc(200*time.Millisecond, func() { goOn <- struct{}{} }) // kill waits for it, and has ended its context by then
	w.kill()
	w.boot(nil)
	w.waitState(d.ID, domain.DeployActive, 20*time.Second)
	if o := w.own(); o.Key != key || o.Built {
		t.Errorf("a build from before the clear filled the new cache: %+v", o)
	}

	if c, _ := w.built(false); c.OwnKey != key || !c.Fresh || !w.own().Built {
		t.Errorf("the first build after the clear: %v, then %+v", c, w.own())
	}
	if c, _ := w.built(false); c.OwnKey != key || c.Fresh || c.DropBefore <= key {
		t.Errorf("the second one: %v", c)
	}
}

// Off: no build finds what another one made, and the next one deletes it, also
// the first after the switch is on again.
func TestBuildCacheOff(t *testing.T) {
	w := newWorld(t)
	w.boot(nil)
	r := w.doc.Resources[w.resID]
	on := r.Spec
	r.Spec = json.RawMessage(strings.Replace(string(on), `"config":{`, `"config":{"buildCache":"off",`, 1))
	last := ""
	for range 2 {
		c, _ := w.built(false)
		if !c.Disabled || !c.Fresh || c.OwnKey <= last || c.DropBefore < last || c.DropBefore > c.OwnKey || len(c.Imports)+len(c.Exports) > 0 {
			t.Errorf("after %q: %v", last, c)
		}
		last = c.OwnKey
	}
	if o := w.own(); o.Key != "" {
		t.Errorf("the switch is no clear: %+v", o)
	}
	r.Spec = on
	if c, _ := w.built(false); c.Disabled || c.OwnKey != "" || c.DropBefore <= last {
		t.Errorf("on again: %v", c)
	}
}

// Only an image that is the same in every layer proves the old cache good. Else,
// and when nobody can tell, the service does not go back to what it ignored.
func TestOldCacheIsFine(t *testing.T) {
	w := newWorld(t)
	before, after, old := []string{"a", "b"}, []string(nil), "" // old: the image that runs
	w.imageLayers = func(_ context.Context, ref string) ([]string, error) {
		switch {
		case ref == old:
			return before, nil
		case after == nil:
			return nil, errors.New("the registry is off")
		}
		return after, nil
	}
	w.boot(nil)
	_, d := w.built(false)
	old = d.ImageDigest

	after = []string{"a", "b"}
	c, d := w.built(true)
	if old = d.ImageDigest; c.OwnKey == "" || !c.Fresh || c.DropBefore != "" || w.own().Key != "" {
		t.Errorf("the same image: %v, then %+v", c, w.own())
	}
	if c, d = w.built(false); c.OwnKey != "" {
		t.Errorf("it does not share again: %v", c)
	}
	for what, layers := range map[string][]string{"another image": {"a", "c"}, "one layer more": {"a", "b", "c"}, "one layer less": {"a"}, "nobody can tell": nil} {
		old, after = d.ImageDigest, layers
		if c, d = w.built(true); w.own().Key != c.OwnKey || !w.own().Built {
			t.Errorf("%s: %v, then %+v", what, c, w.own())
		}
		must(t, w.st.Tx(w.ctx, func(tx store.Tx) error {
			_, err := deploy.ShareCache(w.ctx, tx, w.env.ID, w.resID, "")
			return err
		}))
	}
	// A clear deleted its part of the common cache: it would be slow once more.
	old, after = d.ImageDigest, before
	key := w.clearCache()
	if c, _ = w.built(false); c.OwnKey != key || w.own().Key != key || !w.own().Built {
		t.Errorf("after a clear: %v, then %+v", c, w.own())
	}
}
