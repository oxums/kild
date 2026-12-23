package component

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// Drop-in packages (D99). A .kpkg is a tar (optionally gzipped) holding:
//
//	manifest.yaml        what it is and how to run it (PackageManifest)
//	SHA256SUMS           "<sha256>  <path>" for every other file, as `sha256sum` writes it
//	SHA256SUMS.minisig   optional minisign signature of SHA256SUMS
//	bin/…, lib/…         one binary (process) or library (native) per os/arch, or one .wasm for all of them
//
// The layout follows Terraform's provider releases (a SHA256SUMS file and a
// detached signature over it, per-platform binaries, a manifest naming the
// protocol versions); the signature is minisign instead of GPG because its keys
// are one line and it verifies offline.

const (
	ManifestFile  = "manifest.yaml"
	SumsFile      = "SHA256SUMS"
	SumsSigFile   = "SHA256SUMS.minisig"
	PackageExt    = ".kpkg"
	PackageFormat = 1 // manifest `format`
)

// PackageManifest is manifest.yaml.
type PackageManifest struct {
	Format      int               `yaml:"format" json:"format"`
	ID          string            `yaml:"id" json:"id"`     // "x/hello": kind prefix / name
	Kind        string            `yaml:"kind" json:"kind"` // "egress"
	Version     string            `yaml:"version" json:"version"`
	Publisher   string            `yaml:"publisher,omitempty" json:"publisher,omitempty"`
	Stability   string            `yaml:"stability,omitempty" json:"stability,omitempty"` // stable | beta | experimental
	Description string            `yaml:"description,omitempty" json:"description,omitempty"`
	Contracts   map[string]string `yaml:"contracts" json:"contracts"` // contract → constraint: {component: "1", egress: ">=1.0 <2"}
	Run         struct {
		Mode     Mode              `yaml:"mode" json:"mode"`         // process | native | wasm
		Binaries map[string]string `yaml:"binaries" json:"binaries"` // "linux/amd64" → path in the package; run.mode wasm: "wasm" and nothing else
		Args     []string          `yaml:"args,omitempty" json:"args,omitempty"`
		// Python is the lowest Python that runs it ("3.11"), for a component that ships as a zip application
		// (D366): Kild finds an interpreter on the host and starts the file with it.
		Python string `yaml:"python,omitempty" json:"python,omitempty"`
	} `yaml:"run" json:"run"`
	// Permissions is what it does outside its own folder, shown before an install (D362).
	Permissions []Permission `yaml:"permissions,omitempty" json:"permissions,omitempty"`
}

// Platform is this host's "os/arch".
func Platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// validate checks the manifest against this host. Every error says what to change.
func (m *PackageManifest) validate(forHost bool) error {
	switch {
	case m.Format != PackageFormat:
		return fmt.Errorf("manifest format %d is not supported (this Kild reads format %d): repack it with a matching `kild components pack`", m.Format, PackageFormat)
	case m.ID == "" || !strings.Contains(m.ID, "/") || strings.ContainsAny(m.ID, " \\"):
		return fmt.Errorf("manifest id %q must look like <kind prefix>/<name>, e.g. x/hello", m.ID)
	case m.Version == "":
		return errors.New("manifest has no version")
	case m.Run.Mode != ModeProcess && m.Run.Mode != ModeNative && m.Run.Mode != ModeWasm:
		return fmt.Errorf("run.mode %q must be process, native or wasm", m.Run.Mode)
	case len(m.Run.Binaries) == 0:
		return errors.New("run.binaries lists no os/arch → file")
	case m.Run.Python != "" && m.Run.Mode != ModeProcess:
		return errors.New("run.python needs run.mode process")
	case m.Run.Python != "" && !pythonVersion.MatchString(m.Run.Python):
		return fmt.Errorf("run.python is %q: write the lowest Python version it runs on, in quotes, like \"3.11\"", m.Run.Python)
	}
	if _, ok := Supported[m.Kind]; !ok || m.Kind == "component" {
		return fmt.Errorf("kind %q is not one this Kild runs (%s)", m.Kind, strings.Join(knownKinds(), ", "))
	}
	if m.Run.Mode == ModeWasm {
		if err := m.checkWasm(); err != nil {
			return err
		}
	} else if _, ok := m.Run.Binaries[WasmPlatform]; ok {
		return fmt.Errorf("run.binaries has wasm, which needs run.mode: wasm (it is %s)", m.Run.Mode)
	}
	switch m.Stability {
	case "", "stable", "beta", "experimental":
	default:
		return fmt.Errorf("stability %q must be stable, beta or experimental", m.Stability)
	}
	if _, ok := m.Contracts["component"]; !ok {
		m.Contracts["component"] = "1"
	}
	if _, ok := m.Contracts[m.Kind]; !ok {
		return fmt.Errorf("contracts must name the %s contract it speaks, e.g. %s: \"1\"", m.Kind, m.Kind)
	}
	for name, c := range m.Contracts {
		ours, ok := Supported[name]
		if !ok {
			continue // a contract this Kild does not know is the component's own business
		}
		if _, err := pickVersion(c, ours); err != nil {
			return fmt.Errorf("needs %s contract %s: %w", name, c, err)
		}
	}
	if _, ok := m.binary(); !ok && forHost {
		have := make([]string, 0, len(m.Run.Binaries))
		for p := range m.Run.Binaries {
			have = append(have, p)
		}
		sort.Strings(have)
		return fmt.Errorf("has no build for this host (%s); it has %s. Ask the publisher for a %s build", Platform(), strings.Join(have, ", "), Platform())
	}
	// Windows runs a program only by its extension, so a missing one would fail at every start instead of here.
	for plat, p := range m.Run.Binaries {
		want := map[Mode]string{ModeProcess: ".exe", ModeNative: ".dll"}[m.Run.Mode]
		if m.Run.Python == "" && strings.HasPrefix(plat, "windows/") && !strings.EqualFold(path.Ext(p), want) {
			return fmt.Errorf("run.binaries[%s] is %q: Windows builds must end in %s. Rename the file (and its entry) and pack again", plat, p, want)
		}
	}
	return nil
}

