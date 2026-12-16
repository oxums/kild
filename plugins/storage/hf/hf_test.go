package hf

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/test/conformance"
)

// fakeHub serves the tree and resolve endpoints for acme/tiny (a model) and
// datasets/acme/rows, with a private model behind a token.
func fakeHub(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var downloads atomic.Int32
	files := map[string]string{"config.json": `{"a":1}`, "model.safetensors": strings.Repeat("w", 3000), "pytorch_model.bin": "old"}
	mux := http.NewServeMux()
	tree := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") != "true" {
			http.Error(w, "want recursive", 400)
			return
		}
		var out []map[string]any
		for p, body := range files {
			e := map[string]any{"type": "file", "oid": "blob-" + p, "size": len(body), "path": p}
			if strings.HasSuffix(p, ".safetensors") {
				e["lfs"] = map[string]any{"oid": "sha256-weights", "size": len(body)}
			}
			out = append(out, e)
		}
		out = append(out, map[string]any{"type": "directory", "oid": "d", "size": 0, "path": "sub"})
		_ = json.NewEncoder(w).Encode(out)
	}
	mux.HandleFunc("GET /api/models/acme/tiny/tree/main", tree)
	mux.HandleFunc("GET /api/datasets/acme/rows/tree/main", tree)
	mux.HandleFunc("GET /api/models/acme/private/tree/main", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"Access to model acme/private is restricted."}`, http.StatusUnauthorized)
	})
	resolve := func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		body, ok := files[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}
	mux.HandleFunc("GET /acme/tiny/resolve/main/{file}", resolve)
	mux.HandleFunc("GET /datasets/acme/rows/resolve/main/{file}", resolve)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &downloads
}

func TestConformance(t *testing.T) {
	// With no repositories s/hf is s/local: the whole storage suite applies.
	results, err := conformance.Run(context.Background(), conformance.Options{
		Kind: "storage", Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New},
		Config: json.RawMessage(`{"minPartKiB":5,"minFreeGiB":0}`)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}

func TestMirror(t *testing.T) {
	hub, downloads := fakeHub(t)
	p, err := New(&sdk.Env{Logger: sdk.NewLogger(io.Discard, "error"), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	mux := http.NewServeMux()
	p.Mount(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	cfg, _ := json.Marshal(map[string]any{"minFreeGiB": 0, "hfEndpoint": hub.URL, "hfRepos": []string{"acme/tiny", "datasets/acme/rows"},
		"hfExclude": []string{"*.bin"}, "hfSyncIntervalMinutes": 0})
	if err := p.Configure(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	c := storageClient(srv)
	if _, err := c.CreateBucket(context.Background(), connect.NewRequest(&storagev1.CreateBucketRequest{Spec: &storagev1.BucketSpec{Bucket: "kild-models"}})); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"acme/tiny/config.json": true, "acme/tiny/model.safetensors": true, "datasets/acme/rows/config.json": true, "datasets/acme/rows/model.safetensors": true}
	var keys []string
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		res, err := c.ListObjects(context.Background(), connect.NewRequest(&storagev1.ListObjectsRequest{Bucket: "kild-models"}))
		if err != nil {
			t.Fatal(err)
		}
		keys = keys[:0]
		for _, o := range res.Msg.Objects {
			keys = append(keys, o.Key)
		}
		if len(keys) == len(want) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, k := range keys {
		if !want[k] {
			t.Errorf("unexpected key %s (excluded *.bin must stay out)", k)
		}
	}
	if len(keys) != len(want) {
		t.Fatalf("mirrored %v, want %v", keys, want)
	}
	head, err := c.HeadObject(context.Background(), connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: "kild-models", Key: "acme/tiny/model.safetensors"}))
	if err != nil || head.Msg.Object.Size != 3000 || head.Msg.Object.Metadata["hf-oid"] != "sha256-weights" {
		t.Fatalf("weights: %v %v", head, err)
	}
	// A second sync downloads nothing: every object id matches.
	before := downloads.Load()
	synced := func() string {
		res, err := http.Get(srv.URL + "/hf/status")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var st []RepoStatus
		_ = json.NewDecoder(res.Body).Decode(&st)
		if len(st) == 0 {
			return ""
		}
		return st[len(st)-1].SyncedAt.String()
	}
	was := synced()
	if res, err := http.Post(srv.URL+"/hf/sync", "", nil); err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatalf("sync now: %v %v", res, err)
	}
	for deadline := time.Now().Add(10 * time.Second); synced() == was && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if downloads.Load() != before {
		t.Fatalf("an unchanged repository was downloaded again (%d → %d)", before, downloads.Load())
	}
}

func TestGatedRepoSaysHowToFix(t *testing.T) {
	hub, _ := fakeHub(t)
	_, err := listTree(context.Background(), Config{Endpoint: hub.URL, Revision: "main", RequestTimeoutSeconds: 5}, "acme/private")
	if connect.CodeOf(err) != connect.CodeUnauthenticated || !strings.Contains(err.Error(), "huggingface.co/settings/tokens") {
		t.Fatalf("err %v", err)
	}
}

func TestWanted(t *testing.T) {
	cases := []struct {
		path      string
		inc, exc  []string
		wantMatch bool
	}{
		{"model.safetensors", []string{"*.safetensors"}, nil, true},
		{"onnx/model.onnx", []string{"onnx/*"}, nil, true},
		{"onnx/model.onnx", []string{"*.safetensors"}, nil, false},
		{"original/consolidated.pth", nil, []string{"original/*"}, false},
		{"tokenizer.json", []string{"tokenizer*"}, []string{"*.bin"}, true},
	}
	for _, c := range cases {
		if got := Wanted(c.path, c.inc, c.exc); got != c.wantMatch {
			t.Errorf("%s inc %v exc %v: %v", c.path, c.inc, c.exc, got)
		}
	}
}

func storageClient(srv *httptest.Server) storagev1connect.StorageServiceClient {
	return storagev1connect.NewStorageServiceClient(srv.Client(), srv.URL)
}
