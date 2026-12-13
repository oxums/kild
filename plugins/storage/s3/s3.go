// Package s3 is s/s3: Kild buckets on any S3-compatible store (AWS S3, MinIO,
// Garage, RustFS, SeaweedFS, Ceph RGW…), through minio-go
// (docs/24-p2-storage.md, "Storage components").
//
// Two bucket modes:
//
//   - bucketPrefix (default): each Kild bucket is a provider bucket named
//     <bucketPrefix><gateway name minus "kild-">. Needs a key that may create
//     buckets. Keys are stored as they are, so tools that talk to the provider
//     directly see the same objects. Kild's bucket record (labels, created) is
//     the object ".kild-bucket.json" in each bucket; that one key is reserved.
//   - sharedBucket: one existing bucket holds every Kild bucket as the prefix
//     "<gateway name>/". One bucket-scoped key is enough. Records live under
//     ".kild/buckets/" in the shared bucket. Keys are limited to 1024 bytes
//     minus the prefix (992 bytes), the provider's key limit.
//
// Data streams straight through: PutObject and UploadPart hand the incoming
// chunk stream to minio-go as the request body when the size is known; only
// uploads of unknown size (or over 5 GiB with a Content-MD5 to verify) are
// spooled to a temp file first, so a digest mismatch is caught before
// anything is overwritten. GetObject streams the provider's body out in chunks.
package s3

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
	sdk "github.com/lu2000luk/kild/sdk/go"
	"github.com/lu2000luk/kild/sdk/go/schema"
)

const ID = "s/s3"

func init() { sdk.Register(ID, New) }

// Config is what the driver runs with; s/r2 builds one from its own config.
type Config struct {
	Endpoint              string  `json:"endpoint"`
	Region                string  `json:"region"`
	AccessKeyID           string  `json:"accessKeyId"`
	SecretAccessKey       string  `json:"secretAccessKey"`
	PathStyle             string  `json:"pathStyle"` // auto, on, off
	BucketPrefix          string  `json:"bucketPrefix"`
	SharedBucket          string  `json:"sharedBucket"`
	TLSSkipVerify         bool    `json:"tlsSkipVerify"`
	TestBucket            string  `json:"testBucket"`
	ConnectTimeoutSeconds float64 `json:"connectTimeoutSeconds"`
	RequestTimeoutSeconds float64 `json:"requestTimeoutSeconds"`
	PartSizeMiB           float64 `json:"partSizeMiB"`
	UsageCacheSeconds     float64 `json:"usageCacheSeconds"`
	BucketCacheSeconds    float64 `json:"bucketCacheSeconds"`
	ReadChunkKiB          int     `json:"readChunkKiB"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "S3-compatible buckets",
  "properties": {
    "endpoint": {"type": "string", "default": "", "title": "Endpoint",
      "description": "The S3 API URL: https://s3.eu-central-1.amazonaws.com, https://minio.example.com:9000, http://127.0.0.1:3900 (Garage). http:// turns TLS off.",
      "x-ui": {"group": "Connection", "order": 1, "placeholder": "https://s3.eu-central-1.amazonaws.com", "widget": "url"}},
    "region": {"type": "string", "default": "us-east-1", "title": "Region",
      "description": "The region requests are signed for. AWS: the bucket's region. MinIO and most others: us-east-1. Garage: garage (or what its config says).",
      "x-ui": {"group": "Connection", "order": 2}},
    "accessKeyId": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Access key ID",
      "x-ui": {"group": "Connection", "order": 3}},
    "secretAccessKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Secret access key",
      "x-ui": {"group": "Connection", "order": 4, "widget": "password"}},
    "pathStyle": {"type": "string", "enum": ["auto", "on", "off"], "default": "auto", "title": "Path-style URLs",
      "description": "auto: virtual-host style for AWS, path style elsewhere. on: always host/bucket/key (MinIO, Garage, Ceph). off: always bucket.host/key.",
      "x-ui": {"group": "Connection", "order": 5, "widget": "radio"}},
    "bucketPrefix": {"type": "string", "default": "kild-", "title": "Bucket name prefix", "maxLength": 32, "pattern": "^[a-z0-9][a-z0-9.-]*$",
      "description": "Each Kild bucket becomes a provider bucket named this prefix plus its id (26 characters). Ignored when a shared bucket is set.",
      "x-ui": {"group": "Buckets", "order": 6}},
    "sharedBucket": {"type": "string", "default": "", "title": "Shared bucket",
      "description": "Set to keep every Kild bucket as a folder in this one existing bucket, so a key scoped to a single bucket is enough. Object keys are then limited to 992 bytes.",
      "x-ui": {"group": "Buckets", "order": 7, "placeholder": "my-kild-data"}},
    "testBucket": {"type": "string", "default": "", "title": "Test bucket",
      "description": "Test connection writes, reads and deletes one small object here. Empty: the shared bucket, or a temporary bucket made and removed with the prefix.",
      "x-ui": {"group": "Buckets", "order": 8}},
    "tlsSkipVerify": {"type": "boolean", "default": false, "title": "Skip TLS verification",
      "description": "Accept any certificate. Only for test setups with self-signed certificates: anyone on the network path can read and change your data.",
      "x-ui": {"group": "Advanced", "order": 9, "advanced": true}},
    "connectTimeoutSeconds": {"type": "number", "default": 10, "minimum": 1, "maximum": 300, "title": "Connect timeout",
      "x-ui": {"group": "Advanced", "order": 10, "unit": "s", "advanced": true}},
    "requestTimeoutSeconds": {"type": "number", "default": 60, "minimum": 1, "maximum": 3600, "title": "Request timeout",
      "description": "Longest a metadata call (list, head, delete, complete) may take, and how long to wait for a response to start. Data transfers are not cut off.",
      "x-ui": {"group": "Advanced", "order": 11, "unit": "s", "advanced": true}},
    "partSizeMiB": {"type": "number", "default": 16, "minimum": 5, "maximum": 5120, "title": "Part size",
      "description": "Part size used when one upload has to be sent in parts (objects over 5 GiB). One part is held in memory per upload.",
      "x-ui": {"group": "Advanced", "order": 12, "unit": "MiB", "advanced": true}},
    "usageCacheSeconds": {"type": "number", "default": 300, "minimum": 0, "maximum": 86400, "title": "Usage cache",
      "description": "Measuring a bucket lists every object; results are reused for this long.",
      "x-ui": {"group": "Advanced", "order": 13, "unit": "s", "advanced": true}},
    "bucketCacheSeconds": {"type": "number", "default": 60, "minimum": 0, "maximum": 86400, "title": "Bucket record cache",
      "description": "Kild's bucket records (labels, created) are reused for this long before being read again.",
      "x-ui": {"group": "Advanced", "order": 14, "unit": "s", "advanced": true}},
    "readChunkKiB": {"type": "integer", "default": 1024, "minimum": 4, "maximum": 16384, "title": "Read chunk",
      "description": "Size of each data message when an object is read.",
      "x-ui": {"group": "Advanced", "order": 15, "unit": "KiB", "advanced": true}}
  }
}`)