var pythonVersion = regexp.MustCompile(`^3\.\d+$`)

func knownKinds() []string {
	out := make([]string, 0, len(Supported))
	for k := range Supported {
		if k != "component" {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// pickVersion returns the highest of ours satisfying constraint: space-separated
// comparators (>=1.2, <2, =1.0); a bare "1" means any 1.x, a bare "1.2" exactly 1.2.
func pickVersion(constraint string, ours []string) (string, error) {
	fields := strings.Fields(constraint)
	if len(fields) == 0 {
		return "", errors.New("empty constraint")
	}
	type cmp struct {
		op   string
		m, n int
	}
	var cs []cmp
	for _, f := range fields {
		op := ""
		for _, o := range []string{">=", "<=", ">", "<", "="} {
			if strings.HasPrefix(f, o) {
				op, f = o, f[len(o):]
				break
			}
		}
		major, minor, hasMinor := strings.Cut(f, ".")
		m, err1 := strconv.Atoi(major)
		n, err2 := 0, error(nil)
		if hasMinor {
			n, err2 = strconv.Atoi(minor)
		}
		if err1 != nil || err2 != nil {
			return "", fmt.Errorf("%q is not a version like 1 or 1.2", f)
		}
		if op == "" && !hasMinor {
			cs = append(cs, cmp{">=", m, 0}, cmp{"<", m + 1, 0})
			continue
		}
		if op == "" {
			op = "="
		}
		cs = append(cs, cmp{op, m, n})
	}
	best := ""
	for _, v := range ours {
		vm, vn := parseVersion(v)
		ok := true
		for _, c := range cs {
			d := vm - c.m
			if d == 0 {
				d = vn - c.n
			}
			switch c.op {
			case ">=":
				ok = ok && d >= 0
			case ">":
				ok = ok && d > 0
			case "<=":
				ok = ok && d <= 0
			case "<":
				ok = ok && d < 0
			case "=":
				ok = ok && d == 0
			}
		}
		if ok && (best == "" || less(best, v)) {
			best = v
		}
	}
	if best == "" {
		return "", fmt.Errorf("this Kild speaks %s; install a version of the package built for it, or update Kild", list(ours))
	}
	return best, nil
}

// PackageLimits bound what unpacking may write.
type PackageLimits struct {
	MaxBytes int64 // total unpacked size
	MaxFiles int
}

// verified is an unpacked, checked package in a temporary directory.
type verified struct {
	dir      string
	manifest PackageManifest
	sums     []byte // SHA256SUMS, for the signature
	sig      []byte // nil: unsigned
}

// unpackPackage streams the tar r into a new directory under parent, hashing
// every file, then checks SHA256SUMS covers exactly the files present with
// matching hashes and parses the manifest. On error nothing is left behind.
func unpackPackage(r io.Reader, parent string, lim PackageLimits) (*verified, error) {
	return unpack(r, parent, lim, true)
}

// unpack is unpackPackage; forHost false also takes a package without a build for this machine (the index's own check).
func unpack(r io.Reader, parent string, lim PackageLimits, forHost bool) (_ *verified, err error) {
	br := bufio.NewReader(r)
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("not a valid gzip stream: %w", err)
		}
		defer func() { _ = gz.Close() }()
		r = gz
	} else {
		r = br
	}
	if err := os.MkdirAll(parent, 0o750); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, ".tmp-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	hashes, folded := map[string]string{}, map[string]string{}
	var total int64
	entries := 0
	tr := tar.NewReader(r)
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("not a valid package (tar): %w", err)
		}
		if entries++; lim.MaxFiles > 0 && entries > lim.MaxFiles { // folders count too
			return nil, fmt.Errorf("holds more than %d files (component.packages.max_files)", lim.MaxFiles)
		}
		name, err := safePath(hd.Name)
		if err != nil {
			return nil, err
		}
		for k := range hd.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse.") {
				return nil, fmt.Errorf("%s is a sparse file, which a package may not hold", name)
			}
		}
		switch hd.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg:
		default:
			return nil, fmt.Errorf("%s: only regular files are allowed in a package (no links or devices)", name)
		}
		if _, dup := hashes[name]; dup {
			return nil, fmt.Errorf("%s appears twice", name)
		}
		if other, dup := folded[strings.ToLower(name)]; dup { // one file on Windows and macOS
			return nil, fmt.Errorf("%s and %s differ only in upper and lower case", other, name)
		}
		folded[strings.ToLower(name)] = name
		total += hd.Size
		if lim.MaxBytes > 0 && total > lim.MaxBytes {
			return nil, fmt.Errorf("unpacks to more than %d bytes (component.packages.max_bytes)", lim.MaxBytes)
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, cerr := io.Copy(io.MultiWriter(f, h), io.LimitReader(tr, hd.Size))
		if err := errors.Join(cerr, f.Close()); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		hashes[name] = hex.EncodeToString(h.Sum(nil))
	}
	if err := onlyPadding(r); err != nil {
		return nil, err
	}
	read := func(name string) ([]byte, error) {
		if _, ok := hashes[name]; !ok {
			return nil, os.ErrNotExist
		}
		return os.ReadFile(filepath.Join(dir, name))
	}
	v := &verified{dir: dir}
	if v.sums, err = read(SumsFile); err != nil {
		return nil, errors.New("has no SHA256SUMS: every package lists its files' hashes (kild components pack writes it)")
	}
	listed, err := parseSums(v.sums)
	if err != nil {
		return nil, err
	}
	for name, sum := range hashes {
		if name == SumsFile || name == SumsSigFile {
			continue
		}
		want, ok := listed[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("%s is not listed in SHA256SUMS", name)
		case want != sum:
			return nil, fmt.Errorf("%s does not match its SHA256SUMS hash: the package is corrupt or was changed after it was packed", name)
		}
	}
	for name := range listed {
		if _, ok := hashes[name]; !ok {
			return nil, fmt.Errorf("SHA256SUMS lists %s, which is not in the package", name)
		}
	}
	if sig, err := read(SumsSigFile); err == nil {
		v.sig = sig
	}
	raw, err := read(ManifestFile)
	if err != nil {
		return nil, errors.New("has no manifest.yaml")
	}
	if err := yaml.Unmarshal(raw, &v.manifest); err != nil {
		return nil, fmt.Errorf("manifest.yaml: %w", err)
	}
	if v.manifest.Contracts == nil {
		v.manifest.Contracts = map[string]string{}
	}
	if err := v.manifest.validate(forHost); err != nil {
		return nil, err
	}
	for plat, p := range v.manifest.Run.Binaries {
		clean, err := safePath(p)
		if err != nil {
			return nil, fmt.Errorf("run.binaries %s: %w", plat, err)
		}
		if _, ok := hashes[clean]; !ok {
			return nil, fmt.Errorf("run.binaries %s names %s, which is not in the package", plat, p)
		}
		v.manifest.Run.Binaries[plat] = clean
		if v.manifest.Run.Mode == ModeWasm {
			if err := checkWasmFile(filepath.Join(dir, filepath.FromSlash(clean)), clean); err != nil {
				return nil, fmt.Errorf("run.binaries: %w", err)
			}
		}
	}
	return v, nil
}

