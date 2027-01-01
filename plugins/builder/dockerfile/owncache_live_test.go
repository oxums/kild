//go:build linux

package dockerfile

// A service that ignores the build cache (D481, D482), with a real BuildKit:
// just test-root builds

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lu2000luk/kild/core/layers"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

func TestOwnCacheOfAService(t *testing.T) {
	live := newLiveLayers(t)
	// A stage whose result is copied: a build that finds everything there loads
	// none of its steps, and BuildKit does not write down that it used them.
	const twin = "FROM docker.io/library/busybox:1.37 AS build\nRUN head -c 100000 /dev/urandom > /deps\nRUN cat /etc/hosts && md5sum /deps > /made\n" +
		"FROM docker.io/library/busybox:1.37\nCOPY --from=build /made /made\n"
	const web = twin + "RUN echo only web > /only\n"

	// build returns the commands that ran and were not taken from the cache.
	build := func(id, service, dockerfile string, cache *buildcachev1.CacheDescriptors, see func(*builderv1.BuildResponse)) (ran []string, said string) {
		t.Helper()
		names, cached := map[string]string{}, map[string]bool{}
		err := live.build(id, service, dockerfile, cache, func(ev *builderv1.BuildResponse) {
			if s := ev.GetStepStarted(); s != nil && strings.Contains(s.Name, "] RUN ") {
				names[s.StepId] = s.Name
			}
			if s := ev.GetStepFinished(); s != nil {
				cached[s.StepId] = s.Cached
			}
			said += ev.GetLog().GetText() + "\n"
			if see != nil {
				see(ev)
			}
		})
		if err != nil {
			t.Errorf("build %s: %v", id, err)
		}
		for id, name := range names {
			if !cached[id] {
				ran = append(ran, name)
			}
		}
		return ran, said
	}
	// own are the keys of the layers that text is in, each of its last use.
	own := func(all []*builderv1.CacheLayer, text string) (keys []string) {
		for _, l := range all {
			if strings.Contains(l.Description, text) {
				key := "nobody's"
				if len(l.UsedBy) > 0 {
					key = l.UsedBy[0].OwnKey
				}
				keys = append(keys, key)
			}
		}
		slices.Sort(keys)
		return keys
	}
	have := func(what, text string, want ...string) {
		t.Helper()
		if _, all := live.read(); !slices.Equal(own(all, text), want) {
			t.Errorf("%s: the keys of %q are %q, want %q", what, text, own(all, text), want)
		}
	}
	const deps, only = "head -c 100000", "echo only web"
	defer func() {
		if t.Failed() {
			_, all := live.read()
			for _, l := range all {
				t.Log(l)
			}
		}
	}()

	if ran, _ := build("1", "web", web, &buildcachev1.CacheDescriptors{}, nil); len(ran) != 3 {
		t.Fatalf("the first build ran %q", ran)
	}
	live.read()
	if ran, _ := build("2", "twin", twin, &buildcachev1.CacheDescriptors{}, nil); len(ran) != 0 {
		t.Fatalf("the same steps ran again for another service: %q", ran)
	}
	_, all := live.read()
	for _, l := range all {
		alone := !l.MaybeShared && len(l.UsedBy) == 1 && layers.Owner(l.UsedBy[0].Owner).Service() == "web"
		if strings.Contains(l.Description, deps) && alone || strings.Contains(l.Description, only) && !alone {
			t.Errorf("only web's: %v, and that is wrong: %v", alone, l)
		}
		if strings.Contains(l.Description, deps) {
			t.Logf("F91: what the twin took over without loading it: %v", l)
		}
	}

	// A clear while a build runs: the next one has its key, and is done first.
	started, ended := make(chan struct{}), make(chan struct{})
	start := sync.OnceFunc(func() { close(started) })
	go func() {
		defer close(ended)
		ran, _ := build("3", "web", web+"RUN sleep 15 && echo slow > /slow\n", &buildcachev1.CacheDescriptors{DropBefore: "a0"}, func(ev *builderv1.BuildResponse) {
			if strings.Contains(ev.GetStepStarted().GetName(), "sleep 15") {
				start()
			}
		})
		if len(ran) != 1 {
			t.Errorf("the build that ran already has to end as it began, and ran %q", ran)
		}
	}()
	select {
	case <-started:
	case <-ended:
		t.Fatal("the long build has ended already")
	}
	ran, said := build("4", "web", web, &buildcachev1.CacheDescriptors{OwnKey: "a1", Fresh: true, DropBefore: "a2"}, nil)
	if len(ran) != 3 || !strings.Contains(said, "kild-cache-a1.invalid") {
		t.Errorf("the build after the clear ran %q and said %s", ran, said)
	}
	select {
	case <-ended:
		t.Error("the long build ended first, so this showed nothing")
	default:
	}
	<-ended
	have("the older build ended last", only, "", "a1")

	// The key finds its own, and what only this service had without it goes.
	if ran, _ := build("5", "web", web, &buildcachev1.CacheDescriptors{OwnKey: "a1", DropBefore: "a3"}, nil); len(ran) != 0 {
		t.Errorf("the second build with the key ran %q", ran)
	}
	have("after the clear", only, "a1")
	have("after the clear", "echo slow")
	have("after the clear", deps, "", "a1") // the twin's too
	if ran, _ := build("6", "twin", twin, &buildcachev1.CacheDescriptors{DropBefore: "a4"}, nil); len(ran) != 0 {
		t.Errorf("another service lost something: %q ran", ran)
	}

	// The switch off: nothing is found, and nothing is left for long.
	for _, key := range []string{"b1", "b2"} {
		if ran, _ := build(key, "web", web, &buildcachev1.CacheDescriptors{Disabled: true, OwnKey: key, Fresh: true, DropBefore: key}, nil); len(ran) != 3 {
			t.Errorf("without a cache only %q ran", ran)
		}
		have("switched off", only, key)
		have("switched off", deps, "", key)
	}
	if ran, _ := build("7", "twin", twin, &buildcachev1.CacheDescriptors{DropBefore: "b3"}, nil); len(ran) != 0 {
		t.Errorf("another service lost something: %q ran", ran)
	}

	// The name is in the hosts of the steps, and in nothing that was pushed.
	files := 0
	if err := filepath.WalkDir(live.registry, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if z, err := gzip.NewReader(bytes.NewReader(b)); err == nil {
			if b, err = io.ReadAll(z); err != nil {
				return err
			}
		}
		files++
		if bytes.Contains(b, []byte("kild-cache-")) {
			t.Errorf("the key is in %s", p)
		}
		return nil
	}); err != nil || files < 5 {
		t.Errorf("read %d files of the registry: %v", files, err)
	}
}