// Options let s/r2 reuse the driver with its own id, schema and limits.
type Options struct {
	ID, DisplayName, Description, DocsURL, Icon string
	Schema                                      []byte
	// Decode turns the instance config (schema defaults applied) into a Config.
	Decode func(raw json.RawMessage) (Config, error)
	// CopyMaxBytes refuses larger CopyObject sources with a clear message (S3 and R2: 5 GiB).
	CopyMaxBytes uint64
	// MaxObjectBytes is reported in the capabilities.
	MaxObjectBytes uint64
	// Notes are warnings Validate adds to every bucket spec.
	Notes []string
	// Provider names the store in messages: "S3", "R2".
	Provider string
	// MissingEndpoint replaces the empty-endpoint error (s/r2 derives the endpoint from the account ID).
	MissingEndpoint string
}

// New is s/s3's Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	return NewWith(Options{ID: ID, DisplayName: "S3-compatible buckets", Icon: "cloud", Provider: "the S3 endpoint",
		Description: "Buckets on AWS S3 or any S3-compatible store (MinIO, Garage, Ceph, SeaweedFS…), one provider bucket per Kild bucket or all in one shared bucket.",
		DocsURL:     "docs/24-p2-storage.md#storage-components", Schema: instanceSchema,
		Decode: func(raw json.RawMessage) (Config, error) { return sdk.Decode[Config](raw) }, CopyMaxBytes: 5 << 30, MaxObjectBytes: 5 << 40})(env)
}

// NewWith builds the Factory for o.
func NewWith(o Options) sdk.Factory {
	return func(env *sdk.Env) (*sdk.Plugin, error) {
		d := &driver{env: env, opts: o, markers: map[string]cachedMarker{}, usage: map[string]*storagev1.BucketUsageResponse{}}
		return &sdk.Plugin{
			Info: sdk.Info{
				ID: o.ID, Kind: "storage", Version: "0.1.0", DisplayName: o.DisplayName, Icon: o.Icon,
				Description: o.Description, DocsURL: o.DocsURL, Contracts: map[string][]string{"storage": {"1.0"}},
				InstanceSchema: o.Schema, ConfigVersion: 1, LiveReload: true, Provides: []string{"s3"},
			},
			Configure: d.configure,
			Validate:  d.validateConfig,
			Test:      d.test,
			Mount: func(mux *http.ServeMux, opts ...connect.HandlerOption) {
				mux.Handle(storagev1connect.NewStorageServiceHandler(d, opts...))
			},
		}, nil
	}
}

// conn is a configured client; replaced whole on every Configure.
type conn struct {
	cfg    Config
	core   *minio.Core
	secure bool
}

type cachedMarker struct {
	m  *marker
	at time.Time
}

type driver struct {
	storagev1connect.UnimplementedStorageServiceHandler
	env  *sdk.Env
	opts Options

	mu      sync.Mutex
	c       *conn
	markers map[string]cachedMarker // gateway name → record
	usage   map[string]*storagev1.BucketUsageResponse
}

// decode applies the schema defaults, then the Options' decoder.
func (d *driver) decode(raw json.RawMessage) (Config, error) {
	s, err := schema.Compile(d.opts.Schema)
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
	return d.opts.Decode(b)
}

