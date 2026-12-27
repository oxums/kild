package image

import (
	"testing"
	"time"
)

// A pull that fetches nothing is stalled; one that fetches slowly, or unpacks, is not.
func TestStallWatch(t *testing.T) {
	t0 := time.Now()
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	w := stallWatch{limit: 10 * time.Second, moved: t0}
	for _, c := range []struct {
		at   int
		p    Progress
		want bool
	}{
		{9, Progress{Status: "downloading"}, false},
		{10, Progress{Status: "downloading"}, true}, // the registry never answered
		{11, Progress{Status: "downloading", DoneBytes: 1, TotalBytes: 9}, false},
		{20, Progress{Status: "downloading", DoneBytes: 2, TotalBytes: 9}, false},
		{29, Progress{Status: "downloading", DoneBytes: 2, TotalBytes: 9}, false},
		{30, Progress{Status: "downloading", DoneBytes: 2, TotalBytes: 9}, true},
		{31, Progress{Status: "unpacking", DoneBytes: 9, TotalBytes: 9}, false},
		{300, Progress{Status: "unpacking", DoneBytes: 9, TotalBytes: 9}, false},
	} {
		if got := w.stalled(c.p, at(c.at)); got != c.want {
			t.Errorf("after %d s with %+v: %v", c.at, c.p, got)
		}
	}
	if off := (stallWatch{moved: t0}); off.stalled(Progress{}, at(9999)) {
		t.Error("0 is no limit")
	}
}

func TestKept(t *testing.T) {
	kept := Kept([]string{"grafana/grafana", "sha256:abc", "ghcr.io/a/b:1", "127.0.0.1:5000/built/web@sha256:def"})
	for ref, want := range map[string]bool{"docker.io/grafana/grafana:latest": true, "docker.io/grafana/grafana:12": false, "ghcr.io/a/b:1": true, "x": false} {
		if kept(ref, "sha256:other") != want {
			t.Errorf("%s: kept %v", ref, !want)
		}
	}
	if !kept("docker.io/library/app:2", "sha256:abc") || kept("docker.io/library/app:2", "") {
		t.Error("by digest")
	}
	if !kept("kild-registry.internal/built/web:v3", "sha256:def") {
		t.Error("a node has it under another host name")
	}
}
