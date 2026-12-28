package bk

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

func TestParseUsage(t *testing.T) {
	list := `[{"id":"a","mutable":false,"inUse":true,"size":5,"createdAt":"2026-12-28T10:00:00Z","lastUsedAt":null,"usageCount":2,"parents":["b"],"description":"x","recordType":"regular","shared":false}]`
	rs, err := parseUsage([]byte(list))
	if err != nil || len(rs) != 1 || rs[0].ID != "a" || !rs[0].InUse || rs[0].Size != 5 || rs[0].Uses != 2 || !slices.Equal(rs[0].Parents, []string{"b"}) || !rs[0].LastUsed.IsZero() {
		t.Fatalf("%+v %v", rs, err)
	}
	if rs, err := parseUsage([]byte("{\"id\":\"a\",\"size\":1}\n{\"id\":\"b\",\"size\":2}\n")); err != nil || len(rs) != 2 || rs[1].Size != 2 {
		t.Fatalf("lines: %+v %v", rs, err)
	}
	if rs, err := parseUsage(nil); err != nil || rs != nil {
		t.Fatalf("nothing: %v %v", rs, err)
	}
	if _, err := parseUsage([]byte("Total: 0B")); err == nil {
		t.Fatal("text was taken")
	}
}

func TestLayerIDs(t *testing.T) {
	for id, ok := range map[string]bool{"k3xq1sv5p0w6yq2z8d7f9a1bc": true, "sha256:abc": true, "a,id~=.*": false, "": false, "a b": false, "a==b": false} {
		if layerID.MatchString(id) != ok {
			t.Errorf("%q", id)
		}
	}
}

func TestLedger(t *testing.T) {
	dir, now := t.TempDir(), time.Now().Truncate(time.Second)
	record := func(id string, used time.Time) layers.Record {
		return layers.Record{ID: id, Created: used, LastUsed: used, Description: "mount / from exec /bin/sh -c npm ci"}
	}
	a := layers.Build{ID: "1", Owner: "p/e/a", Start: now.Add(-10 * time.Second), End: now, Steps: []string{"[1/1] RUN npm ci"}}
	other := layers.Build{ID: "2", Owner: "p/e/b", Start: now.Add(-5 * time.Second)}
	// The mark another build left while it runs.
	done := inflight(dir, &other)
	if got := runningBuilds(dir); len(got) != 1 || got[0].ID != "2" || !got[0].End.IsZero() {
		t.Fatalf("running %+v", got)
	}
	var l ledger
	l.add([]layers.Record{record("before", now.Add(-8*time.Second)), record("beside", now.Add(-2*time.Second))}, &a, runningBuilds(dir), now, 50)
	if len(l.Records[0].Owners) != 1 || len(l.Records[1].Owners) != 0 {
		t.Fatalf("while the other runs: %+v", l.Records)
	}
	if err := l.write(dir); err != nil {
		t.Fatal(err)
	}
	done()
	inflight(dir, nil) // deleting layers is no build
	if got := runningBuilds(dir); len(got) != 0 {
		t.Fatalf("running %+v", got)
	}
	l = readLedger(dir)
	other.End, other.Steps = now.Add(time.Second), []string{"[1/1] RUN make"}
	l.add([]layers.Record{record("before", now.Add(-8*time.Second)), record("beside", now.Add(-2*time.Second))}, &other, nil, now, 50)
	if len(l.Records[0].Owners) != 1 || len(l.Records[1].Owners) != 1 || l.Records[1].Owners[0].Owner != "p/e/a" {
		t.Fatalf("after both: %+v", l.Records)
	}
	for i := range keepBuilds + 5 {
		l.add(nil, &layers.Build{ID: strconv.Itoa(i)}, nil, now, 50)
	}
	if len(l.Builds) != keepBuilds {
		t.Errorf("%d builds are remembered", len(l.Builds))
	}
	if err := os.WriteFile(ledgerFile(dir), []byte(`{"read":"2026`), 0o600); err != nil {
		t.Fatal(err)
	}
	if l := readLedger(dir); !l.Read.IsZero() || l.Records != nil {
		t.Error("a file that was cut off was taken")
	}
}

