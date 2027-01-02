package rotation_test

import (
	"slices"
	"testing"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/rotation"
	"github.com/lu2000luk/kild/core/rotation/rotationtest"
)

// TestPasswordOnlyInAFile: a service that has the database's password only in a
// mounted file must have the new one before the old one is retired, whether the
// file is its own or a shared one. Both are secret files, which are sealed: what
// they refer to is not to be seen in the document. At no step may a service run
// with a password the database refuses.
func TestPasswordOnlyInAFile(t *testing.T) {
	w := newWorld()
	env := w.h.PostgresTemplate("env_1", "prj_1")
	doc := env.Head().Document
	const text = "password = ${{ Postgres.POSTGRES_PASSWORD }}\n"
	off := false
	doc.SharedFiles = map[string]domain.SharedFile{"db.ini": {Content: rotationtest.Seal("env_1", "shared", "file:db.ini", text), Sealed: true}}
	for id, f := range map[string]domain.FileMount{
		"mailer":  {ID: "file_1", Path: "/etc/db.ini", Content: rotationtest.Seal("env_1", "mailer", "file:file_1", text), Sealed: true},
		"reports": {ID: "file_1", Path: "/etc/db.ini", Shared: "db.ini"},
		"manual":  {ID: "file_1", Path: "/srv/example.ini", Content: text, Template: &off}, // only shows how it is written
	} {
		doc.Resources[id] = &domain.Resource{Kind: domain.KindService, Name: id, Files: []domain.FileMount{f}}
		env.Running[id] = 1
	}
	id := w.start(t, "env_1", "db", "POSTGRES_PASSWORD")
	r := w.drive(t, id, func() {
		if err := w.h.Working("env_1", "api", "worker", "mailer", "reports"); err != nil {
			t.Fatal(err)
		}
	})
	if r.State != rotation.StateSucceeded {
		t.Fatalf("state %s: %s", r.State, r.Error)
	}
	got := slices.Sorted(slices.Values(w.h.Deploys))
	if want := []string{"api@2", "mailer@2", "reports@2", "worker@2"}; !slices.Equal(got, want) {
		t.Errorf("deployed again: %v, want %v", got, want)
	}
}
