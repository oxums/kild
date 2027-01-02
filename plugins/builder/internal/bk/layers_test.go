package bk

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/layers"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
	sdk "github.com/lu2000luk/kild/sdk/go"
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

// fakeBuildctl lists what is in dir/list, and writes down what it is told to prune.
// The build in dir/starts begins while it lists.
func fakeBuildctl(t *testing.T, dir string) Tools {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a shell script stands for buildctl")
	}
	tools := Tools{Buildctl: filepath.Join(dir, "buildctl"), State: dir}
	if err := os.WriteFile(tools.Buildctl, []byte("#!/bin/sh\ncd '"+dir+"' || exit 1\n[ \"$3\" = du ] && { [ -e starts ] && mv starts inflight/"+markOf(os.Getpid())+"900; exec cat list; }\necho \"$@\" >>pruned\n"), 0o700); err != nil { //nolint:gosec // it is run
		t.Fatal(err)
	}
	return tools
}

func listLayers(t *testing.T, dir string, rs ...layers.Record) {
	t.Helper()
	raw, err := json.Marshal(rs)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "list"), raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// After a build goes what its service ignores now. But a build that runs beside
// it may have found one of these layers already, and that is known at its end.
func TestNothingGoesWhileAnotherBuildRuns(t *testing.T) {
	dir := t.TempDir()
	tools := fakeBuildctl(t, dir)
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}, Conf: func() *Config { return &Config{LayerServices: 50, LayerListSeconds: 20} }}
	at := func(s int) time.Time { return time.Now().Add(time.Duration(s-60) * time.Second) }
	old := layers.Record{ID: "old", Created: at(1), LastUsed: at(5), Type: "regular", Description: "mount / from exec /bin/sh -c make"}
	listLayers(t, dir, old)
	if _, err := b.update(t.Context(), tools, dir, &layers.Build{ID: "1", Owner: "p/e/a", Start: at(0), End: at(6), Steps: []string{"[1/1] RUN make"}}); err != nil {
		t.Fatal(err)
	}
	build := func(id string, start int) string {
		listLayers(t, dir, old, layers.Record{ID: "new" + id, Created: at(start + 1), LastUsed: at(start + 2), Type: "regular", Description: old.Description})
		b.remember(tools, layers.Build{ID: id, Owner: "p/e/a", Key: "k1", Start: at(start), End: at(start + 3), Steps: []string{"[1/1] RUN make"}}, "k2")
		pruned, _ := os.ReadFile(filepath.Join(dir, "pruned"))
		return string(pruned)
	}
	done := inflight(dir, &layers.Build{ID: "9", Owner: "p/e/b", Start: at(15)})
	if got := build("2", 20); got != "" {
		t.Errorf("deleted under a running build: %s", got)
	}
	done()
	if got := build("3", 30); !strings.Contains(got, "id==old") || strings.Contains(got, "id==new") {
		t.Errorf("the build after it deleted %q", got)
	}
}

// Clearing the cache of a service after its build: another build that begins while
// BuildKit still makes the list may have found one of its layers, so that one is waited
// for. What two services share stays, and so does what the other build turned out to use.
func TestClearWaitsForOtherBuilds(t *testing.T) {
	dir := t.TempDir()
	tools := fakeBuildctl(t, dir)
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}, Conf: func() *Config { return &Config{LayerServices: 50, LayerListSeconds: 20} }}
	from := time.Now().Add(-10 * time.Minute)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	used := map[string]int{"own": 5, "shared": 5, "found": 5}
	list := func() {
		var rs []layers.Record
		for _, id := range []string{"own", "shared", "found"} {
			rs = append(rs, layers.Record{ID: id, Created: at(1), LastUsed: at(used[id]), Type: "regular", Description: "mount / from exec /bin/sh -c make " + id})
		}
		listLayers(t, dir, rs...)
	}
	built := func(id string, owner layers.Owner, start int, ids ...string) layers.Build {
		r := layers.Build{ID: id, Owner: owner, Start: at(start), End: at(start + 6)}
		for _, l := range ids {
			used[l], r.Steps = start+5, append(r.Steps, "[1/1] RUN make "+l)
		}
		list()
		return r
	}
	end := func(r layers.Build) {
		t.Helper()
		if _, err := b.update(t.Context(), tools, dir, &r); err != nil {
			t.Fatal(err)
		}
	}
	pruned := func() string { out, _ := os.ReadFile(filepath.Join(dir, "pruned")); return string(out) }
	end(built("1", "p/e/a", 0, "own", "shared", "found"))
	end(built("2", "p/e/b", 20, "shared"))
	clears := built("3", "p/e/a", 40, "own", "shared", "found")
	end(clears)

	other := layers.Build{ID: "4", Owner: "p/e/b", Start: at(60)}
	raw, err := json.Marshal(other)
	if err == nil {
		err = errors.Join(os.MkdirAll(filepath.Join(dir, "inflight"), 0o700), os.WriteFile(filepath.Join(dir, "starts"), raw, 0o600))
	}
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { b.clearAfter(tools, clears); close(done) }()
	for deadline := time.Now().Add(20 * time.Second); len(runningBuilds(dir)) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it never looked at the layers")
		}
	}
	time.Sleep(500 * time.Millisecond)
	if got := pruned(); got != "" {
		t.Fatalf("deleted under a running build: %s", got)
	}
	end(built("4", "p/e/b", 60, "found"))
	if err := os.Remove(filepath.Join(dir, "inflight", markOf(os.Getpid())+"900")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("it waits for a build that is over")
	}
	if got := pruned(); !strings.Contains(got, "id==own") || strings.Contains(got, "id==shared") || strings.Contains(got, "id==found") {
		t.Errorf("deleted %q", got)
	}
}

