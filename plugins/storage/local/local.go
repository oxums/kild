// Package local is s/local: buckets as directories on this node
// (docs/24-p2-storage.md, "Storage components").
//
// Layout under the root:
//
//	<root>/<bucket>/bucket.json                   name, created, labels
//	<root>/<bucket>/objects/<hh>/<hash>.json      sidecar: real key, size, ETag, headers, user metadata, data file
//	<root>/<bucket>/objects/<hh>/<hash>-<r>.data  the content
//	<root>/<bucket>/uploads/<upload id>/          upload.json, <part>.json sidecars and part data
//	<root>/<bucket>/tmp/                          writes in progress
//
// <hash> is the SHA-256 of the key, so any key ("..", "//", 1024 bytes, keys
// that prefix others) maps to a fixed-length name inside the bucket. Every
// write goes to tmp/, is fsynced and renamed into place; the sidecar's rename
// is the commit, so a crash leaves either the old object or the new one, never
// half of one. Data files nothing points at (a crash between the two renames)
// are removed when the bucket's index is next loaded.
//
// Listing reads an in-memory index sorted by key, built from the sidecars the
// first time a bucket is used (in parallel) and kept current by every write.
// Research: MinIO's xl-storage (temp dir + atomic rename of xl.meta after
// minio/minio#17416), Garage's split of object metadata from data blocks, and
// the ListObjectsV2 rules in the AWS S3 API reference and ceph/s3-tests.
package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

const ID = "s/local"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	Root              string  `json:"root"`
	MinFreeGiB        float64 `json:"minFreeGiB"`
	MaxObjectGiB      float64 `json:"maxObjectGiB"`
	MinPartKiB        float64 `json:"minPartKiB"`
	ListMaxKeys       int     `json:"listMaxKeys"`
	UsageCacheSeconds float64 `json:"usageCacheSeconds"`
	ReadChunkKiB      int     `json:"readChunkKiB"`
	Fsync             bool    `json:"fsync"`
	IndexWorkers      int     `json:"indexWorkers"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Local buckets",
  "properties": {
    "root": {"type": "string", "default": "", "title": "Bucket directory",
      "description": "Where buckets are stored on this node. Empty: the component's state directory (buckets/ under it).",
      "x-ui": {"group": "Storage", "order": 1, "placeholder": "/var/lib/kild/buckets"}},
    "minFreeGiB": {"type": "number", "default": 1, "minimum": 0, "maximum": 1048576, "title": "Free space floor",
      "description": "Writes are refused when the disk would have less free space than this, so a full bucket never fills the disk Kild runs on.",
      "x-ui": {"group": "Storage", "order": 2, "unit": "GiB"}},
    "maxObjectGiB": {"type": "number", "default": 0, "minimum": 0, "maximum": 1048576, "title": "Largest object",
      "description": "Objects larger than this are refused. 0: no limit of its own (S3 allows 5 TiB).",
      "x-ui": {"group": "Limits", "order": 3, "unit": "GiB"}},
    "minPartKiB": {"type": "number", "default": 5120, "minimum": 0, "maximum": 5242880, "title": "Smallest multipart part",
      "description": "Every part of a multipart upload but the last must be at least this big. S3 uses 5 MiB (5120 KiB); lower it only for tests.",
      "x-ui": {"group": "Limits", "order": 4, "unit": "KiB", "advanced": true}},
    "listMaxKeys": {"type": "integer", "default": 1000, "minimum": 1, "maximum": 1000, "title": "Largest listing page",
      "description": "Most keys one ListObjects page returns (S3: 1000).",
      "x-ui": {"group": "Limits", "order": 5, "advanced": true}},
    "usageCacheSeconds": {"type": "number", "default": 30, "minimum": 0, "maximum": 86400, "title": "Usage cache",
      "description": "Bucket usage is reused for this long unless the bucket changes. Object counts come from the index; unfinished uploads are measured on disk.",
      "x-ui": {"group": "Performance", "order": 6, "unit": "s", "advanced": true}},
    "readChunkKiB": {"type": "integer", "default": 1024, "minimum": 4, "maximum": 16384, "title": "Read chunk",
      "description": "Size of each data message when an object is read.",
      "x-ui": {"group": "Performance", "order": 7, "unit": "KiB", "advanced": true}},
    "fsync": {"type": "boolean", "default": true, "title": "Flush writes to disk",
      "description": "fsync every object before it becomes visible, so a power cut never loses an acknowledged write. Turn off only for throwaway stores.",
      "x-ui": {"group": "Performance", "order": 8, "advanced": true}},
    "indexWorkers": {"type": "integer", "default": 16, "minimum": 1, "maximum": 256, "title": "Index load workers",
      "description": "Parallel readers used when a bucket's index is loaded from its sidecar files after a start.",
      "x-ui": {"group": "Performance", "order": 9, "advanced": true}}
  }
}`)

