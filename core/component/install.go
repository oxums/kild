package component

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// What the component index (core/component/index, D362) needs from the host:
// look at a package without loading it, put exactly those bytes in place, try
// the new version on the running instances, and go back.

// PackagePin is a package file that was installed on purpose: exactly these
// bytes, signed with this key. It is trusted for its own component only, so a
// publisher of the index cannot sign for anything else.
type PackagePin struct {
	SHA256 string
	Key    string // the publisher's minisign public key; empty: unsigned, which still needs component.packages.allow_unsigned
	Index  string // the index it came from
	// Publisher is its name in the index; the package's own word for it is not checked by anybody.
	Publisher string
}

// pinned is the pin of st's component that these bytes and this signature meet.
func (h *Host) pinned(ctx context.Context, st *PackageStatus, v *verified) (PackagePin, MinisignKey, bool) {
	if h.opts.Pins == nil {
		return PackagePin{}, MinisignKey{}, false
	}
	for _, p := range h.opts.Pins(ctx, st.ID) {
		if p.SHA256 != st.SHA256 {
			continue
		}
		if p.Key == "" {
			return p, MinisignKey{}, v.sig == nil
		}
		k, err := ParseMinisignKey(p.Key)
		if err != nil || v.sig == nil {
			continue
		}
		if k, _, err = VerifyMinisign([]MinisignKey{k}, v.sums, v.sig); err == nil {
			return p, k, true
		}
	}
	return PackagePin{}, MinisignKey{}, false
}

// CheckedPackage is a package that was read and verified but not loaded.
type CheckedPackage struct {
	Manifest PackageManifest
	SHA256   string
	Signed   bool
	sums     []byte
	sig      []byte
}

// SignedBy checks the package's signature against keys and returns the one that made it.
func (c *CheckedPackage) SignedBy(keys []MinisignKey) (MinisignKey, error) {
	if !c.Signed {
		return MinisignKey{}, errors.New("it is not signed")
	}
	k, _, err := VerifyMinisign(keys, c.sums, c.sig)
	return k, err
}

// CheckPackage reads the package at path as loading it would (checksums,
// manifest, contracts, a build for this host) and leaves nothing behind.
// It runs no code of the package, and unpacks beside it: a scan clears the folder packages run from.
func (h *Host) CheckPackage(path string) (*CheckedPackage, error) {
	return CheckPackageFile(path, filepath.Dir(path), h.packageLimits(), true)
}

// CheckPackageFile is CheckPackage without a host. forHost false: also accept a package this machine could not run.
func CheckPackageFile(path, tmp string, lim PackageLimits, forHost bool) (*CheckedPackage, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sum := sha256.New()
	v, err := unpack(io.TeeReader(f, sum), tmp, lim, forHost)
	if err != nil {
		return nil, err
	}
	_ = os.RemoveAll(v.dir)
	return &CheckedPackage{Manifest: v.manifest, SHA256: hex.EncodeToString(sum.Sum(nil)), Signed: v.sig != nil, sums: v.sums, sig: v.sig}, nil
}

// DefaultPackageLimits are the limits of a server nobody changed, for tools that run without one.
func DefaultPackageLimits() PackageLimits {
	return (&Host{cfg: config.NewResolver(nil, nil)}).packageLimits()
}

func (h *Host) packageLimits() PackageLimits {
	return PackageLimits{MaxBytes: int64(setPkgMaxBytes.Get(h.cfg, config.Instance)), MaxFiles: setPkgMaxFiles.Get(h.cfg, config.Instance)}
}

// PackageMaxBytes is component.packages.max_bytes.
func (h *Host) PackageMaxBytes() int64 { return h.packageLimits().MaxBytes }

// StateBase is the directory the host keeps its own files in.
func (h *Host) StateBase() string { return h.stateBase() }

