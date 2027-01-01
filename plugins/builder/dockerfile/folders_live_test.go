//go:build linux

package dockerfile

// Cache folders filled from archives (D470), with a real BuildKit and the real helper:
// just test-root builds

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/toolcache/folders"
	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

func TestFoldersOfABuild(t *testing.T) {
	if os.Getenv("KILD_TEST_BUILD_LIMITS") == "" || os.Geteuid() != 0 {
		t.Skip("it needs root and the network: just test-root builds")
	}
	for _, as := range []string{"root", os.Getenv("KILD_TEST_BUILD_LIMITS")} { // BuildKit as root, and without
		t.Run(as, func(t *testing.T) { foldersOfABuild(t, as) })
		if as == os.Getenv("KILD_TEST_BUILD_LIMITS") {
			break
		}
	}
}

func foldersOfABuild(t *testing.T, as string) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	client, _ := liveBuilder(t, ctx, as)
	reg, err := registry.Open(registry.Options{Dir: t.TempDir(), Config: config.NewResolver(nil, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close(context.Background()) })
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)

	var mu sync.Mutex
	have := map[string][]byte{}
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		b, ok := have[r.URL.Path]
		switch {
		case r.Header.Get("Authorization") != "Bearer the-token":
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodPut:
			have[r.URL.Path] = body
		case ok:
			w.Header().Set(folders.KeyHeader, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			_, _ = w.Write(b)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(gw.Close)

	n := 0
	key := "" // the service's own, and then the job says "disabled" too, as to a build machine
	try := func(ns, dockerfile string) (string, error) {
		t.Helper()
		n++
		st, err := client.Build(ctx, connect.NewRequest(&builderv1.BuildRequest{BuildId: fmt.Sprint("f", n), CacheOwner: "shop/prod/web",
			Source: &builderv1.Source{DockerfileInline: dockerfile}, ImageRef: strings.TrimPrefix(srv.URL, "http://") + "/kild/web:a",
			Cache: &buildcachev1.CacheDescriptors{MountNamespace: ns, Disabled: key != "", OwnKey: key},
			Folders: &builderv1.FolderCaches{Url: gw.URL + "/", Token: "the-token", Tools: []string{"go", "hex"}, Owner: "web",
				MaxBytes: 1 << 20, MaxFiles: 100, RestoreMs: 60_000, SaveMs: 60_000, RefreshMs: 60_000}}))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = st.Close() }()
		var said strings.Builder
		for st.Receive() {
			if s := st.Msg().GetLog().GetText(); s != "" {
				said.WriteString(s + "\n")
			}
		}
		t.Log(said.String())
		return said.String(), st.Err()
	}
	build := func(ns, dockerfile string) string {
		t.Helper()
		said, err := try(ns, dockerfile)
		if err != nil {
			t.Error(err)
		}
		return said
	}
	// Two folders, one of them below the other's parent and owned by somebody else.
	step := func(what string) string {
		return "FROM docker.io/library/busybox:1.37\nRUN --mount=type=cache,target=/root/go/pkg/mod --mount=type=cache,id=hex,target=/home/app/.hex/packages,uid=1000,gid=1000 " + what + "\n"
	}
	fill := step(`cd /root/go/pkg/mod; echo "saw [$(cat cache/download/a 2>/dev/null)] first"; mkdir -p cache/download cache/vcs && echo of-go > cache/download/a && echo token > cache/vcs/config && echo of-hex > /home/app/.hex/packages/p && chown 1000:1000 /home/app/.hex/packages/p`)
	if s := build("ws/p/web/main", fill); !strings.Contains(s, "saw [] first") || strings.Count(s, "nothing kept yet") != 2 || strings.Count(s, ": kept, ") != 2 {
		t.Error("the first build did not keep its folders")
	}
	// Another branch, on a BuildKit that has never seen it.
	look := step(`cd /root/go/pkg/mod; echo "go [$(cat cache/download/a)] hex [$(cat /home/app/.hex/packages/p) $(stat -c %u /home/app/.hex/packages/p)] login [$(ls cache/vcs 2>/dev/null)]"`)
	if s := build("ws/p/web/next", look); !strings.Contains(s, "go [of-go] hex [of-hex 1000] login []") || strings.Contains(s, ": kept, ") {
		t.Error("another branch did not get the folders")
	}
	if s := build("ws/p/web/next", look+"# again\n"); strings.Count(s, "already on this machine") != 2 {
		t.Error("folders that are there are filled again")
	}
	// A clear (D481): the folder of before is on this machine, and the build does not see
	// it. The next one finds what this one left.
	mu.Lock()
	clear(have) // the gateway's part is TestNoOldArchiveAfterAClear
	mu.Unlock()
	key = "k1"
	if s := build("ws/p/web/main", fill); !strings.Contains(s, "saw [] first") || strings.Count(s, ": kept, ") != 2 {
		t.Error("the first build after a clear")
	}
	if s := build("ws/p/web/main", look+"# after a clear\n"); !strings.Contains(s, "go [of-go] hex [of-hex 1000]") || strings.Count(s, "already on this machine") != 2 {
		t.Error("the second build after a clear does not find its own")
	}
	key = ""
	was := maps.Clone(have)
	// What root packed, in a folder of node, and in one that is open to everybody: the
	// user of the build can change it.
	for _, opts := range []string{",uid=1000,gid=1000", ",mode=0777"} {
		shared := func(user, what string) string {
			return "FROM docker.io/library/busybox:1.37\nUSER " + user + "\nRUN --mount=type=cache,id=go-" + opts[1:4] + ",target=/home/node/go/pkg/mod" + opts + " cd /home/node/go/pkg/mod && " + what + "\n"
		}
		mu.Lock()
		clear(have)
		mu.Unlock()
		build("ws/p/web/rooted", shared("0:0", `mkdir -p cache/download/tmp && echo of-root > cache/download/a && chmod 600 cache/download/a`))
		change := `cd cache/download && echo "has [$(cat a)]" && echo more >> a && mkdir -p tmp/x && echo "changed it"`
		if s := build("ws/p/web/node", shared("1000:1000", change)); !strings.Contains(s, "has [of-root]") || !strings.Contains(s, "changed it") {
			t.Errorf("%s: node cannot use what root packed", opts)
		}
		// A folder that has another user's files in it, however they came there, fails one
		// build and no more: nobody prunes by hand.
		build("ws/p/web/node", shared("0:0", `chown -R 0:0 cache && chmod -R go-rwx cache`))
		if s, err := try("ws/p/web/node", shared("1000:1000", change+" # a")); err == nil || !strings.Contains(s, "belonged to another user") {
			t.Errorf("%s: the folder is not repaired: %v", opts, err)
		}
		if s := build("ws/p/web/node", shared("1000:1000", change+" # b")); !strings.Contains(s, "changed it") {
			t.Errorf("%s: it still cannot be used", opts)
		}
	}
	// A damaged archive, and a gateway that is gone: the build goes on.
	mu.Lock()
	for k := range was {
		have[k] = []byte("no archive")
	}
	mu.Unlock()
	if s := build("ws/p/web/third", step("echo third > /home/app/.hex/packages/q")); strings.Count(s, "not filled: the archive is damaged") != 2 {
		t.Error("a damaged archive")
	}
	gw.Close()
	if s := build("ws/p/web/fourth", step("echo fourth")); strings.Count(s, "not filled") != 2 || strings.Contains(s, "the-token") {
		t.Error("a gateway that is gone")
	}
}
