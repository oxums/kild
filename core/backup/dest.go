package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Destination is where backup objects live: a local directory, an
// S3-compatible bucket, or a Kild bucket (storage component). Keys are
// slash-separated paths ("<env>/<resource>/<backup id>.kbk"); a destination
// maps them onto its own namespace (a directory, a key prefix) and never lets
// one escape it.
//
// Errors: a missing object is ErrObjectNotFound (wrapped); everything else is
// a *Problem when the destination can say what/why/fix, else a plain error.
type Destination interface {
	// Put streams r into key. size is the length when known, -1 otherwise
	// (large unknown-length bodies are uploaded in parts). The object becomes
	// visible only when Put returns nil: a failed Put leaves nothing behind
	// (or a partial upload the destination aborts).
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	// Get opens key from byte offset off; length < 0 reads to the end.
	Get(ctx context.Context, key string, off, length int64) (io.ReadCloser, error)
	// Stat returns the object's size and time, or ErrObjectNotFound.
	Stat(ctx context.Context, key string) (ObjectInfo, error)
	// List returns objects under prefix, sorted by key.
	List(ctx context.Context, prefix string) ([]ObjectInfo, error)
	// Delete removes key; a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// Free reports the bytes still available, or -1 when the destination
	// cannot tell (object stores).
	Free(ctx context.Context) (int64, error)
}

// ObjectInfo describes one stored object.
type ObjectInfo struct {
	Key     string    `json:"key"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
}

// ErrObjectNotFound: the object does not exist at the destination.
var ErrObjectNotFound = errors.New("backup object not found")

// halfList refuses a list that ends early: what is not on it would look deleted.
func halfList(who string) error {
	return problemf("list_incomplete", who+" sent only a part of the list of objects", "It says that more follow and not how to ask for them, so Kild can't tell which objects exist. It deletes nothing on such an answer.",
		"Update the storage server, or look for a proxy in front of it that changes its answers. Then test the destination: kild backup destinations test <name>.", nil)
}

// Destination kinds.
const (
	KindLocal  = "local"
	KindS3     = "s3"
	KindBucket = "bucket"
)

// Problem is an error a person can act on: what happened, why, and the fix
// (an exact command or setting). Code is stable for machines.
type Problem struct {
	Code string `json:"code"`
	What string `json:"what"`
	Why  string `json:"why"`
	Fix  string `json:"fix"`
	Err  error  `json:"-"`
}

func (p *Problem) Error() string {
	return strings.TrimSpace(p.What + ". " + p.Why + " " + p.Fix)
}

func (p *Problem) Unwrap() error { return p.Err }

// Problem maps it to an HTTP problem (core/api's fail): status, code, title, detail.
func (p *Problem) Problem() (int, string, string, string) {
	status := 422
	switch p.Code {
	case "volume_in_use", "backup_not_restorable", "backup_gone":
		status = 409
	case "confirm_mismatch":
		status = 428
	case "wrong_key":
		status = 412
	default:
		if errors.Is(p.Err, store.ErrConflict) {
			status = 409
		}
	}
	return status, p.Code, p.What, strings.TrimSpace(p.Why + " Fix: " + p.Fix)
}

// problemf builds a Problem; err (may be nil) is kept for errors.Is.
func problemf(code, what, why, fix string, err error) *Problem {
	return &Problem{Code: code, What: what, Why: why, Fix: fix, Err: err}
}

// AsProblem returns err as a Problem, wrapping unknown errors with a generic
// explanation so every failure recorded on a backup has what/why/fix.
func AsProblem(err error, code, what string) *Problem {
	if err == nil {
		return nil
	}
	var p *Problem
	if errors.As(err, &p) {
		return p
	}
	return &Problem{Code: code, What: what, Why: err.Error(), Fix: "Check the backup's logs (kild backup logs <id>) for the full output, fix the cause and run the backup again.", Err: err}
}

// Opener builds a Destination from its kind and opened (unsealed) config.
// Kinds register themselves (local.go, s3.go, bucket.go).
type Opener func(ctx context.Context, env OpenEnv, config json.RawMessage) (Destination, error)

// OpenEnv is what openers may need from the server.
type OpenEnv struct {
	DataDir  string // the server's data directory
	LocalDir string // backup.local.dir: where local destinations without a path write; empty: <DataDir>/backups
	// Storage reaches a storage component instance (kind "bucket"); nil when
	// the server has no component host.
	Storage StorageConn
}

// StorageConn reaches a storage component instance (kild.storage.v1) by id.
type StorageConn func(instanceID string) (storagev1connect.StorageServiceClient, error)

var openers = map[string]Opener{}

// RegisterKind makes a destination kind available. Called from init.
func RegisterKind(kind string, o Opener) { openers[kind] = o }

// Open builds the destination of kind from its opened config.
func Open(ctx context.Context, kind string, env OpenEnv, config json.RawMessage) (Destination, error) {
	o := openers[kind]
	if o == nil {
		return nil, problemf("destination_kind", fmt.Sprintf("Unknown destination kind %q", kind),
			"This server knows "+strings.Join(Kinds(), ", ")+".", "Pick one of those kinds.", nil)
	}
	return o(ctx, env, config)
}

// Kinds lists the registered destination kinds.
func Kinds() []string {
	out := make([]string, 0, len(openers))
	for _, k := range []string{KindLocal, KindS3, KindBucket} {
		if openers[k] != nil {
			out = append(out, k)
		}
	}
	return out
}

// SecretFields names, per kind, the config fields sealed at rest and shown
// only as set/unset.
var SecretFields = map[string][]string{KindS3: {"secretAccessKey", "sessionToken"}}

// cleanKey refuses keys that could leave a destination's namespace.
func cleanKey(key string) (string, error) {
	k := strings.TrimLeft(key, "/")
	if k == "" || strings.Contains(k, "\\") || strings.ContainsRune(k, 0) {
		return "", fmt.Errorf("%w: bad object key %q", errBadKey, key)
	}
	for _, part := range strings.Split(k, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%w: bad object key %q", errBadKey, key)
		}
	}
	return k, nil
}

var errBadKey = errors.New("invalid backup object key")
