package helpers

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// install extracts a's files from the verified download at part into dir,
// each through a .tmp file renamed into place, then writes the stamp last.
func (m *Manager) install(h Helper, a Artifact, dir, part string) error {
	maxBytes := int64(SetMaxExtract.Get(m.opts.Config, config.Instance))
	want := map[string]string{} // cleaned archive path → file name in dir
	for _, f := range a.Files {
		want[strings.TrimPrefix(f, "./")] = path.Base(f)
	}
	got := map[string]stampFile{}
	bad := func(why string) error {
		return &Error{Code: CodeBadArchive, Helper: h.Name,
			What: "the " + h.Name + " download is not a usable " + a.Archive + " archive",
			Why:  why,
			Fix:  "the checksum matched, so the pinned file itself is wrong: report it, or point helpers." + h.Name + ".url at a correct build"}
	}
	// take copies one wanted entry; it ignores entries not asked for.
	take := func(name string, regular bool, size int64, open func() (io.ReadCloser, error)) error {
		if unsafeEntry(name) {
			return bad(fmt.Sprintf("it contains the unsafe path %q (absolute or with '..'), a path traversal attempt", name))
		}
		base, ok := want[strings.TrimPrefix(name, "./")]
		if !ok {
			return nil
		}
		if !regular {
			return bad(name + " is a link or special file, not a regular file")
		}
		if size > maxBytes {
			return bad(fmt.Sprintf("%s is %s, over helpers.extract.max_bytes (%s)", name, humanBytes(size), humanBytes(maxBytes)))
		}
		rc, err := open()
		if err != nil {
			return bad(err.Error())
		}
		defer func() { _ = rc.Close() }()
		sf, err := m.writeTmp(h, dir, base, rc, maxBytes)
		if err != nil {
			return err
		}
		got[base] = sf
		return nil
	}

	switch a.Archive {
	case Raw:
		if err := os.Rename(part, filepath.Join(dir, a.Files[0]+".tmp")); err != nil {
			return fsError(h.Name, m.Dir(), "moving the download into place", err)
		}
		sum, n, err := hashFile(filepath.Join(dir, a.Files[0]+".tmp"))
		if err != nil {
			return fsError(h.Name, m.Dir(), "reading the download", err)
		}
		got[a.Files[0]] = stampFile{Name: a.Files[0], Size: n, SHA256: sum}
	case TarGz:
		f, err := os.Open(part) //nolint:gosec // our own directory
		if err != nil {
			return fsError(h.Name, m.Dir(), "opening the download", err)
		}
		defer func() { _ = f.Close() }()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return bad(err.Error())
		}
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return bad(err.Error())
			}
			if err := take(hdr.Name, hdr.Typeflag == tar.TypeReg, hdr.Size, func() (io.ReadCloser, error) { return io.NopCloser(tr), nil }); err != nil {
				return err
			}
		}
	case Zip:
		zr, err := zip.OpenReader(part)
		if err != nil {
			return bad(err.Error())
		}
		defer func() { _ = zr.Close() }()
		for _, zf := range zr.File {
			if err := take(zf.Name, zf.Mode().IsRegular(), int64(zf.UncompressedSize64), zf.Open); err != nil { //nolint:gosec // capped by maxBytes below
				return err
			}
		}
	}

	var missing []string
	for _, f := range a.Files {
		if _, ok := got[path.Base(f)]; !ok {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return bad("it has no " + strings.Join(missing, ", "))
	}
	// Everything extracted: rename into place, then the stamp marks it complete.
	st := stamp{Name: h.Name, Version: h.Version, SHA256: a.SHA256, URL: a.URL, FetchedAt: time.Now().UTC()}
	for _, f := range a.Files {
		sf := got[path.Base(f)]
		dst := filepath.Join(dir, sf.Name)
		if err := os.Rename(dst+".tmp", dst); err != nil {
			return fsError(h.Name, m.Dir(), "moving "+sf.Name+" into place", err)
		}
		if fi, err := os.Stat(dst); err == nil {
			m.remember(dst, fi)
		}
		st.Files = append(st.Files, sf)
	}
	b, _ := json.MarshalIndent(st, "", "  ")
	tmp := filepath.Join(dir, stampName+".tmp")
	if err := os.WriteFile(tmp, b, 0o644); err != nil { //nolint:gosec // not secret
		return fsError(h.Name, m.Dir(), "writing "+tmp, err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, stampName)); err != nil {
		return fsError(h.Name, m.Dir(), "writing the install record", err)
	}
	return nil
}

// writeTmp copies r into <dir>/<name>.tmp (mode 0755), at most maxBytes.
func (m *Manager) writeTmp(h Helper, dir, name string, r io.Reader, maxBytes int64) (stampFile, error) {
	p := filepath.Join(dir, name+".tmp")
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755) //nolint:gosec // an executable
	if err != nil {
		return stampFile{}, fsError(h.Name, m.Dir(), "creating "+p, err)
	}
	sha := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sha), io.LimitReader(r, maxBytes+1))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(p)
		var he *Error
		if errors.As(err, &he) {
			return stampFile{}, he
		}
		return stampFile{}, fsError(h.Name, m.Dir(), "extracting "+name, err)
	}
	if n > maxBytes {
		_ = os.Remove(p)
		return stampFile{}, &Error{Code: CodeTooLarge, Helper: h.Name,
			What: name + " in the " + h.Name + " archive is larger than allowed",
			Why:  "over helpers.extract.max_bytes (" + humanBytes(maxBytes) + "): a decompression bomb or a wrong file",
			Fix:  "raise helpers.extract.max_bytes if this build really is that big"}
	}
	if err := os.Chmod(p, 0o755); err != nil { //nolint:gosec // an executable; umask may have dropped bits
		return stampFile{}, fsError(h.Name, m.Dir(), "chmod +x "+p, err)
	}
	return stampFile{Name: name, Size: n, SHA256: hex.EncodeToString(sha.Sum(nil))}, nil
}

// unsafeEntry reports archive names that would escape the target directory
// ("zip slip"): absolute paths, drive letters, and '..' segments.
func unsafeEntry(name string) bool {
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) || (len(name) > 1 && name[1] == ':') {
		return true
	}
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return true
		}
	}
	return false
}