// BuildKit keeps only the last use of a layer. One that nobody could write down
// is not forgotten, so that no other service deletes the layer as its own.
func TestUseThatWasLost(t *testing.T) {
	b := &Builder{Env: &sdk.Env{Logger: slog.New(slog.DiscardHandler)}, Conf: func() *Config { return &Config{LayerServices: 50} }}
	from := time.Now().Add(-time.Minute)
	at := func(s int) time.Time { return from.Add(time.Duration(s) * time.Second) }
	killed := func(mark string) func(*testing.T, string, Tools, layers.Build) {
		return func(t *testing.T, dir string, _ Tools, run layers.Build) {
			inflight(dir, &layers.Build{ID: run.ID, Owner: run.Owner, Start: run.Start})
			m := marks(dir, true)
			if len(m) != 1 || os.Rename(m[0], filepath.Join(filepath.Dir(m[0]), mark)) != nil {
				t.Fatal(m)
			}
		}
	}
	for name, lose := range map[string]func(*testing.T, string, Tools, layers.Build){
		"BuildKit did not answer": func(t *testing.T, dir string, tools Tools, run layers.Build) {
			if err := os.Remove(filepath.Join(dir, "list")); err != nil {
				t.Fatal(err)
			}
			if _, err := b.update(t.Context(), tools, dir, &run); err == nil {
				t.Fatal("it answered")
			}
		},
		"Kild ended during the build": killed("999999999-1-1"),
		// Process ids begin anew with each builder of a build machine. A mark that stays
		// would also keep every later build from clearing, as one seems to go on.
		"its builder was killed, and the next one has its id": killed(strconv.Itoa(os.Getpid()) + "-1-1"),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tools := fakeBuildctl(t, dir)
			build := func(id, owner string, start int) layers.Build {
				return layers.Build{ID: id, Owner: layers.Owner(owner), Start: at(start), End: at(start + 5), Steps: []string{"[1/1] RUN npm ci"}}
			}
			ends := func(run layers.Build) layers.Record {
				t.Helper()
				listLayers(t, dir, layers.Record{ID: "deps", Created: at(1), LastUsed: run.End, Type: "regular", Description: "mount / from exec /bin/sh -c npm ci"})
				l, err := b.update(t.Context(), tools, dir, &run)
				if err != nil {
					t.Fatal(err)
				}
				return l.Records[0]
			}
			own := func(r layers.Record) bool {
				return r.OnlyOf(func(o layers.Owner) bool { return o == "p/e/a" })
			}
			if r := ends(build("1", "p/e/a", 0)); !own(r) {
				t.Fatalf("its maker's: %+v", r)
			}
			lose(t, dir, tools, build("2", "p/e/b", 20))
			if r := ends(build("3", "p/e/a", 40)); own(r) {
				t.Errorf("another service used it too, and it may be deleted: %+v", r)
			}
			if left := marks(dir, false); len(left) != 0 {
				t.Errorf("marks that stay for good: %q", left)
			}
		})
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
