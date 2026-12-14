package dr

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/secrets"
	"github.com/lu2000luk/kild/core/store/sqlite"
)

// Archive parts (Header.Includes) and their directories inside the tar.
const (
	PartDB         = "db"
	PartConfig     = "config"
	PartComponents = "components"
	PartVolumes    = "volumes"
	sumsFile       = "SHA256SUMS"
	configEntry    = "config/instance.yaml"
)

// VolumeSource adds volume backups to an export (core/backup implements it).
// Files are written under volumes/ through w.
type VolumeSource interface {
	ExportVolumes(ctx context.Context, w FileWriter) (int64, error)
}

// ExportOptions configures Export.
type ExportOptions struct {
	Store *sqlite.Store
	Keys  Keys // Master is required: it wraps the data key. Passphrase adds a second recipient.
	// DataDir holds instance.yaml and components/; empty leaves them out.
	DataDir string
	// ConfigFile overrides <DataDir>/instance.yaml.
	ConfigFile            string
	IncludeConfigSecrets  bool // keep secret settings in instance.yaml (they are left out otherwise)
	IncludeComponentState bool // all of components/ (default: only the router's certificates)
	IncludeVolumes        bool
	Volumes               VolumeSource // required by IncludeVolumes
	KildVersion           string
	// TempDir holds the plaintext staging copy while the archive is written
	// (default <DataDir>/tmp, else the system temp dir). Removed afterwards.
	TempDir    string
	ScryptLogN int // passphrase work factor (default 18)
	Progress   func(Progress)
	Now        func() time.Time
}

// Progress reports export or import work as it happens.
type Progress struct {
	Phase  string `json:"phase"` // "db", "config", "components", "volumes", "encrypt", "extract", step names on import
	Detail string `json:"detail,omitempty"`
	Done   int64  `json:"done,omitempty"`
	Total  int64  `json:"total,omitempty"`
}

// Summary describes a finished export.
type Summary struct {
	Header *Header `json:"header"`
	Bytes  int64   `json:"bytes"`  // archive size
	SHA256 string  `json:"sha256"` // of the whole archive
}

// FileName is the conventional archive name.
func FileName(instance string, at time.Time) string {
	slug := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, instance)
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "kild"
	}
	return "kild-export-" + slug + "-" + at.UTC().Format("20060102-150405") + Ext
}

func (o *ExportOptions) progress(p Progress) {
	if o.Progress != nil {
		o.Progress(p)
	}
}

// entry is one file of the archive: from the staging dir or straight from the data dir.
type entry struct {
	name string // slash path inside the tar
	src  string // file on disk
	size int64
}

