package domain

import (
	"encoding/json"
	"reflect"
	"testing"
)

// haDoc is a converted database "db" with everything a group brings, and an app beside it.
func haDoc() *Document {
	raw := func(s string) json.RawMessage { return json.RawMessage(s) }
	doc := NewDocument()
	doc.Resources = map[string]*Resource{
		"db": {
			Kind: KindDatabase, Name: "Shop DB", Hostname: "shop-db",
			Spec:    raw(`{"source":{"image":"kild/postgres-ha:18"},"config":{"startCommand":"patroni","memoryLimitMB":512,"domains":[{"host":"db.example.com"}],"placement":{"node":"n1"}}}`),
			Volumes: []VolumeAttachment{{Volume: "data", MountPath: "/var/lib/postgresql/data"}},
			Files:   []FileMount{{ID: HAFilePrefix + "conf", Path: "/etc/patroni.yml"}, {ID: "mine", Path: "/etc/mine"}},
			HA: &HAPart{Of: "db", Part: HADatabase, Alias: "shop-db-1",
				Before: raw(`{"spec":{"source":{"image":"postgres:18"},"config":{"startCommand":"postgres -c work_mem=8MB","memoryLimitMB":256}},"hostname":""}`)},
		},
		"m2":    {Kind: KindService, Name: "shop-db-2", Spec: raw(`{}`), Volumes: []VolumeAttachment{{Volume: "data2", MountPath: "/var/lib/postgresql/data"}}, HA: &HAPart{Of: "db", Part: HAMember, Alias: "shop-db-2"}},
		"p1":    {Kind: KindService, Name: "shop-db proxy", Spec: raw(`{"config":{"memoryLimitMB":64}}`), HA: &HAPart{Of: "db", Part: HAProxy}},
		"ro":    {Kind: KindService, Name: "shop-db-ro", Spec: raw(`{}`), HA: &HAPart{Of: "db", Part: HAReader, Alias: "shop-db-ro"}},
		"data":  {Kind: KindVolume, Name: "data", Spec: raw(`{}`)},
		"data2": {Kind: KindVolume, Name: "data2", Spec: raw(`{}`), HA: &HAPart{Of: "db", Part: HAVolume}},
		"app":   {Kind: KindService, Name: "app", Spec: raw(`{"source":{"image":"app"}}`)},
	}
	return doc
}

func TestNetworkName(t *testing.T) {
	doc := haDoc()
	for id, want := range map[string]string{"db": "shop-db-1", "m2": "shop-db-2", "p1": "shop-db", "ro": "shop-db-ro", "app": "app"} {
		if got := NetworkName(doc, id); got != want {
			t.Errorf("%s answers to %q, want %q", id, got, want)
		}
	}
	if got := HAFront(doc, "db"); got != "p1" {
		t.Errorf("connections go to %q", got)
	}
	if got := HAFront(doc, "app"); got != "app" {
		t.Errorf("an app goes through %q", got)
	}
	if got := HAParts(doc, "db"); !reflect.DeepEqual(got, []string{"data2", "db", "m2", "p1", "ro"}) {
		t.Errorf("parts %v", got)
	}
}

func TestWithoutHA(t *testing.T) {
	doc := haDoc()
	plain := WithoutHA(doc)
	if len(plain.Resources) != 3 || plain.Resources["db"] == nil || plain.Resources["data"] == nil || plain.Resources["app"] == nil {
		t.Fatalf("left over: %v", plain.Resources)
	}
	db := plain.Resources["db"]
	cfg := db.config()
	if db.HA != nil || cfg["startCommand"] != "postgres -c work_mem=8MB" || cfg["placement"] != nil {
		t.Errorf("the group's settings stay: %s", db.Spec)
	}
	if cfg["memoryLimitMB"] != 512.0 || cfg["domains"] == nil {
		t.Errorf("a person's changes are gone: %s", db.Spec)
	}
	if len(db.Files) != 1 || db.Files[0].ID != "mine" {
		t.Errorf("files %v", db.Files)
	}
	if EffectiveHostnames(plain)["db"] != "shop-db" {
		t.Errorf("address %q", EffectiveHostnames(plain)["db"])
	}
	if doc.Resources["db"].HA == nil || len(doc.Resources) != 7 {
		t.Error("the document itself changed")
	}
	// The primary is on a volume the group made: that is where the data is now.
	doc.Resources["db"].Volumes[0].Volume = "data2"
	if plain = WithoutHA(doc); plain.Resources["data2"] == nil || plain.Resources["data2"].HA != nil {
		t.Error("the volume with the data went with the group")
	}
	none := NewDocument()
	if WithoutHA(none) != none || HARunning(none) != none {
		t.Error("a document without groups is copied")
	}
}

// An edit made on the plain document reaches the real one, and the group stays whole.
func TestOnHA(t *testing.T) {
	doc := haDoc()
	edited := WithoutHA(doc).Clone()
	edited.Resources["app"].Name = "shop"
	edited.Resources["db"].setConfig(map[string]any{"memoryLimitMB": 1024})
	got, err := OnHA(doc, edited)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Resources) != 7 || got.Resources["app"].Name != "shop" {
		t.Fatalf("%v", got.Resources)
	}
	db := got.Resources["db"]
	if !db.InHA(HADatabase) || db.config()["memoryLimitMB"] != 1024.0 || db.config()["startCommand"] != "patroni" || len(db.Files) != 2 {
		t.Errorf("%s %+v", db.Spec, db.HA)
	}
}

func TestHARunning(t *testing.T) {
	run := HARunning(haDoc())
	if run.Resources["db"].config()["domains"] != nil || run.Resources["p1"].config()["domains"] == nil {
		t.Errorf("db %s, proxy %s", run.Resources["db"].Spec, run.Resources["p1"].Spec)
	}
	if run.Resources["p1"].config()["memoryLimitMB"] != 64.0 {
		t.Error("the proxy's own settings are gone")
	}
}

// Renamed while it was a group: everybody connects to the new address, so it stays.
func TestUnHAKeepsNewAddress(t *testing.T) {
	doc := haDoc()
	doc.Resources["db"].Hostname = "orders"
	UnHA(doc, "db")
	if got := EffectiveHostnames(doc)["db"]; got != "orders" {
		t.Errorf("address %q", got)
	}
}
