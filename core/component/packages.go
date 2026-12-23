package component

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lu2000luk/kild/core/config"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	"github.com/lu2000luk/kild/sdk/go/require"
)

// Drop-in package loading (D99): .kpkg files in the drop-in folder are
// verified (SHA256SUMS, minisign signature, trust policy), unpacked into a
// content-addressed folder, registered (process mode, or native through the
// kild-shim host) and probed once (GetInfo: the id, kind and contract
// versions must match the manifest) before they count as loaded. The folder is
// read at start and on a rescan (API, CLI, UI); polling it is opt-in
// (component.packages.watch): a package runs code, so it loads when an admin
// says so, and a half-copied file only ever fails its checksum.

var (
	setPkgDir = config.NewString("component.packages.dir", "",
		config.Desc("Drop-in folder", "Where .kpkg component packages are picked up from. Empty: drop-in in the component state directory (<data>/components/drop-in)."))
	setPkgUnsigned = config.NewBool("component.packages.allow_unsigned", false, config.IsDangerous(),
		config.Desc("Allow unsigned packages", "Load drop-in packages that are not signed by an official or trusted key. They run code nobody vouched for; their tier shows as community."))
	setPkgKeys = config.NewString("component.packages.trusted_keys", "",
		config.Desc("Trusted publisher keys", "minisign public keys (RW…), separated by commas or new lines. Packages whose SHA256SUMS one of them signed load as verified."))
	setPkgMaxBytes = config.NewInt("component.packages.max_bytes", 1<<30, config.UnitOf("bytes"), config.Range(1<<20, 64<<30), config.IsAdvanced(),
		config.Desc("Largest package", "A package that unpacks to more than this is refused."))
	setPkgMaxFiles = config.NewInt("component.packages.max_files", 2000, config.Range(1, 1_000_000), config.IsAdvanced(),
		config.Desc("Most files in a package", "A package holding more files than this is refused."))
	setPkgWatch = config.NewDuration("component.packages.watch", 0, config.UnitOf("ms"), config.Range(0, 3_600_000), config.NeedsRestart(),
		config.Desc("Watch the drop-in folder", "How often the folder is checked for new or changed packages. 0: only at start and when you rescan (Components → Packages)."))
	setPkgProbe = config.NewDuration("component.packages.probe_timeout", 20*time.Second, config.UnitOf("ms"), config.Range(1000, 600_000), config.IsAdvanced(),
		config.Desc("Package check timeout", "How long a newly loaded package may take to start and answer GetInfo before it is refused."))
	setShimBinary = config.NewString("component.shim.binary", "",
		config.Desc("Native shim host", "Path of kild-shim, the process that loads native-library components (.so/.dll/.dylib) so a crash in one never reaches kild. Empty: kild-shim next to the kild binary, then PATH."))
)

// OfficialKeys are the minisign keys Kild's own releases sign packages with
// (tier official). Empty until a release key exists.
var OfficialKeys = ""

// PackageState is where a dropped-in package stands.
type PackageState string

const (
	PackageLoaded   PackageState = "loaded"   // registered; instances may be created
	PackageRejected PackageState = "rejected" // refused; Error says why and how to fix it
	PackageMissing  PackageState = "missing"  // the file is gone but instances still run it
)

// PackageRef is where a registered component came from (nil for built-ins).
type PackageRef struct {
	File      string `json:"file" doc:"File name in the drop-in folder."`
	SHA256    string `json:"sha256"`
	Signer    string `json:"signer,omitempty" doc:"Whose key signed it; empty: unsigned (or a key nobody trusts, loaded because unsigned packages are allowed)."`
	KeyID     string `json:"keyId,omitempty" doc:"minisign key id of the signature."`
	Publisher string `json:"publisher,omitempty"`
	Version   string `json:"version"`
	Index     string `json:"index,omitempty" doc:"The component index it was installed from (D362); empty: added by hand."`
}