// Options let other packages register the same driver under another id (s/fake).
type Options struct {
	ID          string
	DisplayName string
	Description string
}

// New is s/local's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return NewWith(Options{ID: ID, DisplayName: "Local buckets",
		Description: "S3 buckets stored as files on this node's disk. Fast and simple; data lives on one machine, so back it up."})(env)
}

// NewWith builds the Factory for o.
func NewWith(o Options) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		d := &driver{env: env, buckets: map[string]*bucket{}}
		return &sdk.Plugin{
			Info: sdk.Info{
				ID: o.ID, Kind: "storage", Version: "0.1.0", DisplayName: o.DisplayName, Icon: "archive",
				Description: o.Description, DocsURL: "docs/24-p2-storage.md#storage-components",
				Contracts:      map[string][]string{"storage": {"1.0"}},
				InstanceSchema: instanceSchema, ConfigVersion: 1, LiveReload: true, Provides: []string{"local"},
			},
			Configure: d.configure,
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(storagev1connect.NewStorageServiceHandler(d, opts...))
			},
			Health: d.health,
		}, nil
	}
}

type driver struct {
	storagev1connect.UnimplementedStorageServiceHandler
	env *sdk.Env

	mu      sync.Mutex // guards root, cfg and buckets
	root    string
	cfg     Config
	buckets map[string]*bucket // loaded buckets
}

// withDefaults fills fields the config leaves out from the schema defaults.
func withDefaults(raw json.RawMessage) (Config, error) {
	s, err := schema.Compile(instanceSchema)
	if err != nil {
		return Config{}, err
	}
	m := s.Defaults()
	if len(raw) > 0 && string(raw) != "null" {
		var over map[string]any
		if err := json.Unmarshal(raw, &over); err != nil {
			return Config{}, fmt.Errorf("config is not a JSON object: %w", err)
		}
		for k, v := range over {
			m[k] = v
		}
	}
	b, _ := json.Marshal(m)
	return sdk.Decode[Config](b)
}

func (d *driver) configure(_ context.Context, raw json.RawMessage) error {
	c, err := withDefaults(raw)
	if err != nil {
		return err
	}
	root := c.Root
	if root == "" {
		if d.env.StateDir == "" {
			return errors.New("no bucket directory: the host gave this component no state directory. Fix: set root in the instance config to an absolute path")
		}
		root = filepath.Join(d.env.StateDir, "buckets")
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("bucket directory %q must be an absolute path, e.g. /var/lib/kild/buckets", root)
	}
	if err := writable(root); err != nil {
		return fmt.Errorf("the bucket directory %s is not writable: %w. Fix: leave root empty to use the component's state directory, "+
			"or point root at a directory this process can write (for the kild server under systemd: sudo systemctl edit kild, add ReadWritePaths=%s)", root, err, root)
	}
	d.mu.Lock()
	if d.root != root {
		d.buckets = map[string]*bucket{}
	}
	d.root, d.cfg = root, c
	d.mu.Unlock()
	go d.sweepRoot(root)
	d.env.Logger.Info("configured", "root", root)
	return nil
}

func (d *driver) health(context.Context) error {
	d.mu.Lock()
	root := d.root
	d.mu.Unlock()
	if root == "" {
		return nil
	}
	if _, err := os.Stat(root); err != nil {
		return fmt.Errorf("bucket directory %s is gone: %w. Recreate it or fix root in the instance config", root, err)
	}
	return nil
}

// state is the configured root and config.
func (d *driver) state() (string, Config, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.root == "" {
		return "", Config{}, connect.NewError(connect.CodeUnavailable, errors.New("s/local is not configured yet: wait for the instance to start, or check its config"))
	}
	return d.root, d.cfg, nil
}

// sweepRoot removes what a crash left at the root: half-made and half-deleted buckets.
func (d *driver) sweepRoot(root string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".creating-") || strings.HasPrefix(e.Name(), ".deleting-") {
			if err := os.RemoveAll(filepath.Join(root, e.Name())); err != nil {
				d.env.Logger.Warn("leftover bucket directory not removed", "dir", e.Name(), "err", err)
			}
		}
	}
}

// writable creates dir and proves a file can be written in it.
func writable(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

func gib(f float64) uint64 { return uint64(f * (1 << 30)) }

func nowMs() int64 { return time.Now().UnixMilli() }