// maxPadding is how much may follow the end of the archive: tar pads to a record of 10 KiB, or as told with -b.
const maxPadding = 1 << 20

// onlyPadding reads r to its end, which also checks gzip's own checksum, and
// refuses anything but padding: a second archive in there would be seen by other tools and not by this one.
func onlyPadding(r io.Reader) error {
	rest, err := io.ReadAll(io.LimitReader(r, maxPadding+1))
	if err != nil {
		return fmt.Errorf("damaged after the end of the archive: %w", err)
	}
	if len(rest) > maxPadding || len(bytes.Trim(rest, "\x00")) > 0 {
		return errors.New("has data after the end of the archive")
	}
	return nil
}

// safePath refuses absolute paths, "..", drive letters and backslashes, the
// tar path tricks behind "zip slip" (CVE-2018-1002200 class), and names that
// are another file on Windows (devices, a trailing dot or space), on every system.
func safePath(name string) (string, error) {
	if name == "" || strings.Contains(name, "\\") || strings.Contains(name, ":") || strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("%q is not a safe path inside a package", name)
	}
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q leaves the package directory", name)
	}
	for _, elem := range strings.Split(clean, "/") {
		if reservedName(elem) || strings.TrimRight(elem, ". ") != elem || strings.ContainsFunc(elem, unicode.IsControl) {
			return "", fmt.Errorf("%q is not a name every system can store", name)
		}
	}
	return clean, nil
}

