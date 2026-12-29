package buildhost

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// What a build leaves is deleted by a process that may be root. A link in there
// leads that process nowhere.
func TestCleanFollowsNothing(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "of-the-machine")
	if err := os.MkdirAll(filepath.Join(outside, "builds"), 0o700); err != nil {
		t.Fatal(err)
	}
	h := &Host{o: Options{Log: slog.New(slog.NewTextHandler(t.Output(), nil))}}
	for name, plant := range map[string]func(dir string) error{
		"the folder itself": func(d string) error {
			return os.Symlink(outside, filepath.Join(d, "tmp"))
		},
		"a folder above it": func(d string) error {
			return os.Symlink(outside, filepath.Join(d, "work"))
		},
		"a file in it": func(d string) error {
			if err := os.MkdirAll(filepath.Join(d, "work/builds/x"), 0o700); err != nil {
				return err
			}
			return os.Symlink(outside, filepath.Join(d, "work/builds/x/y"))
		},
	} {
		dir := t.TempDir()
		if err := plant(dir); err != nil {
			t.Fatal(err)
		}
		h.clean(dir)
		if _, err := os.Stat(filepath.Join(outside, "builds")); err != nil {
			t.Fatalf("%s: a build deleted a folder of the machine: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "work/builds/x")); err == nil {
			t.Errorf("%s: the source is still there", name)
		}
	}
}

// The folder of a place that is another user's is not used: it is from before a
// change of agent.builds.first_uid, or somebody put it there.
func TestOwn(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "0")
	keep := filepath.Join(dir, "cache")
	if err := own(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := own(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("its own cache is gone: %v", err)
	}
	_ = own(dir, os.Getuid()+1) // without root it cannot give it to that user
	if _, err := os.Stat(keep); err == nil {
		t.Error("the files of another user are still there")
	}
	link := filepath.Join(t.TempDir(), "0")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if err := own(link, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(link); err != nil || !fi.IsDir() {
		t.Errorf("a link was taken for the folder of a place: %v, %v", fi, err)
	}
	if err := makeDir(filepath.Join(link, "..", "0", "builds")); err != nil {
		t.Error(err)
	}
}
