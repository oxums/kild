package docker

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPullFold(t *testing.T) {
	f := newPullFold("nginx:1", time.Now())
	msg := func(id, status string, cur, total uint64) pullMsg {
		m := pullMsg{ID: id, Status: status}
		m.ProgressDetail.Current, m.ProgressDetail.Total = cur, total
		return m
	}
	f.add(msg("1", "Pulling from library/nginx", 0, 0)) // the tag, not a layer
	if len(f.p.Layers) != 0 || f.p.Phase != "resolving" {
		t.Fatalf("not a layer: %+v", f.p)
	}
	f.add(msg("aaa", "Already exists", 0, 0))
	f.add(msg("bbb", "Pulling fs layer", 0, 0))
	f.add(msg("bbb", "Downloading", 300, 1000))
	if l := f.p.Layers[1]; f.p.Phase != "downloading" || l.Status != "downloading" || l.Current != 300 || l.Total != 1000 {
		t.Fatalf("downloading: %+v", f.p)
	}
	f.add(msg("bbb", "Download complete", 0, 0))
	if l := f.p.Layers[1]; f.p.Phase != "extracting" || l.Current != 1000 {
		t.Fatalf("downloaded: %+v", f.p)
	}
	f.add(msg("bbb", "Extracting", 200, 1000))
	f.finish(nil)
	if f.p.Phase != "done" || f.p.Layers[0].Status != "exists" || f.p.Layers[1].Status != "done" || f.p.FinishedAtMs == 0 {
		t.Fatalf("done: %+v", f.p)
	}
	g := newPullFold("nope:1", time.Now())
	g.finish(errors.New("pull nope:1: manifest unknown. Check the image name and tag"))
	if g.p.Phase != "failed" || g.p.Error == "" {
		t.Fatalf("failed: %+v", g.p)
	}
}

// Docker's words for a registry that knows no tokens, like the one of AWS.
func TestExplainPullNoLogin(t *testing.T) {
	const host = "123456789012.dkr.ecr.eu-central-1.amazonaws.com"
	if got := explainPull(host+"/app:1", errors.New(`Head "https://`+host+`/v2/app/manifests/1": no basic auth credentials`)).Error(); !strings.Contains(got, "Add a login for "+host) {
		t.Error(got)
	}
}

func TestExplainPullPlatform(t *testing.T) {
	for _, msg := range []string{
		"no matching manifest for linux/riscv64 in the manifest list entries",
		"no matching manifest for linux/arm64/v8 in the manifest list entries: no match for platform in manifest: not found", // containerd image store
	} {
		if got := explainPull("mariadb:11", errors.New(msg)).Error(); !strings.Contains(got, "no build for this architecture") {
			t.Errorf("%q: %q", msg, got)
		}
	}
	if got := explainPull("nope:1", errors.New("manifest for nope:1 not found: manifest unknown")).Error(); !strings.Contains(got, "Check the image name and tag") {
		t.Errorf("%q", got)
	}
}
