package api

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// A clear deletes what only this service used, by somebody who may, and with the
// preview of that service. Everything else stays where it is and is ignored.
func TestClearServiceCache(t *testing.T) {
	w := newLayerWorld(t)
	w.s.deploy = &deploy.Engine{}
	w.fill()
	web := string(layers.NewOwner(w.shop.ID, w.shopEnv.ID, "res_web", false))
	w.add("perhaps", 30, time.Hour, "mount / from exec /bin/sh -c make assets", nil, web)
	w.b.layers[len(w.b.layers)-1].MaybeShared = true
	w.add("preview", 5, time.Hour, "mount / from exec /bin/sh -c make docs", nil, web+"/p")
	doc := domain.NewDocument()
	doc.Resources["res_api"] = &domain.Resource{Kind: domain.KindService, Name: "api"}
	must(t, w.st.CreateEnvironment(t.Context(), &domain.Environment{ProjectID: w.shop.ID, Name: "staging"}, doc))
	dev, other, viewer := w.as(domain.ProjectDeployer), w.as(domain.ProjectDeployer), w.as(domain.ProjectViewer)
	own := func() deploy.OwnCache {
		t.Helper()
		m, err := deploy.OwnCaches(t.Context(), w.st, w.shopEnv.ID)
		must(t, err)
		return m["res_web"]
	}

	if _, err := w.s.previewServiceClear(viewer, "res_web"); err == nil {
		t.Error("a viewer got a preview to clear with")
	}
	if _, err := w.s.previewServiceClear(dev, "res_vault"); err == nil {
		t.Error("the service of a project they cannot see")
	}
	p, err := w.s.previewServiceClear(dev, "res_web")
	must(t, err)
	if p.Layers.Layers != 3 || p.Layers.Bytes != 75 || p.Layers.Token == "" || len(p.Layers.Stays) != 1 || p.Layers.Stays[0].Why != "shared" || p.Layers.Stays[0].Layers != 2 {
		t.Errorf("the preview: %+v", p.Layers)
	}
	token := p.Layers.Token
	api, err := w.s.previewServiceClear(dev, "res_api")
	must(t, err)
	all, err := w.s.previewCleanup(dev, LayerSelection{UnusedHours: hours(0)})
	must(t, err)
	for what, try := range map[string]func() error{
		"another person":                 func() error { _, err := w.s.clearService(other, "res_web", token); return err },
		"who may only look":              func() error { _, err := w.s.clearService(viewer, "res_web", token); return err },
		"for another service":            func() error { _, err := w.s.clearService(dev, "res_api", token); return err },
		"with another service's":         func() error { _, err := w.s.clearService(dev, "res_web", api.Layers.Token); return err },
		"with that of a clean-up":        func() error { _, err := w.s.clearService(dev, "res_web", all.Token); return err },
		"past the service, as a cleanup": func() error { _, err := w.s.runCleanup(dev, token, "", nil); return err },
	} {
		if try() == nil {
			t.Errorf("%s: it was taken", what)
		}
	}
	if len(w.b.pruned) > 0 || own().Key != "" {
		t.Fatalf("something happened: %v, %+v", w.b.pruned, own())
	}

	// Another service begins to use one of them after the preview.
	w.b.layers[2].UsedBy = append(w.b.layers[2].UsedBy, &builderv1.CacheUse{Owner: string(layers.NewOwner(w.bank.ID, w.bankEnv.ID, "res_vault", false)), AtMs: w.b.layers[2].LastUsedMs})
	done, err := w.s.clearService(dev, "res_web", token)
	must(t, err)
	if !slices.Equal(w.b.pruned, []string{"preview"}) || done.Layers != 1 || done.FreedBytes != 5 {
		t.Errorf("deleted %v: %+v", w.b.pruned, done) // deps stands below app, which the other one uses now
	}
	first := own()
	if first.Key == "" || !first.Clear || first.Built {
		t.Errorf("what is left is not ignored: %+v", first)
	}

	// BuildKit refuses: nothing is deleted, and it is ignored all the same.
	w.b.refuse = errors.New("the disk is read-only")
	w.add("new", 9, 0, "mount / from exec /bin/sh -c make again", nil, web)
	p, err = w.s.previewServiceClear(dev, "res_web")
	must(t, err)
	if done, err = w.s.clearService(dev, "res_web", p.Layers.Token); err != nil || len(done.Problems) == 0 || done.Layers != 0 || own().Key <= first.Key {
		t.Errorf("%+v %v, then %+v", done, err, own())
	}
}
