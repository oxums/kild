package keep

import (
	"fmt"
	"testing"
	"time"
)

func TestSay(t *testing.T) {
	name := func(l Loss) string { return l.Name }
	day := time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC)
	if got := Say(nil, name); got != "" {
		t.Fatalf("nothing is lost, and it says %q", got)
	}
	got := Say([]Loss{{Name: "db", One: "backup", Many: "backups", Count: 1, Bytes: 5 << 20, Oldest: day}, {Note: "And a replica copies everything again."}}, name)
	if want := "This deletes 1 backup of db (5.0 MiB, the oldest from 2026-03-03). And a replica copies everything again."; got != want {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	var ls []Loss
	for i := range 7 {
		ls = append(ls, Loss{Name: fmt.Sprintf("db%d", i), One: "backup", Many: "backups", Count: 2, Oldest: day.AddDate(0, 0, -i)})
	}
	got = Say(ls, name)
	if want := "; 4 backups in 2 more places (the oldest from 2026-02-25)."; got[len(got)-len(want):] != want {
		t.Fatalf("the rest is not counted: %q", got)
	}
}