// Export writes an encrypted archive of the instance to w. It first stages
// the database dump (and volume backups) in a private temp dir, so the
// cleartext header can carry the schema version and sizes, then streams the
// encrypted tar. The archive never contains the master key.
func Export(ctx context.Context, w io.Writer, o ExportOptions) (*Summary, error) {
	if o.Store == nil {
		return nil, errors.New("dr: ExportOptions.Store is required")
	}
	if len(o.Keys.Master) != secrets.KeySize {
		return nil, &Error{Code: "no_master_key", What: "Cannot export without the master key",
			Why: "The export is encrypted for the instance master key, and none was loaded.",
			Fix: "Run the export where the server's data directory (keys/master.key) is readable, or set KILD_MASTER_KEY."}
	}
	if o.IncludeVolumes && o.Volumes == nil {
		return nil, &Error{Code: "volumes_unavailable", What: "Volumes cannot be included in this export",
			Why: "Volume backups come from the backup service, which this kild build or this server does not run.",
			Fix: "Export without --include-volumes and back volumes up separately (Settings › Backups), or upgrade kild."}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ScryptLogN == 0 {
		o.ScryptLogN = 18
	}
	tmpRoot := o.TempDir
	if tmpRoot == "" && o.DataDir != "" {
		tmpRoot = filepath.Join(o.DataDir, "tmp")
	}
	if tmpRoot != "" {
		if err := os.MkdirAll(tmpRoot, 0o700); err != nil {
			return nil, err
		}
	}
	stage, err := os.MkdirTemp(tmpRoot, "kildx-export-")
	if err != nil {
		return nil, fmt.Errorf("dr: staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }() // plaintext copy: always removed

	in, err := o.Store.GetInstance(ctx)
	if err != nil {
		return nil, err
	}
	h := &Header{KildVersion: o.KildVersion, Created: o.Now().UTC().Truncate(time.Second), InstanceID: in.ID, InstanceName: in.Name,
		Engine: o.Store.Engine(), Includes: []string{PartDB}}

	// 1. Database: one consistent snapshot (dbfile reads inside one read transaction).
	o.progress(Progress{Phase: PartDB, Detail: "dumping the system database"})
	stats, err := dumpDB(ctx, o.Store, dirFS(filepath.Join(stage, PartDB)), o.KildVersion)
	if err != nil {
		return nil, fmt.Errorf("dump the system database: %w", err)
	}
	h.SchemaVersion, h.Sizes.Tables, h.Sizes.Rows = stats.SchemaVersion, stats.Tables, stats.Rows
	var entries []entry
	add := func(dir, prefix string) (int64, error) {
		var total int64
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			fi, err := d.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			entries = append(entries, entry{name: path.Join(prefix, filepath.ToSlash(rel)), src: p, size: fi.Size()})
			total += fi.Size()
			return nil
		})
		return total, err
	}
	if h.Sizes.DB, err = add(filepath.Join(stage, PartDB), PartDB); err != nil {
		return nil, err
	}

	// 2. Config: instance.yaml, secret settings left out unless asked.
	cfgPath := o.ConfigFile
	if cfgPath == "" && o.DataDir != "" {
		cfgPath = filepath.Join(o.DataDir, "instance.yaml")
	}
	if cfgPath != "" {
		raw, err := os.ReadFile(cfgPath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, err
		default:
			o.progress(Progress{Phase: PartConfig, Detail: cfgPath})
			if !o.IncludeConfigSecrets {
				if raw, h.Redacted, err = redactConfig(raw); err != nil {
					return nil, &Error{Code: "bad_config", What: "instance.yaml could not be read", Why: err.Error(),
						Fix: "Fix the YAML in " + cfgPath + " (the server reads the same file at start), then export again."}
				}
			}
			p := filepath.Join(stage, filepath.FromSlash(configEntry))
			if err := writeFile(p, raw); err != nil {
				return nil, err
			}
			entries = append(entries, entry{name: configEntry, src: p, size: int64(len(raw))})
			h.Sizes.Config = int64(len(raw))
			h.Includes = append(h.Includes, PartConfig)
		}
	}

	// 3. Component state that is not in the database: the router's certificates
	// (re-issuing them on a new host hits ACME rate limits), or all of it when asked.
	if o.DataDir != "" {
		n, err := addComponents(filepath.Join(o.DataDir, "components"), o.IncludeComponentState, &entries)
		if err != nil {
			return nil, err
		}
		if n > 0 {
			h.Sizes.Components = n
			h.Includes = append(h.Includes, PartComponents)
			o.progress(Progress{Phase: PartComponents, Done: n, Total: n})
		}
	}

	// 4. Volumes, through the backup service.
	if o.IncludeVolumes {
		o.progress(Progress{Phase: PartVolumes, Detail: "backing up volumes"})
		if _, err := o.Volumes.ExportVolumes(ctx, dirFS(filepath.Join(stage, PartVolumes))); err != nil {
			return nil, fmt.Errorf("back up volumes: %w", err)
		}
		if h.Sizes.Volumes, err = add(filepath.Join(stage, PartVolumes), PartVolumes); err != nil {
			return nil, err
		}
		h.Includes = append(h.Includes, PartVolumes)
	}
	h.Sizes.Total = h.Sizes.DB + h.Sizes.Config + h.Sizes.Components + h.Sizes.Volumes

	// 5. Encrypt: header, then the tar as a chunked AEAD stream.
	hw := &hashWriter{w: w, h: sha256.New()}
	pw, err := newArchiveWriter(hw, h, o.Keys, o.ScryptLogN)
	if err != nil {
		return nil, err
	}
	tw := tar.NewWriter(pw)
	var sums strings.Builder
	var done int64
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sum, err := addTarFile(tw, e, h.Created)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&sums, "%s  %s\n", sum, e.name)
		done += e.size
		o.progress(Progress{Phase: "encrypt", Detail: e.name, Done: done, Total: h.Sizes.Total})
	}
	s := sums.String()
	if err := tw.WriteHeader(&tar.Header{Name: sumsFile, Mode: 0o600, Size: int64(len(s)), ModTime: h.Created, Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := io.WriteString(tw, s); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := pw.Close(); err != nil {
		return nil, err
	}
	return &Summary{Header: h, Bytes: hw.n, SHA256: hex.EncodeToString(hw.h.Sum(nil))}, nil
}

// addComponents lists component state to include: <id>/caddy/** (certificates)
// by default, everything when all is set. Caches, build state, logs and
// telemetry data are never needed to restore and can be large.
func addComponents(dir string, all bool, entries *[]entry) (int64, error) {
	var total int64
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == dir {
			return filepath.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		parts := strings.Split(rel, "/")
		if !all && (len(parts) < 3 || parts[1] != "caddy") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		*entries = append(*entries, entry{name: PartComponents + "/" + rel, src: p, size: fi.Size()})
		total += fi.Size()
		return nil
	})
	return total, err
}

func addTarFile(tw *tar.Writer, e entry, mod time.Time) (string, error) {
	f, err := os.Open(e.src)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }() // read-only
	if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: e.size, ModTime: mod, Typeflag: tar.TypeReg}); err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tw, h), io.LimitReader(f, e.size))
	if err == nil && n != e.size {
		err = &Error{Code: "file_changed", What: "A file changed while it was exported", Why: e.src + " shrank during the export.",
			Fix: "Run the export again; if it keeps happening, stop the component that writes it first."}
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

type hashWriter struct {
	w io.Writer
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	n int64
}

func (w *hashWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	_, _ = w.h.Write(p[:n]) // hash.Hash.Write never fails
	w.n += int64(n)
	return n, err
}

// dirFS is a dbfile.FileWriter and FileReader rooted at a directory.
type dirFS string

func (d dirFS) path(name string) (string, error) {
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("dr: bad file name %q", name)
	}
	return filepath.Join(string(d), filepath.FromSlash(name)), nil
}

func (d dirFS) Create(name string) (io.WriteCloser, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
}

func (d dirFS) Open(name string) (io.ReadCloser, error) {
	p, err := d.path(name)
	if err != nil {
		return nil, err
	}
	return os.Open(p)
}

func writeFile(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o600)
}
