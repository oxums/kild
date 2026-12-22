package pitr

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// A guided major upgrade (core/pgupgrade, D364) is a new server on a new
// volume in one step. The archive ends without a hole, another one begins, and
// a moment before the switch still restores, with the version it was written by.
func TestUpgradeChain(t *testing.T) {
	t.Parallel()
	r, good := history(t)
	old := r.chains()[0]
	head, err := r.st.GetRevision(r.ctx, r.env.ID, 0)
	must(t, err)
	doc := head.Document.Clone()
	next := domain.NewID(domain.PrefixResource)
	vol := *doc.Resources[r.vol]
	vol.Name += " (Postgres 18)"
	doc.Resources[next] = &vol
	doc.Resources[r.db].Volumes[0].Volume = next
	doc.Resources[r.db].Spec = json.RawMessage(`{"source":{"image":"postgres:18"}}`)
	before := r.pg.before(good.Ack)
	addRevision(r, doc)
	r.pg.with(func() { r.pg.stopped = true })
	r.pg.crash()
	r.pg.with(func() { r.pg.version, r.pg.sys = 180001, "999" })
	r.pg.start()
	r.eventually("a new archive", func() bool { s := r.status(); return s.State == StateProtected && s.ChainID != old.ID })
	r.pg.commit("written by 18", 3000)
	r.covered()
	c := getChainT(r, old.ID)
	if c.EndedAt == nil || r.hasNotice("pitr.gap") != nil {
		t.Fatalf("ended with %q, notice %+v", c.EndCode, r.hasNotice("pitr.gap"))
	}
	if n := getChainT(r, r.status().ChainID); n.VolumeKey != deploy.VolumeKey(r.env.ID, next) || n.Major != 18 || n.Prefix == c.Prefix {
		t.Fatalf("the new archive: %+v", n)
	}
	r.host.mu.Lock()
	r.host.versions = []string{"18.1", "17.2"} // the second container is made from the old image
	r.host.mu.Unlock()
	if _, copied := r.restore(good.Ack); !slices.Equal(copied.rows, before) {
		t.Fatalf("restored %q, want %q", copied.rows, before)
	}
}