// PlacePackage copies the package at path into the drop-in folder as file and
// loads it. The bytes are hashed while they are copied: anything but sha256 is
// refused, so what was checked is what is installed. A file of that name is
// replaced; the caller keeps a copy of it for the way back.
func (h *Host) PlacePackage(ctx context.Context, path, sha, file string) (PackageStatus, error) {
	src, err := os.Open(path)
	if err != nil {
		return PackageStatus{}, err
	}
	defer func() { _ = src.Close() }()
	dir := h.PackagesDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return PackageStatus{}, err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return PackageStatus{}, err
	}
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, sum), src)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err == nil {
		if got := hex.EncodeToString(sum.Sum(nil)); got != sha {
			err = fmt.Errorf("%w: the file changed after it was checked (sha256 %s, expected %s)", ErrInvalidPackage, got, sha)
		}
	}
	if err == nil {
		h.pkgs.scan.Lock() // never under a scan that is reading the old file
		err = os.Rename(tmp.Name(), filepath.Join(dir, file))
		h.pkgs.scan.Unlock()
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return PackageStatus{}, err
	}
	h.RescanPackages(ctx)
	st, err := h.Package(file)
	if err == nil && st.SHA256 != sha {
		err = fmt.Errorf("%s was put in place, but the folder %s could not be read again: rescan it (Settings, Components, Drop-in packages)", file, dir)
	}
	return st, err
}

// PackageIs reports whether file in the drop-in folder holds exactly these bytes, on disk and as loaded.
func (h *Host) PackageIs(file, sha string) bool {
	st, err := h.Package(file)
	if err != nil || st.SHA256 != sha {
		return false
	}
	got, _, err := fileSHA256(filepath.Join(h.PackagesDir(), file))
	return err == nil && got == sha
}

// TakePackage deletes a package file even while instances use it: the way back from a first installation that failed.
func (h *Host) TakePackage(ctx context.Context, file string) error {
	err := os.Remove(filepath.Join(h.PackagesDir(), filepath.Base(file)))
	h.RescanPackages(ctx)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// PruneUnpacked removes the unpacked versions of a component except those of the packages in keep.
func (h *Host) PruneUnpacked(id string, keep ...string) {
	dir := filepath.Join(h.stateBase(), "packages", safeName(id))
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !slices.ContainsFunc(keep, func(sha string) bool {
			return len(sha) > 12 && strings.HasSuffix(strings.TrimSuffix(e.Name(), infoExt), "-"+sha[:12])
		}) {
			_ = os.RemoveAll(filepath.Join(dir, e.Name())) // one that still runs stays on Windows, and goes next time
		}
	}
}

// intact reports whether dir holds exactly the files of sums, unchanged. A
// package's folder is used again after a restart, and what is in it runs.
func intact(dir string, sums []byte) bool {
	want, err := parseSums(sums)
	if err != nil {
		return false
	}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		name := filepath.ToSlash(rel)
		if name == SumsFile || name == SumsSigFile {
			return nil
		}
		if got, _, err := fileSHA256(p); err != nil || !d.Type().IsRegular() || got != want[name] {
			return fs.ErrInvalid
		}
		delete(want, name)
		return nil
	})
	return err == nil && len(want) == 0
}

// InstancesOf lists the instances of a component as stored now, for RestoreConfigs.
func (h *Host) InstancesOf(id string) []Record {
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []Record
	for _, in := range h.instances {
		if r := in.record(); r.Component == id {
			out = append(out, r)
		}
	}
	return out
}

// Serving names the instances of a component that serve now.
func (h *Host) Serving(id string) []string {
	var out []string
	for _, s := range h.List() {
		if s.Component == id && s.State == StateServing {
			out = append(out, s.ID)
		}
	}
	return out
}

// RestartOnto restarts the enabled instances of a component, so they run the
// package that is loaded now, and waits until those in must serve and have
// stayed up for settle. An instance that did not work before is restarted too,
// but nothing waits for it. The error says which one failed and why.
func (h *Host) RestartOnto(ctx context.Context, id string, must []string, timeout, settle time.Duration) error {
	began := time.Now()
	for _, r := range h.InstancesOf(id) {
		if r.Enabled {
			if err := h.Restart(ctx, r.ID); err != nil {
				return fmt.Errorf("restart %s: %w", r.Name, err)
			}
		}
	}
	return h.WaitServing(ctx, must, began, timeout, settle)
}

