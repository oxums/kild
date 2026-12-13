package artifact

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits bound what an artifact may unpack to (zip bombs, file floods).
type Limits struct {
	MaxBytes int64 // total uncompressed bytes
	MaxFiles int
}

// Tree is an unpacked artifact.
type Tree struct {
	Dir string
	// Modes holds the permission bits archives recorded, by slash path
	// relative to Dir. Artifact zips usually record none.
	Modes map[string]fs.FileMode
}

type unpacker struct {
	t     *Tree
	l     Limits
	bytes int64
	files int
}

// Unpack extracts an artifact zip into dir. Entries escaping dir, links and
// devices are refused; a zip holding one tarball (the usual way to keep file
// modes through upload-artifact) is unpacked a level further.
func Unpack(zipPath, dir string, l Limits) (*Tree, error) {
	u := &unpacker{t: &Tree{Dir: dir, Modes: map[string]fs.FileMode{}}, l: l}
	if err := u.zip(zipPath); err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(ents) == 1 && ents[0].Type().IsRegular() && isTarball(ents[0].Name()) {
		name := filepath.Join(dir, ents[0].Name())
		if err := u.tar(name); err != nil {
			return nil, fmt.Errorf("unpack %s from the artifact: %w", ents[0].Name(), err)
		}
		if err := os.Remove(name); err != nil {
			return nil, err
		}
		delete(u.t.Modes, ents[0].Name())
	}
	return u.t, nil
}

func isTarball(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, ".tar") || strings.HasSuffix(n, ".tar.gz") || strings.HasSuffix(n, ".tgz")
}

// target checks an archive entry name and returns its slash path and disk path.
func (u *unpacker) target(name string) (string, string, error) {
	clean := path.Clean(strings.ReplaceAll(name, `\`, "/"))
	clean = strings.TrimPrefix(clean, "./")
	if clean == "." || clean == "" {
		return "", "", nil
	}
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return "", "", fmt.Errorf("the archive entry %q points outside the artifact; refusing it (zip-slip)", name)
	}
	return clean, filepath.Join(u.t.Dir, filepath.FromSlash(clean)), nil
}

func (u *unpacker) count() error {
	u.files++
	if u.files > u.l.MaxFiles {
		return fmt.Errorf("the artifact holds more than %d files: raise maxFiles or upload fewer files", u.l.MaxFiles)
	}
	return nil
}

// write copies one file, counting real bytes rather than trusting headers.
func (u *unpacker) write(dst string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	left := u.l.MaxBytes - u.bytes
	n, err := io.Copy(f, io.LimitReader(r, left+1))
	u.bytes += n
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > left {
		return fmt.Errorf("the artifact unpacks to more than %d MB: raise maxExtractedMB or make the artifact smaller", u.l.MaxBytes>>20)
	}
	return nil
}

func (u *unpacker) zip(name string) error {
	zr, err := zip.OpenReader(name)
	if err != nil {
		return fmt.Errorf("the artifact is not a readable zip: %w", err)
	}
	defer func() { _ = zr.Close() }()
	for _, f := range zr.File {
		rel, dst, err := u.target(f.Name)
		if err != nil || rel == "" {
			if err != nil {
				return err
			}
			continue
		}
		mode := f.Mode()
		switch {
		case mode.IsDir():
			if err := os.MkdirAll(dst, 0o750); err != nil {
				return err
			}
			continue
		case !mode.IsRegular():
			return fmt.Errorf("the artifact entry %q is a %s; only files and folders are supported (tar the files to keep links)", f.Name, kind(mode))
		}
		if err := u.count(); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("read %s from the artifact: %w", f.Name, err)
		}
		err = u.write(dst, rc)
		_ = rc.Close()
		if err != nil {
			return err
		}
		if f.CreatorVersion>>8 == 3 { // made on Unix: the mode is real
			u.t.Modes[rel] = mode.Perm()
		}
	}
	return nil
}

func kind(m fs.FileMode) string {
	switch {
	case m&fs.ModeSymlink != 0:
		return "symbolic link"
	case m&(fs.ModeDevice|fs.ModeCharDevice) != 0:
		return "device"
	}
	return "special file"
}

func (u *unpacker) tar(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReader(f)
	var r io.Reader = br
	if magic, _ := br.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return err
		}
		defer func() { _ = gz.Close() }()
		r = gz
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, dst, err := u.target(h.Name)
		if err != nil {
			return err
		}
		if rel == "" {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dst, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := u.count(); err != nil {
				return err
			}
			if err := u.write(dst, tr); err != nil {
				return err
			}
			u.t.Modes[rel] = fs.FileMode(h.Mode).Perm() //nolint:gosec // tar modes are small
		case tar.TypeXGlobalHeader:
		default:
			// shortcut: links are refused rather than recreated; support them (kept inside the tree) when artifacts need them.
			return fmt.Errorf("the tarball entry %q is a link or special file; only files and folders are supported", h.Name)
		}
	}
}