func parseSums(b []byte) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		sum, name, ok := strings.Cut(line, "  ")
		name = strings.TrimPrefix(name, "*") // binary-mode marker
		if !ok || len(sum) != 64 {
			return nil, fmt.Errorf("SHA256SUMS line %d is not \"<sha256>  <path>\"", i+1)
		}
		clean, err := safePath(name)
		if err != nil {
			return nil, fmt.Errorf("SHA256SUMS line %d: %w", i+1, err)
		}
		if _, dup := out[clean]; dup {
			return nil, fmt.Errorf("SHA256SUMS lists %s twice", clean)
		}
		out[clean] = strings.ToLower(sum)
	}
	return out, nil
}

// PackFile is one file to put in a package.
type PackFile struct {
	Path string // inside the package, slash-separated
	Data []byte
	Mode int64 // 0: 0644; binaries 0755
}

// Pack writes a .kpkg (gzipped tar) holding manifest, files and SHA256SUMS,
// signed when signer is set. The tests use it; `kild components pack` packs a folder.
func Pack(w io.Writer, m PackageManifest, files []PackFile, signer *MinisignSigner) error {
	if m.Format == 0 {
		m.Format = PackageFormat
	}
	mb, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	var sign func([]byte) ([]byte, error)
	if signer != nil {
		sign = func(sums []byte) ([]byte, error) { return signer.Sign(sums, "kild package "+m.ID+" "+m.Version), nil }
	}
	return PackFiles(w, append([]PackFile{{Path: ManifestFile, Data: mb}}, files...), sign)
}

// Sums is the SHA256SUMS text of files, sorted by path.
func Sums(files []PackFile) []byte {
	sorted := append([]PackFile(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	var b bytes.Buffer
	for _, f := range sorted {
		h := sha256.Sum256(f.Data)
		fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(h[:]), f.Path)
	}
	return b.Bytes()
}

// PackFiles writes files (manifest.yaml among them) plus their SHA256SUMS and,
// when sign is set, SHA256SUMS.minisig over it.
func PackFiles(w io.Writer, files []PackFile, sign func(sums []byte) ([]byte, error)) error {
	sums := Sums(files)
	all := append(append([]PackFile(nil), files...), PackFile{Path: SumsFile, Data: sums})
	if sign != nil {
		sig, err := sign(sums)
		if err != nil {
			return err
		}
		all = append(all, PackFile{Path: SumsSigFile, Data: sig})
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	for _, f := range all {
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.Path, Mode: mode, Size: int64(len(f.Data)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		if _, err := tw.Write(f.Data); err != nil {
			return err
		}
	}
	return errors.Join(tw.Close(), gz.Close())
}
