package backup

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

func aVolume(name string) *domain.Resource {
	return &domain.Resource{Kind: domain.KindVolume, Name: name, Icon: domain.Icon{Kind: domain.IconLucide, Value: "hard-drive"}}
}

// mounts is a resource's volumes in one line.
func mounts(r *domain.Resource) string {
	var out []string
	for _, v := range r.Volumes {
		s := v.Volume + " " + v.MountPath
		if v.ReadOnly {
			s += " ro"
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func TestSwapVolumes(t *testing.T) {
	at := domain.NewDocument()
	at.Resources["res_a"], at.Resources["res_b"], at.Resources["res_c"] = aVolume("uploads"), aVolume("cache"), aVolume("spare")
	at.Resources["res_app"] = &domain.Resource{Kind: domain.KindService, Name: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "globe"},
		Volumes: []domain.VolumeAttachment{{Volume: "res_a", MountPath: "/uploads"}, {Volume: "res_b", MountPath: "/cache", ReadOnly: true}}}
	put := func(old, id string) NewVolume { return NewVolume{Old: old, ID: id, Volume: aVolume("from a backup")} }
	attach := func(d *domain.Document, i int, vol, path string) {
		app := d.Resources["res_app"]
		if i == len(app.Volumes) {
			app.Volumes = append(app.Volumes, domain.VolumeAttachment{})
		}
		app.Volumes[i].Volume, app.Volumes[i].MountPath = vol, path
	}
	swapped := func(d *domain.Document, i int, id, name, path string) { // an earlier swap in the draft
		d.Resources[id] = aVolume(name)
		attach(d, i, id, path)
	}
	for _, c := range []struct {
		name  string
		draft func(d *domain.Document) // what its author changed since
		news  []NewVolume
		want  string // "": refused
	}{
		{"two at once", nil, []NewVolume{put("res_a", "res_a2"), put("res_b", "res_b2")}, "res_a2 /uploads, res_b2 /cache ro"},
		{"one after the other", func(d *domain.Document) { swapped(d, 1, "res_b2", "cache of May", "/cache") }, []NewVolume{put("res_a", "res_a2")}, "res_a2 /uploads, res_b2 /cache ro"},
		{"the same one again", func(d *domain.Document) { swapped(d, 0, "res_a2", "from a backup", "/uploads") }, []NewVolume{put("res_a", "res_a3")}, "res_a3 /uploads, res_b /cache ro"},
		{"at another path now", func(d *domain.Document) { attach(d, 0, "res_a", "/files") }, []NewVolume{put("res_a", "res_a2")}, "res_a2 /files, res_b /cache ro"},
		{"at another path now, another volume at the old one", func(d *domain.Document) {
			attach(d, 0, "res_a", "/files")
			attach(d, 2, "res_c", "/uploads")
		}, []NewVolume{put("res_a", "res_a2")}, "res_a2 /files, res_b /cache ro, res_c /uploads"},
		{"attached since", func(d *domain.Document) { attach(d, 2, "res_c", "/spare") }, []NewVolume{put("res_c", "res_c2")}, "res_a /uploads, res_b /cache ro, res_c2 /spare"},
		{"attached to nothing", nil, []NewVolume{put("res_c", "res_c2")}, "res_a /uploads, res_b /cache ro"},
		{"in nobody's place", nil, []NewVolume{put("", "res_new")}, "res_a /uploads, res_b /cache ro"},
		{"detached since", func(d *domain.Document) { d.Resources["res_app"].Volumes = d.Resources["res_app"].Volumes[1:] }, []NewVolume{put("res_a", "res_a2")}, ""},
		{"its service deleted since", func(d *domain.Document) { delete(d.Resources, "res_app") }, []NewVolume{put("res_a", "res_a2")}, ""},
		{"another volume of the project in its place", func(d *domain.Document) { attach(d, 0, "res_c", "/uploads") }, []NewVolume{put("res_a", "res_a2")}, ""},
		{"one of two has no place", func(d *domain.Document) { d.Resources["res_app"].Volumes = d.Resources["res_app"].Volumes[:1] }, []NewVolume{put("res_a", "res_a2"), put("res_b", "res_b2")}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			draft := at.Clone()
			if c.draft != nil {
				c.draft(draft)
			}
			atBefore, draftBefore := at.Clone(), draft.Clone()
			next, err := SwapVolumes(draft, at, c.news...)
			if !reflect.DeepEqual(at.Clone(), atBefore) || !reflect.DeepEqual(draft.Clone(), draftBefore) {
				t.Fatal("it changed what it was given")
			}
			if c.want == "" {
				var p *Problem
				if !errors.As(err, &p) || p.Code != "place_gone" || !errors.Is(err, store.ErrConflict) || !strings.Contains(p.Fix, "web") {
					t.Fatalf("got %v", err)
				}
				if status, _, _, _ := p.Problem(); status != 409 {
					t.Fatalf("answers %d", status)
				}
				return
			}
			must(t, err)
			must(t, next.Validate())
			if got := mounts(next.Resources["res_app"]); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
			for id := range draft.Resources {
				if next.Resources[id] == nil {
					t.Fatalf("%s is gone", id)
				}
			}
			for _, n := range c.news {
				if next.Resources[n.ID] == nil || n.Volume.Name != "from a backup" {
					t.Fatalf("%s: %+v", n.ID, next.Resources[n.ID])
				}
			}
		})
	}
}

// Restores of both volumes of a service are swapped in one after the other,
// before either is deployed: the second one used to put the old volume back
// in the first one's place.
func TestSwapTwoVolumesOfOneService(t *testing.T) {
	r := newRig(t)
	const a, b, app = "res_a", "res_b", "res_app"
	var draft *domain.Changeset // older than the service
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) (err error) {
		if draft, err = tx.OpenChangeset(r.ctx, r.prod.ID, "usr_test"); err == nil {
			_, err = tx.AddPatch(r.ctx, draft.ID, domain.Patch{ResourceID: r.dbID, Op: domain.PatchUpdate, Value: json.RawMessage(`{"name":"orders"}`)})
		}
		return err
	}))
	head, err := r.st.GetRevision(r.ctx, r.prod.ID, 0)
	must(t, err)
	doc := head.Document
	doc.Resources[a], doc.Resources[b] = aVolume("uploads"), aVolume("cache")
	doc.Resources[app] = &domain.Resource{Kind: domain.KindService, Name: "web", Icon: domain.Icon{Kind: domain.IconLucide, Value: "globe"},
		Volumes: []domain.VolumeAttachment{{Volume: a, MountPath: "/uploads"}, {Volume: b, MountPath: "/cache", ReadOnly: true}}}
	_, err = r.st.AppendRevision(r.ctx, r.prod.ID, head.Number, doc, "A service with two volumes")
	must(t, err)

	policy := func(id string) *store.BackupPolicy { // backups of files are set for a volume
		t.Helper()
		p, err := r.st.GetBackupPolicy(r.ctx, r.prod.ID, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		must(t, err)
		return p
	}
	must(t, r.st.PutBackupPolicy(r.ctx, &store.BackupPolicy{EnvironmentID: r.prod.ID, ResourceID: a, Enabled: true, Schedule: "0 1 * * *", Method: "archive"}))

	ready := func(vol, name string) (*store.Restore, string) {
		t.Helper()
		id := domain.NewID(domain.PrefixResource)
		raw, _ := json.Marshal(restoreWork{VolResID: id})
		rs := &store.Restore{ID: domain.NewID("rst"), Purpose: PurposeRestore, BackupID: "bkp_1", SourceEnvironmentID: r.prod.ID, SourceResourceID: vol, TargetEnvironmentID: r.prod.ID, TargetResourceID: vol,
			TargetResourceName: name, State: store.RestoreReady, Work: raw}
		must(t, r.st.Tx(r.ctx, func(tx store.Tx) error { return tx.CreateRestore(r.ctx, rs) }))
		return rs, id
	}
	swap := func(author, vol, name string) (id, changeset string) {
		t.Helper()
		rs, id := ready(vol, name)
		rs, err := r.svc.Swap(r.ctx, rs.ID, name, author)
		must(t, err)
		return id, rs.ChangesetID
	}
	a1, _ := swap("usr_two", a, "uploads")
	b1, cs2 := swap("usr_two", b, "cache")
	doc, _, err = r.st.DraftDocument(r.ctx, cs2)
	must(t, err)
	if got, want := mounts(doc.Resources[app]), a1+" /uploads, "+b1+" /cache ro"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	for _, id := range []string{a, a1} { // the schedule goes along, and the old one keeps its own
		if p := policy(id); p == nil || !p.Enabled || p.Schedule != "0 1 * * *" || p.Method != "archive" {
			t.Fatalf("the backups of %s: %+v", id, p)
		}
	}
	if policy(b) != nil || policy(b1) != nil {
		t.Fatal("a schedule nobody set")
	}

	// The same in a draft from before the service, and with one of them twice.
	a1, _ = swap("usr_test", a, "uploads")
	b1, _ = swap("usr_test", b, "cache")
	a2, cs1 := swap("usr_test", a, "uploads")
	if cs1 != draft.ID {
		t.Fatalf("it is in changeset %s, not in the draft", cs1)
	}
	var rev *domain.Revision
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) (err error) {
		rev, err = tx.ApplyChangeset(r.ctx, draft.ID)
		return err
	}))
	doc = rev.Document
	if got, want := mounts(doc.Resources[app]), a2+" /uploads, "+b1+" /cache ro"; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	for id, name := range map[string]string{a: "uploads", b: "cache", a1: "uploads (restored " + ShortID("bkp_1") + ")", a2: "uploads (restored " + ShortID("bkp_1") + ") 2", b1: "cache (restored " + ShortID("bkp_1") + ")", r.dbID: "orders"} {
		if x := doc.Resources[id]; x == nil || x.Name != name {
			t.Fatalf("%s is %+v, want %s", id, x, name)
		}
	}

	// No place, no swap: the restore stays ready, and the draft as it was.
	must(t, r.st.Tx(r.ctx, func(tx store.Tx) (err error) {
		if draft, err = tx.OpenChangeset(r.ctx, r.prod.ID, "usr_test"); err == nil {
			_, err = tx.AddPatch(r.ctx, draft.ID, domain.Patch{ResourceID: app, Op: domain.PatchDelete})
		}
		return err
	}))
	before, err := r.st.GetChangeset(r.ctx, draft.ID)
	must(t, err)
	rs, _ := ready(b1, "cache")
	if _, err := r.svc.Swap(r.ctx, rs.ID, "cache", "usr_test"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("into a service that is deleted: %v", err)
	}
	rs, err = r.st.GetRestore(r.ctx, rs.ID)
	must(t, err)
	cs, err := r.st.GetChangeset(r.ctx, draft.ID)
	must(t, err)
	if rs.State != store.RestoreReady || !reflect.DeepEqual(cs.Patches, before.Patches) {
		t.Fatalf("restore %s, draft %+v", rs.State, cs.Patches)
	}
}
