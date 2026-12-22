package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecideMode(t *testing.T) {
	marker := instanceMarker{Name: "kild", Bin: "/usr/local/bin/kild", Port: 7680, Path: "/etc/kild/instances/kild.json"}
	cases := []struct {
		name         string
		f            modeFacts
		mode, source string
		err          bool
	}{
		{"linux with a marker", modeFacts{GOOS: "linux", Markers: []instanceMarker{marker}}, modeInstance, "marker", false},
		{"linux with only the unit", modeFacts{GOOS: "linux", Unit: "/etc/systemd/system/kild.service", UnitName: "kild"}, modeInstance, "unit", false},
		{"linux, nothing installed", modeFacts{GOOS: "linux"}, modeUser, "none", false},
		{"a node of another Kild", modeFacts{GOOS: "linux", Markers: []instanceMarker{{Name: "kild", Node: true}}}, modeInstance, "marker", false},
		{"forced instance on a node", modeFacts{GOOS: "linux", Env: "instance", Markers: []instanceMarker{{Name: "kild", Node: true}}}, modeInstance, "env", false},
		{"windows", modeFacts{GOOS: "windows"}, modeUser, "os", false},
		{"slim build on a host with an instance", modeFacts{GOOS: "linux", Slim: true, Markers: []instanceMarker{marker}}, modeUser, "slim", false},
		{"forced user beats the marker", modeFacts{GOOS: "linux", Config: "user", Markers: []instanceMarker{marker}}, modeUser, "config", false},
		{"flag beats env beats config", modeFacts{GOOS: "linux", Flag: "user", Env: "instance", Config: "instance", Markers: []instanceMarker{marker}}, modeUser, "flag", false},
		{"auto is not forcing", modeFacts{GOOS: "linux", Env: "auto", Markers: []instanceMarker{marker}}, modeInstance, "marker", false},
		{"forced instance with nothing installed", modeFacts{GOOS: "linux", Env: "instance"}, "", "", true},
		{"forced instance on windows", modeFacts{GOOS: "windows", Flag: "instance"}, "", "", true},
		{"forced instance in the slim build", modeFacts{GOOS: "linux", Slim: true, Config: "instance", Markers: []instanceMarker{marker}}, "", "", true},
		{"unknown forced value", modeFacts{GOOS: "linux", Env: "server"}, "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := decideMode(c.f)
			if (err != nil) != c.err {
				t.Fatalf("err = %v, want error %v", err, c.err)
			}
			if !c.err && (r.Mode != c.mode || r.Source != c.source) {
				t.Fatalf("got %s (%s), want %s (%s): %s", r.Mode, r.Source, c.mode, c.source, r.Why)
			}
		})
	}
}

func TestDecideModeLocal(t *testing.T) {
	r, _ := decideMode(modeFacts{GOOS: "linux", Slim: true, Markers: []instanceMarker{{Name: "kild", Bin: "/usr/local/bin/kild"}}})
	if r.Hint == "" {
		t.Fatal("the slim build on an instance host should point at the full binary")
	}
	r, _ = decideMode(modeFacts{GOOS: "linux", Unit: "/u/kild.service", UnitName: "kild", UnitPort: 9000})
	if m, ok := r.Instance(); !ok || m.URL() != "http://127.0.0.1:9000" {
		t.Fatalf("unit-only install: %+v %v", m, ok)
	}
	r, _ = decideMode(modeFacts{GOOS: "linux", Markers: []instanceMarker{{Name: "kild", Node: true, Path: "/m/kild.json"}}})
	if _, ok := r.Instance(); ok || r.Node == nil || !strings.Contains(r.Why, "/m/kild.json") {
		t.Fatalf("a node has an agent and no instance to talk to: %+v", r)
	}
	r, _ = decideMode(modeFacts{GOOS: "linux", Markers: []instanceMarker{{Name: "a-node", Node: true}, {Name: "kild", Path: "/m/kild.json"}}})
	if m, ok := r.Instance(); !ok || m.Name != "kild" || r.Why != "/m/kild.json" {
		t.Fatalf("a server beside a node's agent stays the instance: %+v", r)
	}
	all := []instanceMarker{{Name: "kild"}, {Name: "staging-eu"}}
	if got := localInstanceID(all[0], all); got != "local" {
		t.Fatal(got)
	}
	if got := localInstanceID(all[1], all); got != "local_staging_eu" {
		t.Fatal(got)
	}
	if got := localInstanceID(all[1], all[1:]); got != "local" {
		t.Fatal("the only instance is local, whatever its name:", got)
	}
}

func TestModeFlagFromArgs(t *testing.T) {
	for args, want := range map[string]string{"logs --mode user": "user", "--mode=instance status": "instance", "run -- --mode user": "", "status": ""} {
		if got := modeFlagFromArgs(strings.Fields(args)); got != want {
			t.Errorf("%q: got %q, want %q", args, got, want)
		}
	}
}

func TestReadInstanceMarkers(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "kild.json"), []byte(`{"name":"kild","bin":"/usr/local/bin/kild","dataDir":"/var/lib/kild","port":7680,"version":"0.4.2"}`), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "broken.json"), []byte(`{`), 0o644)
	ms := readInstanceMarkers(dir)
	if len(ms) != 2 {
		t.Fatalf("got %d markers", len(ms))
	}
	byName := map[string]instanceMarker{}
	for _, m := range ms {
		byName[m.Name] = m
	}
	if byName["kild"].Port != 7680 || byName["kild"].Version != "0.4.2" {
		t.Fatalf("kild: %+v", byName["kild"])
	}
	if _, ok := byName["broken"]; !ok {
		t.Fatal("an unreadable marker still counts, named after its file")
	}
}
