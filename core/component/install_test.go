package component

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Archives made to be read differently by two tools, or to write where they should not (D362). Everything is refused and nothing stays on disk.
func TestPackageArchiveTricks(t *testing.T) {
	m := PackageManifest{Format: PackageFormat, ID: "e/x", Kind: "egress", Version: "1.0.0", Publisher: "T", Contracts: map[string]string{"component": "1", "egress": "1.0"}}
	m.Run.Mode, m.Run.Binaries = ModeProcess, map[string]string{Platform(): "bin/x.exe"}
	man, err := yaml.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	type file struct {
		name string
		body string
		h    tar.Header
	}
	good := []file{{name: ManifestFile, body: string(man)}, {name: "bin/x.exe", body: "x"}}
	archive := func(files []file, extraSums string) []byte {
		var b bytes.Buffer
		w := tar.NewWriter(&b)
		var pf []PackFile
		for _, f := range files {
			if f.h.Typeflag == 0 || f.h.Typeflag == tar.TypeReg {
				pf = append(pf, PackFile{Path: f.name, Data: []byte(f.body)})
			}
		}
		for _, f := range append(files, file{name: SumsFile, body: string(Sums(pf)) + extraSums}) {
			h := f.h
			h.Name, h.Size, h.Mode = f.name, int64(len(f.body)), 0o644
			if h.Typeflag == 0 {
				h.Typeflag = tar.TypeReg
			}
			if err := w.WriteHeader(&h); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(f.body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	zip := func(b []byte) []byte {
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		_, _ = w.Write(b)
		_ = w.Close()
		return z.Bytes()
	}
	with := func(f ...file) []byte { return archive(append(append([]file(nil), good...), f...), "") }
	damaged := zip(archive(good, ""))
	damaged[len(damaged)-6] ^= 0xff // gzip's checksum
	many := []file{}
	for i := range 30 {
		many = append(many, file{name: "d" + strings.Repeat("d", i), h: tar.Header{Typeflag: tar.TypeDir}})
	}
	bomb := with(file{name: "zeros", body: strings.Repeat("\x00", 2<<20)})

	tmp := t.TempDir()
	path := filepath.Join(t.TempDir(), "p.kpkg")
	check := func(data []byte) error {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := CheckPackageFile(path, tmp, PackageLimits{MaxBytes: 1 << 20, MaxFiles: 20}, true)
		return err
	}
	for name, data := range map[string][]byte{"plain": archive(good, ""), "gzip": zip(archive(good, ""))} {
		if err := check(data); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct {
		data []byte
		says string
	}{
		"out of the folder":       {with(file{name: "../evil", body: "x"}), "package directory"},
		"absolute":                {with(file{name: "/etc/passwd", body: "x"}), ""},
		"drive letter":            {with(file{name: "C:/evil", body: "x"}), ""},
		"symlink":                 {with(file{name: "link", h: tar.Header{Typeflag: tar.TypeSymlink, Linkname: "/etc"}}), ""},
		"hard link":               {with(file{name: "link", h: tar.Header{Typeflag: tar.TypeLink, Linkname: "bin/x.exe"}}), ""},
		"device":                  {with(file{name: "dev", h: tar.Header{Typeflag: tar.TypeChar}}), ""},
		"twice":                   {with(file{name: "bin/x.exe", body: "y"}), "twice"},
		"other case":              {with(file{name: "BIN/x.exe", body: "y"}), "upper and lower case"},
		"Windows device":          {with(file{name: "nul.txt", body: "x"}), "every system"},
		"trailing dot":            {with(file{name: "bin/x.exe.", body: "x"}), "every system"},
		"too many folders":        {with(many...), "max_files"},
		"unpacks to too much":     {zip(bomb), "max_bytes"},
		"a second archive behind": {append(archive(good, ""), with(file{name: "evil", body: "x"})...), "after the end"},
		"text behind":             {append(archive(good, ""), "hello"...), "after the end"},
		"gzip checksum":           {damaged, "damaged"},
		"sums twice":              {archive(good, strings.Repeat("a", 64)+"  bin/x.exe\n"), "twice"},
	} {
		if err := check(c.data); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v, want %q", name, err, c.says)
		}
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("%d folders were left behind", len(left))
	}
}

// A package's folder is used again after a restart: what somebody put there meanwhile is not.
func TestUnpackedFolderIntact(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a", "1")
	sums := Sums([]PackFile{{Path: "a", Data: []byte("1")}})
	write(SumsFile, string(sums))
	if !intact(dir, sums) {
		t.Fatal("untouched")
	}
	write("a", "2")
	if intact(dir, sums) {
		t.Error("a changed file was not noticed")
	}
	write("a", "1")
	write("b", "new")
	if intact(dir, sums) {
		t.Error("an added file was not noticed")
	}
}

func TestMorePermissions(t *testing.T) {
	p := func(name string, write bool, values ...string) Permission {
		return Permission{Name: name, Write: write, Values: values}
	}
	for _, c := range []struct {
		have, next, want []Permission
	}{
		{nil, nil, nil},
		{nil, []Permission{p("root", false)}, []Permission{p("root", false)}},
		{[]Permission{p("files", false, "/etc/x")}, []Permission{p("files", false, "/etc/x/y")}, nil},
		{[]Permission{p("files", false, "/etc/x")}, []Permission{p("files", false, "/etc")}, []Permission{p("files", false, "/etc")}},
		{[]Permission{p("files", false, "/etc/x")}, []Permission{p("files", false, "/etc/xy")}, []Permission{p("files", false, "/etc/xy")}},
		{[]Permission{p("files", false, "/a")}, []Permission{p("files", true, "/a")}, []Permission{p("files", true, "/a")}},
		{[]Permission{p("files", true, "/a")}, []Permission{p("files", false, "/a")}, nil},
		{[]Permission{p("internet", false, "*.x.io")}, []Permission{p("internet", false, "a.x.io", "evilx.io")}, []Permission{p("internet", false, "evilx.io")}},
		{[]Permission{p("internet", false, "a.io")}, []Permission{p("internet", false)}, []Permission{p("internet", false)}},
		{[]Permission{p("internet", false)}, []Permission{p("internet", false, "a.io")}, nil},
	} {
		if got := MorePermissions(c.have, c.next); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%v → %v: %v, want %v", c.have, c.next, got, c.want)
		}
	}
}