// parseEndpoint splits an endpoint into minio-go's host[:port] and TLS flag.
func parseEndpoint(ep string) (host string, secure bool, err error) {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return "", false, errors.New("endpoint is empty: set it to the S3 API URL, e.g. https://s3.eu-central-1.amazonaws.com or http://127.0.0.1:9000 for a local MinIO")
	}
	if !strings.Contains(ep, "://") {
		ep = "https://" + ep
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return "", false, fmt.Errorf("endpoint %q is not a URL: use https://host[:port]", ep)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false, fmt.Errorf("endpoint %q: the scheme must be http or https", ep)
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		return "", false, fmt.Errorf("endpoint %q has a path (/%s): S3 endpoints are a host only. If %s is a bucket, set it as the shared bucket instead", ep, p, p)
	}
	return u.Host, u.Scheme == "https", nil
}

func (d *driver) connect(c Config) (*conn, error) {
	if strings.TrimSpace(c.Endpoint) == "" && d.opts.MissingEndpoint != "" {
		return nil, errors.New(d.opts.MissingEndpoint)
	}
	host, secure, err := parseEndpoint(c.Endpoint)
	if err != nil {
		return nil, err
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return nil, errors.New("access key ID and secret access key are required: create a key in your provider's console (AWS: IAM → Users → Security credentials; MinIO: Access Keys) and paste both")
	}
	tr, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, err
	}
	tr.DialContext = (&net.Dialer{Timeout: secs(c.ConnectTimeoutSeconds), KeepAlive: 30 * time.Second}).DialContext
	tr.ResponseHeaderTimeout = secs(c.RequestTimeoutSeconds)
	if c.TLSSkipVerify {
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		tr.TLSClientConfig.InsecureSkipVerify = true //nolint:gosec // opt-in, labelled dangerous in the schema
	}
	lookup := map[string]minio.BucketLookupType{"on": minio.BucketLookupPath, "off": minio.BucketLookupDNS}[c.PathStyle] // auto: zero value
	core, err := minio.NewCore(host, &minio.Options{Creds: credentials.NewStaticV4(c.AccessKeyID, c.SecretAccessKey, ""),
		Secure: secure, Region: c.Region, BucketLookup: lookup, Transport: tr})
	if err != nil {
		return nil, fmt.Errorf("endpoint %s: %w", c.Endpoint, err)
	}
	return &conn{cfg: c, core: core, secure: secure}, nil
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

func (d *driver) configure(_ context.Context, raw json.RawMessage) error {
	c, err := d.decode(raw)
	if err != nil {
		return err
	}
	cn, err := d.connect(c)
	if err != nil {
		return err
	}
	if c.TLSSkipVerify {
		d.env.Logger.Warn("TLS verification is off: anyone on the network path can read and change bucket data", "endpoint", c.Endpoint)
	}
	d.mu.Lock()
	d.c = cn
	d.markers = map[string]cachedMarker{}
	d.usage = map[string]*storagev1.BucketUsageResponse{}
	d.mu.Unlock()
	mode := "bucketPrefix " + c.BucketPrefix
	if c.SharedBucket != "" {
		mode = "sharedBucket " + c.SharedBucket
	}
	d.env.Logger.Info("configured", "endpoint", c.Endpoint, "region", c.Region, "mode", mode)
	return nil
}

func (d *driver) validateConfig(_ context.Context, raw json.RawMessage, binding bool) *componentv1.Diagnostics {
	diag := &componentv1.Diagnostics{}
	if binding {
		return diag
	}
	c, err := d.decode(raw)
	if err != nil {
		diag.Errors = append(diag.Errors, &componentv1.FieldError{Code: "decode", Message: err.Error()})
		return diag
	}
	if c.Endpoint != "" {
		if _, _, err := parseEndpoint(c.Endpoint); err != nil {
			diag.Errors = append(diag.Errors, &componentv1.FieldError{Path: "/endpoint", Code: "format", Message: err.Error()})
		}
	}
	if c.TLSSkipVerify {
		diag.Warnings = append(diag.Warnings, &componentv1.FieldError{Path: "/tlsSkipVerify", Code: "insecure",
			Message: "certificates are not checked: use this only against a test endpoint"})
	}
	if strings.HasPrefix(strings.TrimSpace(c.Endpoint), "http://") {
		diag.Warnings = append(diag.Warnings, &componentv1.FieldError{Path: "/endpoint", Code: "insecure",
			Message: "plain http: keys are signed, but data travels unencrypted. Use https outside a private network"})
	}
	return diag
}

func (d *driver) conn() (*conn, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.c == nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s is not configured yet: set the endpoint and keys in the instance config, then Test connection", d.opts.ID))
	}
	return d.c, nil
}

// spoolFile makes a temp file for uploads that must be buffered.
func (d *driver) spoolFile() (*os.File, error) {
	dir := os.TempDir()
	if d.env.StateDir != "" {
		dir = filepath.Join(d.env.StateDir, "spool")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
	}
	return os.CreateTemp(dir, "upload-*")
}