// WaitServing waits until every instance in must was started after since and has been serving for settle.
func (h *Host) WaitServing(ctx context.Context, must []string, since time.Time, timeout, settle time.Duration) error {
	deadline := time.Now().Add(timeout + settle)
	for {
		waiting := ""
		for _, id := range must {
			s, err := h.Get(id)
			if errors.Is(err, ErrNotFound) || err == nil && !s.Enabled {
				continue // deleted or stopped by someone meanwhile
			}
			if s.State == StateServing && s.StartedAt != nil && s.StartedAt.After(since) && time.Since(*s.StartedAt) >= settle {
				continue
			}
			waiting = fmt.Sprintf("%s is %s", s.Name, s.State)
			if why := orDefault(s.Reason, s.LastError); why != "" {
				waiting += ": " + why
			}
			if s.State == StateDegraded {
				return errors.New(waiting)
			}
		}
		if waiting == "" {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s, after %s (component.index.start_timeout)", waiting, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(100*time.Millisecond, max(settle/4, 5*time.Millisecond))):
		}
	}
}

// RestoreConfigs puts back configs a newer version migrated: the older one
// cannot read them. An instance whose config version did not change keeps what
// it has. It returns how many it changed. Call it once the older package is back, then RestartOnto.
func (h *Host) RestoreConfigs(ctx context.Context, before []Record) (changed int, err error) {
	var errs []error
	for _, old := range before {
		in, err := h.instance(old.ID)
		if err != nil || in.record().ConfigVersion == old.ConfigVersion {
			continue
		}
		enabled := in.record().Enabled
		if err := in.send(ctx, command{op: opStop}); err != nil { // no start of the newer version may migrate it again
			errs = append(errs, err)
			continue
		}
		in.mu.Lock()
		in.rec.Config, in.rec.ConfigVersion, in.rec.UpdatedAt = old.Config, old.ConfigVersion, time.Now().UTC()
		in.rec.Enabled, in.snap.Enabled = enabled, enabled
		rec := in.rec
		in.mu.Unlock()
		if err := h.put(ctx, rec); err != nil {
			errs = append(errs, fmt.Errorf("save the config of %s: %w", rec.Name, err))
		}
		changed++
	}
	return changed, errors.Join(errs...)
}

// CheckContracts refuses a component of kind that needs contracts this Kild does not speak.
func CheckContracts(kind string, contracts map[string]string) error {
	if !KnownKind(kind) {
		return fmt.Errorf("this Kild does not run components of kind %q", kind)
	}
	for name, c := range contracts {
		if ours, ok := Supported[name]; ok {
			if _, err := pickVersion(c, ours); err != nil {
				return fmt.Errorf("needs %s contract %s, and this Kild speaks %s", name, c, list(ours))
			}
		}
	}
	return nil
}

// KnownKind reports whether this Kild runs components of kind.
func KnownKind(kind string) bool {
	_, ok := Supported[kind]
	return ok && kind != "component"
}

// Kinds lists them, sorted.
func Kinds() []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(Supported)), func(k string) bool { return !KnownKind(k) })
}

// reservedName: Windows opens a device instead of a file for these, with any extension.
func reservedName(elem string) bool {
	base, _, _ := strings.Cut(strings.ToLower(elem), ".")
	switch base = strings.TrimRight(base, " "); base {
	case "con", "prn", "aux", "nul", "conin$", "conout$":
		return true
	}
	port, ok := strings.CutPrefix(base, "com")
	if !ok {
		port, ok = strings.CutPrefix(base, "lpt")
	}
	return ok && strings.Contains("0123456789¹²³", port) && len([]rune(port)) == 1
}
