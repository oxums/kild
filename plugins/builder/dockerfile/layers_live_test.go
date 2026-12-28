//go:build linux

package dockerfile

// Whose layers they are (F13 of docs/36, D395), deleting them and the rules
// BuildKit gets, with a real BuildKit: just test-root builds

import (
	"context"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/layers"
	"github.com/lu2000luk/kild/core/registry"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

func TestLayersOfServices(t *testing.T) {
	if os.Getenv("KILD_TEST_BUILD_LIMITS") == "" || os.Geteuid() != 0 {
		t.Skip("it needs root and the network: just test-root builds")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	client, _ := liveBuilder(t, ctx, "root")
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)

	pol := layers.Policy{MaxAge: 720 * time.Hour, MaxBytes: 5 << 30, MinFree: 100 << 20}
	policy := &builderv1.CachePolicy{}
	for _, g := range pol.GC() {
		policy.Rules = append(policy.Rules, &builderv1.CacheRule{Filters: g.Filters, KeepSeconds: int64(g.KeepFor / time.Second), All: g.All, MaxUsedBytes: g.MaxUsed, MinFreeBytes: g.MinFree})
	}
	build := func(id, service, dockerfile string) error {
		st, err := client.Build(ctx, connect.NewRequest(&builderv1.BuildRequest{BuildId: id, CacheOwner: "shop/prod/" + service, CachePolicy: policy,
			Source: &builderv1.Source{DockerfileInline: dockerfile}, ImageRef: strings.TrimPrefix(srv.URL, "http://") + "/kild/" + service + ":a"}))
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		for st.Receive() {
			if s := st.Msg().GetLog().GetText(); s != "" {
				t.Log(service + ": " + s)
			}
		}
		return st.Err()
	}
	read := func() (*builderv1.CacheInfo, []*builderv1.CacheLayer) {
		t.Helper()
		// The list is made after the build's stream has ended.
		for end := time.Now().Add(30 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			st, err := client.ReadCaches(ctx, connect.NewRequest(&builderv1.ReadCachesRequest{Fresh: true}))
			if err != nil {
				t.Fatal(err)
			}
			var info *builderv1.CacheInfo
			var all []*builderv1.CacheLayer
			for st.Receive() {
				if i := st.Msg().GetInfo(); i != nil {
					info = i
				}
				all = append(all, st.Msg().GetLayers().GetLayers()...)
			}
			if err := st.Err(); err != nil {
				t.Fatal(err)
			}
			if info != nil && !info.Busy || time.Now().After(end) {
				return info, all
			}
		}
	}
	// owners of the layers whose description has text, "" for one that nobody has.
	owners := func(all []*builderv1.CacheLayer, text string) (out []string) {
		for _, l := range all {
			if strings.Contains(l.Description, text) {
				var who []string
				for _, u := range l.UsedBy {
					who = append(who, layers.Owner(u.Owner).Service())
				}
				slices.Sort(who)
				out = append(out, strings.Join(who, "+"))
			}
		}
		slices.Sort(out)
		return out
	}

	defer func() {
		if t.Failed() {
			_, all := read()
			for _, l := range all {
				t.Log(l)
			}
		}
	}()

	const from = "FROM docker.io/library/busybox:1.37\n"
	const install = "RUN --mount=type=cache,target=/store head -c 3000000 /dev/urandom > /deps && echo x > /store/x\n"
	// The same base, and after another first step the same command: the records read the same.
	web, api := from+"RUN echo web > /name\n"+install, from+"RUN echo api > /name\n"+install
	for _, b := range [][3]string{{"1", "web", web}, {"2", "api", api}} {
		if err := build(b[0], b[1], b[2]); err != nil {
			t.Fatal(err)
		}
		read()
	}
	info, all := read()
	if !info.Running || info.Outside || info.ReadMs == 0 || info.Problem != "" {
		t.Errorf("cache %v", info)
	}
	for text, want := range map[string][]string{
		"pulled from docker.io/library/busybox": {"api+web"},
		"echo web":                              {"web"},
		"echo api":                              {"api"},
		"mount / from exec /bin/sh -c head":     {"api", "web"},
		"cached mount /store":                   {"api+web"},
	} {
		if got := owners(all, text); !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", text, got, want)
		}
	}

	// A third service whose build finds everything there touches only the last layer, and uses them all.
	if err := build("3", "copy", web); err != nil {
		t.Fatal(err)
	}
	_, all = read()
	if got := owners(all, "echo web"); !slices.Equal(got, []string{"copy+web"}) {
		t.Errorf("a build that reused everything: %q", got)
	}

	// Two at the same time: nobody may get what is the other's.
	errs := make(chan error, 2)
	for _, s := range []string{"left", "right"} {
		go func() {
			errs <- build("4"+s, s, from+"RUN echo "+s+" && sleep 2\nRUN sleep 1 && head -c 1000 /dev/urandom > /same\n")
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	_, all = read()
	for _, s := range []string{"left", "right"} {
		if got := owners(all, "echo "+s); !slices.Equal(got, []string{s}) {
			t.Errorf("%s beside another: %q", s, got)
		}
	}
	if got := owners(all, "/dev/urandom > /same"); len(got) != 2 || strings.Contains(strings.Join(got, ""), "+") {
		t.Errorf("the same command at the same time: %q", got)
	}

	// Deleting: what others stand on stays, and in the right order all goes.
	id := func(text string) string {
		i := slices.IndexFunc(all, func(l *builderv1.CacheLayer) bool { return strings.Contains(l.Description, text) })
		if i < 0 {
			t.Fatalf("no layer %q", text)
		}
		return all[i].Id
	}
	first := id("echo api")
	res, err := client.PruneCache(ctx, connect.NewRequest(&builderv1.PruneCacheRequest{Cache: "main", Ids: []string{first}}))
	if err != nil || len(res.Msg.Deleted) != 0 {
		t.Errorf("a layer that another stands on: %v %v", res, err)
	}
	var top string
	for _, l := range all {
		if slices.Contains(l.Parents, first) {
			top = l.Id
		}
	}
	res, err = client.PruneCache(ctx, connect.NewRequest(&builderv1.PruneCacheRequest{Cache: "main", Ids: []string{top, first}}))
	if err != nil || len(res.Msg.Deleted) != 2 || res.Msg.FreedBytes < 3000000 {
		t.Errorf("both: %v %v", res, err)
	}
	if _, all = read(); len(owners(all, "echo api")) != 0 || len(owners(all, "echo web")) != 1 {
		t.Error("another service's layer went, or this one is still there")
	}
	if _, err := client.PruneCache(ctx, connect.NewRequest(&builderv1.PruneCacheRequest{Cache: "main", Ids: []string{"a,id~=.*"}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a filter as an id: %v", err)
	}

	// Other rules restart the daemon with the next build, and the layers stay.
	policy.Rules[len(policy.Rules)-1].MinFreeBytes++
	if err := build("5", "web", web); err != nil {
		t.Fatal(err)
	}
	before := all
	if _, all = read(); !slices.Equal(owners(all, "echo web"), []string{"copy+web"}) {
		t.Errorf("after a restart: %q", owners(all, "echo web"))
	}
	// BuildKit applies its rules a second after its start. None of them fits a layer
	// here, so it may not take a single one (a free-space limit alone made it).
	time.Sleep(3 * time.Second)
	_, all = read()
	for _, l := range before {
		if !slices.ContainsFunc(all, func(x *builderv1.CacheLayer) bool { return x.Id == l.Id }) {
			t.Errorf("BuildKit deleted a layer no rule is for: %v", l)
		}
	}
}