func TestGCPolicyFile(t *testing.T) {
	p := layers.Policy{MaxAge: 720 * time.Hour, MaxBytes: 10 << 30, MinFree: 1 << 30}
	req := &builderv1.CachePolicy{}
	for _, g := range p.GC() {
		req.Rules = append(req.Rules, &builderv1.CacheRule{Filters: g.Filters, KeepSeconds: int64(g.KeepFor / time.Second), All: g.All, MaxUsedBytes: g.MaxUsed, MinFreeBytes: g.MinFree})
	}
	c := &Config{Rootless: "always"}
	toml, spec := c.daemonSpec(gcTOML(req, 1))
	for _, want := range []string{
		"[[worker.oci.gcpolicy]]\n  filters = [\"type==exec.cachemount\"]\n  keepDuration = 2592000\n",
		"  filters = [\"type==source.local\",\"type==source.git.checkout\"]\n",
		"[[worker.oci.gcpolicy]]\n  all = true\n  maxUsedSpace = 10737418240\n",
		"[[worker.oci.gcpolicy]]\n  all = true\n  maxUsedSpace = 1152921504606846976\n  minFreeSpace = 1073741824\n",
	} {
		if !strings.Contains(toml, want) {
			t.Errorf("no %q in\n%s", want, toml)
		}
	}
	if _, other := c.daemonSpec(""); other == spec {
		t.Error("other rules must restart the daemon")
	}
	if own := gcTOML(&builderv1.CachePolicy{Rules: []*builderv1.CacheRule{{All: true, MaxUsedBytes: -1}}}, 77); !strings.Contains(own, "maxUsedSpace = 77\n") {
		t.Errorf("the builder's own limit: %s", own)
	}
	c.DaemonExtraArgs = []string{"--config=/etc/own.toml"}
	if toml, _ := c.daemonSpec(gcTOML(req, 1)); toml != "" {
		t.Errorf("somebody's own file would lose to %s", toml)
	}
}

func TestChangedFiles(t *testing.T) {
	work, src := t.TempDir(), t.TempDir()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	build := func(owner string) *builderv1.BuildResult {
		t.Helper()
		res := &builderv1.BuildResult{}
		if err := compareSource(work, owner, (&Config{CompareSourceMB: 1, CompareSourceFiles: 1000}).fingerprint(&Checkout{Dir: src, Root: src}), res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	write("package.json", "{}")
	write("src/a.ts", "1")
	write("gone.md", "x")
	if r := build("p/e/a"); r.ChangedFilesKnown {
		t.Error("the first build has nothing to compare with")
	}
	if r := build("p/e/a"); !r.ChangedFilesKnown || r.ChangedFilesTotal != 0 {
		t.Errorf("nothing changed: %+v", r)
	}
	write("src/a.ts", "2")
	write("new.ts", "x")
	_ = os.Remove(filepath.Join(src, "gone.md"))
	if r := build("p/e/a"); !slices.Equal(r.ChangedFiles, []string{"gone.md", "new.ts", "src/a.ts"}) || r.ChangedFilesTotal != 3 {
		t.Errorf("%v", r.ChangedFiles)
	}
	if r := build("p/e/b"); r.ChangedFilesKnown {
		t.Error("another service's files were compared")
	}
	if r := build(""); r.ChangedFilesKnown {
		t.Error("a build of nobody")
	}
	for i := range maxChanged + 10 {
		write("many/"+strconv.Itoa(i), "x")
	}
	if r := build("p/e/a"); len(r.ChangedFiles) != maxChanged || r.ChangedFilesTotal != maxChanged+10 {
		t.Errorf("%d of %d", len(r.ChangedFiles), r.ChangedFilesTotal)
	}
	es, _ := os.ReadDir(filepath.Join(work, "sources"))
	var m map[string]string
	if b, err := os.ReadFile(filepath.Join(work, "sources", es[0].Name())); err != nil || json.Unmarshal(b, &m) != nil || len(es) != 2 {
		t.Errorf("remembered %d", len(es))
	}
}