// PackageStatus is one file of the drop-in folder.
type PackageStatus struct {
	PackageRef
	State       PackageState      `json:"state"`
	Error       string            `json:"error,omitempty" doc:"Why it was refused and how to fix it."`
	ID          string            `json:"id,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Stability   string            `json:"stability,omitempty"`
	Description string            `json:"description,omitempty"`
	Mode        Mode              `json:"mode,omitempty"`
	Platform    string            `json:"platform" doc:"This host's os/arch."`
	Platforms   []string          `json:"platforms,omitempty" doc:"Builds the package carries."`
	Contracts   map[string]string `json:"contracts,omitempty"`
	Permissions []Permission      `json:"permissions,omitempty" nullable:"false" doc:"What it says it does outside its own folder. Declared by the publisher. With mode wasm Kild holds it to this list, otherwise it is not enforced."`
	Sandbox     *WasmSandbox      `json:"sandbox,omitempty" doc:"Mode wasm: what holds it."`
	Tier        Tier              `json:"tier,omitempty"`
	Size        int64             `json:"size"`
	Instances   int               `json:"instances" doc:"Instances of this component."`
	CheckedAt   time.Time         `json:"checkedAt"`
}

type packageSet struct {
	scan    sync.Mutex // one scan at a time
	uploads sync.Once  // clears what an earlier run left half-uploaded
	mu      sync.Mutex
	byFile  map[string]*PackageStatus
	watched bool
}

// PackagesDir is the drop-in folder.
func (h *Host) PackagesDir() string {
	if d := setPkgDir.Get(h.cfg, config.Instance); d != "" {
		return d
	}
	return filepath.Join(h.stateBase(), "drop-in")
}

func (h *Host) stateBase() string {
	if h.opts.StateDir != "" {
		return h.opts.StateDir
	}
	if b := setStateDir.Get(h.cfg, config.Instance); b != "" {
		return b
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	return filepath.Join(cache, "kild", "components")
}

// LoadPackages reads the drop-in folder. Call it after RegisterBuiltins and
// before Start, so stored instances of package components find their
// definition; it also starts the opt-in watcher.
func (h *Host) LoadPackages(ctx context.Context) []PackageStatus {
	out := h.RescanPackages(ctx)
	if d := setPkgWatch.Get(h.cfg, config.Instance); d > 0 {
		h.pkgs.mu.Lock()
		start := !h.pkgs.watched
		h.pkgs.watched = true
		h.pkgs.mu.Unlock()
		if start {
			go h.watchPackages(d)
		}
	}
	return out
}

func (h *Host) watchPackages(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-t.C:
			h.RescanPackages(h.ctx)
		}
	}
}

// PackagePolicy reports whether unsigned packages are allowed and how many publisher keys are trusted.
func (h *Host) PackagePolicy() (allowUnsigned bool, trustedKeys int) {
	keys, _ := ParseMinisignKeys(setPkgKeys.Get(h.cfg, config.Instance))
	return setPkgUnsigned.Get(h.cfg, config.Instance), len(keys)
}

// Packages lists the drop-in folder's packages as last scanned, by file name.
func (h *Host) Packages() []PackageStatus {
	h.pkgs.mu.Lock()
	out := make([]PackageStatus, 0, len(h.pkgs.byFile))
	for _, st := range h.pkgs.byFile {
		out = append(out, *st)
	}
	h.pkgs.mu.Unlock()
	counts := h.instanceCounts()
	for i := range out {
		out[i].Instances = counts[out[i].ID]
		out[i].Sandbox = h.sandbox(out[i].Mode, out[i].Permissions)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].File < out[j].File })
	return out
}

// Package returns one package's status by file name.
func (h *Host) Package(file string) (PackageStatus, error) {
	for _, p := range h.Packages() {
		if p.File == file {
			return p, nil
		}
	}
	return PackageStatus{}, fmt.Errorf("package %q: %w", file, ErrNotFound)
}

func (h *Host) instanceCounts() map[string]int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := map[string]int{}
	for _, in := range h.instances {
		out[in.record().Component]++
	}
	return out
}

// RescanPackages reads the drop-in folder again: new and changed files are
// verified and loaded, removed ones unregistered (or marked missing while
// instances still run them). Unchanged loaded files are left alone.
func (h *Host) RescanPackages(ctx context.Context) []PackageStatus {
	h.pkgs.scan.Lock()
	defer h.pkgs.scan.Unlock()
	dir := h.PackagesDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		h.log.Error("drop-in folder unusable: packages are not loaded", "dir", dir, "err", err)
		return h.Packages()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		h.log.Error("read the drop-in folder", "dir", dir, "err", err)
		return h.Packages()
	}
	h.cleanTmp()
	seen := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), PackageExt) {
			continue
		}
		name := e.Name()
		seen[name] = true
		sum, size, err := fileSHA256(filepath.Join(dir, name))
		if err != nil {
			h.setPackage(&PackageStatus{PackageRef: PackageRef{File: name}, State: PackageRejected, Platform: Platform(), CheckedAt: time.Now(),
				Error: fmt.Sprintf("could not read %s: %v. Check its permissions: kild needs to read it", name, err)})
			continue
		}
		if prev := h.getPackage(name); prev != nil && prev.SHA256 == sum && prev.State == PackageLoaded {
			continue
		}
		st := h.loadPackage(ctx, filepath.Join(dir, name), sum, size)
		h.setPackage(st)
		if st.State == PackageLoaded {
			h.log.Info("component package loaded", "file", name, "component", st.ID, "version", st.Version, "tier", st.Tier)
			h.kickDegraded(ctx, st.ID)
		} else {
			h.log.Warn("component package refused", "file", name, "err", st.Error)
		}
	}
	counts := h.instanceCounts()
	h.pkgs.mu.Lock()
	var drop []string
	for name, st := range h.pkgs.byFile {
		if seen[name] {
			continue
		}
		if st.State != PackageRejected && counts[st.ID] > 0 {
			st.State = PackageMissing
			st.Error = fmt.Sprintf("%s was removed from %s, but %d instance(s) of %s still use it; they keep running this version. Put the file back, or delete those instances.",
				name, dir, counts[st.ID], st.ID)
			continue
		}
		delete(h.pkgs.byFile, name)
		if st.State != PackageRejected {
			drop = append(drop, st.ID)
		}
	}
	h.pkgs.mu.Unlock()
	for _, id := range drop {
		if d, err := h.definition(id); err == nil && d.Package != nil {
			h.unregister(id)
		}
	}
	return h.Packages()
}

func (h *Host) getPackage(file string) *PackageStatus {
	h.pkgs.mu.Lock()
	defer h.pkgs.mu.Unlock()
	return h.pkgs.byFile[file]
}

func (h *Host) setPackage(st *PackageStatus) {
	h.pkgs.mu.Lock()
	defer h.pkgs.mu.Unlock()
	if h.pkgs.byFile == nil {
		h.pkgs.byFile = map[string]*PackageStatus{}
	}
	h.pkgs.byFile[st.File] = st
}

// loadPackage verifies, unpacks, registers and probes one file.
func (h *Host) loadPackage(ctx context.Context, path, sum string, size int64) *PackageStatus {
	name := filepath.Base(path)
	st := &PackageStatus{PackageRef: PackageRef{File: name, SHA256: sum}, Size: size, Platform: Platform(), CheckedAt: time.Now()}
	reject := func(format string, a ...any) *PackageStatus {
		st.State, st.Error = PackageRejected, name+" was not loaded: "+fmt.Sprintf(format, a...)
		return st
	}
	f, err := os.Open(path)
	if err != nil {
		return reject("%v", err)
	}
	defer func() { _ = f.Close() }()
	root := filepath.Join(h.stateBase(), "packages")
	read := sha256.New()
	v, err := unpackPackage(io.TeeReader(f, read), root, h.packageLimits())
	if err != nil {
		return reject("%v", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(v.dir)
		}
	}()
	if hex.EncodeToString(read.Sum(nil)) != sum {
		return reject("the file changed while it was being read. Rescan once it is copied completely")
	}
	m := v.manifest
	st.Permissions = m.Permissions
	st.ID, st.Kind, st.Version, st.Publisher, st.Stability, st.Description, st.Mode, st.Contracts =
		m.ID, m.Kind, m.Version, m.Publisher, m.Stability, m.Description, m.Run.Mode, m.Contracts
	for p := range m.Run.Binaries {
		st.Platforms = append(st.Platforms, p)
	}
	sort.Strings(st.Platforms)

	// Trust: official key, then trusted keys; unsigned only when allowed (Grafana's
	// allow_loading_unsigned_plugins, Terraform's official/partner/community).
	if v.sig != nil {
		official, _ := ParseMinisignKeys(OfficialKeys)
		trusted, err := ParseMinisignKeys(setPkgKeys.Get(h.cfg, config.Instance))
		if err != nil {
			return reject("component.packages.trusted_keys: %v. Fix the setting in Settings", err)
		}
		k, _, err := VerifyMinisign(official, v.sums, v.sig)
		pin, pk, ok := h.pinned(ctx, st, v)
		if err == nil {
			st.Signer, st.KeyID, st.Index = "official", k.KeyID(), pin.Index
		} else if ok { // installed from an index: these bytes, by that publisher (D362)
			st.Signer, st.KeyID, st.Index, err = "index", pk.KeyID(), pin.Index, nil
			st.Publisher = orDefault(pin.Publisher, st.Publisher)
		} else if errors.Is(err, errUnknownSigner) {
			k, _, err = VerifyMinisign(trusted, v.sums, v.sig)
			if err == nil {
				st.Signer, st.KeyID = "trusted", k.KeyID()
			} else if errors.Is(err, errUnknownSigner) {
				st.KeyID = k.KeyID()
			}
		}
		switch {
		case err == nil, errors.Is(err, errUnknownSigner):
		default:
			return reject("its signature is invalid (%v): the package was changed after it was signed, or the signature is damaged. Get a fresh copy from the publisher", err)
		}
	}
	if v.sig == nil {
		if pin, _, ok := h.pinned(ctx, st, v); ok {
			st.Index = pin.Index
		}
	}
	if st.Signer == "" && !setPkgUnsigned.Get(h.cfg, config.Instance) {
		if st.KeyID != "" {
			return reject("it is signed by key %s, which this Kild does not trust. If you trust the publisher, add their public key (RW…) to component.packages.trusted_keys in Settings (or KILD_COMPONENT_PACKAGES_TRUSTED_KEYS) and rescan", st.KeyID)
		}
		return reject("it is not signed. Sign it (kild components pack --sums <folder>, then minisign -Sm <folder>/SHA256SUMS, then pack again) and add your public key to component.packages.trusted_keys, " +
			"or turn on component.packages.allow_unsigned in Settings (or KILD_COMPONENT_PACKAGES_ALLOW_UNSIGNED=true; dangerous: they run unreviewed code), then rescan")
	}

	// Identity: never replace a built-in, never two files for one id.
	if d, err := h.definition(m.ID); err == nil && d.Package == nil {
		return reject("%s is built into Kild; a package cannot replace it. Give the package another id", m.ID)
	}
	for _, o := range h.Packages() {
		if o.File != name && o.ID == m.ID && o.State != PackageRejected {
			return reject("%s is already provided by %s (version %s). If this is its new version, remove this file, then choose \"Replace with a new version…\" in the menu of %s in Settings › Components, "+
				"or rename this file to %s and add it with `kild components packages add %s --replace`", m.ID, o.File, o.Version, o.File, o.File, o.File)
		}
	}

	final := filepath.Join(root, safeName(m.ID), safeName(m.Version)+"-"+sum[:12])
	if intact(final, v.sums) {
		_ = os.RemoveAll(v.dir) // the same bytes were unpacked before (a rescan, a restart)
	} else if err := os.RemoveAll(final); err != nil {
		return reject("%s was changed since it was unpacked and cannot be replaced (%v). Stop its instances, delete that folder and rescan", final, err)
	} else if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return reject("%v", err)
	} else if err := os.Rename(v.dir, final); err != nil {
		return reject("unpack into %s: %v", final, err)
	}
	keep = true
	file, _ := m.binary()
	bin := filepath.Join(final, filepath.FromSlash(file))
	if err := os.Chmod(bin, 0o755); err != nil {
		return reject("%v", err)
	}
	ref := st.PackageRef
	def := Definition{ID: m.ID, Mode: m.Run.Mode, Binary: bin, Args: m.Run.Args, Package: &ref, Permissions: m.Permissions}
	if m.Run.Mode == ModeNative {
		shim, err := h.shimBinary()
		if err != nil {
			return reject("%v", err)
		}
		def.Binary, def.Args = shim, append([]string{"--library", bin}, m.Run.Args...)
	}
	if m.Run.Python != "" {
		py := require.Python(m.Run.Python)
		found := h.Detect(ctx, []require.Requirement{py}, true)[0]
		if !found.Met {
			return reject("%s. %s, then rescan", found.Problem, strings.TrimSuffix(py.Fix(), "."))
		}
		// -I: only what the package brings, not the user's PYTHONPATH and site packages.
		def.Binary, def.Args, def.Requirements = found.Path, append([]string{"-I", bin}, m.Run.Args...), []require.Requirement{py}
	}

	prev, hadPrev := h.definitionOK(m.ID)
	h.unregister(m.ID) // drops a probe of an older version
	h.Register(def)
	kept := final + infoExt
	if m.Run.Mode == ModeWasm {
		if info := readInfo(kept); info != nil {
			if h.opts.Wasm != nil { // else Describe says what is wrong
				if _, err := h.opts.Wasm.Find(ctx); err == nil {
					h.storeInfo(def, info)
				}
			}
		}
	}
	restore := func() {
		h.unregister(m.ID)
		if hadPrev {
			h.Register(prev)
		}
	}
	probe := setPkgProbe.Get(h.cfg, config.Instance)
	if m.Run.Mode == ModeWasm {
		probe += setWasmStartTimeout.Get(h.cfg, config.Instance) // it is compiled first, which has its own limit
	}
	pctx, cancel := context.WithTimeout(ctx, probe)
	defer cancel()
	info, err := h.Describe(pctx, m.ID)
	if err != nil {
		restore()
		if m.Run.Mode == ModeWasm { // f-wasm says what is wrong and what to do
			return reject("it did not start: %v", err)
		}
		return reject("it did not start: %v. %s", err, startHint(m.Run.Mode))
	}
	if info.ID != m.ID {
		restore()
		return reject("the manifest says id %s but the component reports %s. Write the same id in both, then pack it again", m.ID, info.ID)
	}
	if info.Kind != m.Kind {
		restore()
		return reject("the manifest says kind %s but the component reports %s; fix the manifest", m.Kind, info.Kind)
	}
	if _, err := negotiate(h.cachedInfo(m.ID)); err != nil {
		restore()
		return reject("%v", err)
	}
	if m.Run.Mode == ModeWasm {
		if err := writeInfo(kept, h.cachedInfo(m.ID)); err != nil {
			h.log.Warn("the check of a component package could not be kept: it runs again at the next start", "file", name, "err", err)
		}
	}
	st.State, st.Tier = PackageLoaded, info.Tier
	if st.Stability == "" {
		st.Stability = info.Stability
	}
	return st
}

// infoExt is the answer of a component in WebAssembly to GetInfo, beside its unpacked package. Asking it means compiling
// it, which takes seconds for each, and the server waits for its packages before it listens. The folder's name has the
// package's digest, and the first line of the file the contracts it was asked with.
const infoExt = ".info"

func infoHead() string { return fmt.Sprintf("kild-info-v1 %v\n", Supported) } // fmt prints maps in order

// readInfo is nil when there is none that can be used: the component is asked again.
func readInfo(file string) *componentv1.GetInfoResponse {
	b, err := os.ReadFile(file) //nolint:gosec // beside the package it is about
	if err != nil {
		return nil
	}
	body, ok := bytes.CutPrefix(b, []byte(infoHead()))
	info := &componentv1.GetInfoResponse{}
	if !ok || proto.Unmarshal(body, info) != nil {
		return nil
	}
	return info
}

func writeInfo(file string, info *componentv1.GetInfoResponse) error {
	b, err := proto.Marshal(info)
	if err != nil {
		return err
	}
	b = append([]byte(infoHead()), b...)
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, b) { //nolint:gosec // as above
		return nil
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

func startHint(m Mode) string {
	if m == ModeNative {
		return "Check that the library is built for " + Platform() + " with the C ABI in sdk/native/kild_component.h (kild_abi_version must return 1) and that the libraries it links are installed"
	}
	return "Check that the binary is built for " + Platform() + " with a Kild SDK (it must print the kild| handshake line) and that the libraries it links are installed"
}

// shimBinary finds kild-shim: the setting, next to this executable, then PATH.
func (h *Host) shimBinary() (string, error) {
	name := "kild-shim"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if p := setShimBinary.Get(h.cfg, config.Instance); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("component.shim.binary is %s, which does not exist (%v). Fix the path, or clear it to use kild-shim next to kild", p, err)
		}
		return p, nil
	}
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p, nil
	}
	return "", errors.New("it is a native library and needs the shim host kild-shim, which is not next to kild nor on PATH. " +
		"Install kild-shim beside kild (it ships in the same release archive; from source: go build -o <kild's folder> ./cmd/kild-shim), " +
		"or point component.shim.binary at it in Settings (or KILD_COMPONENT_SHIM_BINARY=/path/to/kild-shim), then rescan")
}

func (h *Host) definitionOK(id string) (Definition, bool) {
	d, err := h.definition(id)
	return d, err == nil
}

// unregister forgets a component and stops its probe. Instances keep running
// the definition they started with.
func (h *Host) unregister(id string) {
	h.mu.Lock()
	delete(h.defs, id)
	delete(h.infos, id)
	pr := h.probes[id]
	delete(h.probes, id)
	h.mu.Unlock()
	if pr != nil {
		pr.close()
	}
}

// kickDegraded retries enabled instances of id that gave up (their component was missing).
func (h *Host) kickDegraded(ctx context.Context, id string) {
	h.mu.RLock()
	var ins []*instance
	for _, in := range h.instances {
		if in.record().Component == id {
			ins = append(ins, in)
		}
	}
	h.mu.RUnlock()
	for _, in := range ins {
		if s := in.snapshot(); s.Enabled && (s.State == StateDegraded || s.State == StateBackoff) {
			_ = in.send(ctx, command{op: opStart})
		}
	}
}

// cleanTmp removes unpack folders a crash or power loss left half-written.
func (h *Host) cleanTmp() {
	h.pkgs.uploads.Do(func() { // only before the first scan: later one may be arriving
		left, _ := filepath.Glob(filepath.Join(h.PackagesDir(), ".upload-*"))
		for _, f := range left {
			_ = os.Remove(f)
		}
	})
	root := filepath.Join(h.stateBase(), "packages")
	ents, _ := os.ReadDir(root)
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), ".tmp-") {
			_ = os.RemoveAll(filepath.Join(root, e.Name()))
		}
	}
}

// AddPackage writes an uploaded package into the drop-in folder (atomically:
// a temp file renamed into place) and loads it. Replacing a file of the same
// name is refused unless replace is set.
func (h *Host) AddPackage(ctx context.Context, file string, r io.Reader, replace bool) (PackageStatus, error) {
	file = filepath.Base(strings.TrimSpace(file))
	if !strings.EqualFold(filepath.Ext(file), PackageExt) || file == PackageExt || strings.ContainsAny(file, `/\:`) {
		return PackageStatus{}, fmt.Errorf("%w: the file name must end in .kpkg (got %q)", ErrInvalidPackage, file)
	}
	dir := h.PackagesDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return PackageStatus{}, err
	}
	dst := filepath.Join(dir, file)
	if _, err := os.Stat(dst); err == nil && !replace {
		return PackageStatus{}, fmt.Errorf("%w: %s is already in the drop-in folder; replace it explicitly", ErrPackageExists, file)
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return PackageStatus{}, err
	}
	limit := int64(setPkgMaxBytes.Get(h.cfg, config.Instance))
	n, err := io.Copy(tmp, io.LimitReader(r, limit+1))
	if err = errors.Join(err, tmp.Close()); err == nil && n > limit {
		err = fmt.Errorf("%w: larger than %d bytes (component.packages.max_bytes)", ErrInvalidPackage, limit)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), dst)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		return PackageStatus{}, err
	}
	h.RescanPackages(ctx)
	return h.Package(file)
}

// RemovePackage deletes a package file and unregisters it. Refused while
// instances of its component exist: delete them first.
func (h *Host) RemovePackage(ctx context.Context, file string) error {
	st, err := h.Package(file)
	if err != nil {
		return err
	}
	if st.Instances > 0 && st.State != PackageRejected {
		return fmt.Errorf("%w: %d instance(s) of %s use %s; delete them first", ErrPackageInUse, st.Instances, st.ID, file)
	}
	if err := os.Remove(filepath.Join(h.PackagesDir(), st.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	h.RescanPackages(ctx)
	return nil
}

// Package errors the API maps to statuses.
var (
	ErrInvalidPackage = errors.New("invalid package")
	ErrPackageExists  = errors.New("package exists")
	ErrPackageInUse   = errors.New("package in use")
)

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}
