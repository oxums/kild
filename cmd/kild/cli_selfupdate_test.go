package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPackageManager(t *testing.T) {
	none := func(string) bool { return false }
	dpkg := func(p string) bool { return p == "/var/lib/dpkg/info/kild.list" }
	cases := []struct {
		exe    string
		m      installMethod
		exists func(string) bool
		want   string
	}{
		{`C:\Users\a\AppData\Local\Programs\kild\kild.exe`, installMethod{Method: "script"}, none, ""},
		{`C:\Users\a\AppData\Local\Microsoft\WinGet\Packages\Kild.Kild_x\kild.exe`, installMethod{}, none, "winget"},
		{`C:\Users\a\scoop\apps\kild\current\kild.exe`, installMethod{}, none, "scoop"},
		{"/opt/homebrew/Cellar/kild/0.4.2/bin/kild", installMethod{}, none, "brew"},
		{"/usr/bin/kild", installMethod{}, dpkg, "deb"},
		{"/usr/bin/kild", installMethod{}, none, ""},
		{"/home/a/.local/bin/kild", installMethod{}, none, ""},
		{"/home/a/.local/bin/kild", installMethod{Method: "brew"}, none, "brew"},
		{"/nix/store/abc-kild/bin/kild", installMethod{}, none, "nix"},
	}
	for _, c := range cases {
		if got, _ := packageManager(c.exe, c.m, c.exists); got != c.want {
			t.Errorf("%s %+v: got %q, want %q", c.exe, c.m, got, c.want)
		}
	}
}

func TestReleaseArchive(t *testing.T) {
	for _, c := range []struct {
		goos, arch string
		slim       bool
		archive    string
		bin        string
	}{
		{"linux", "amd64", false, "kild_0.4.2_linux_amd64.tar.gz", "kild"},
		{"linux", "arm64", true, "kild-cli_0.4.2_linux_arm64.tar.gz", "kild"},
		{"darwin", "arm64", true, "kild-cli_0.4.2_darwin_arm64.tar.gz", "kild"},
		{"windows", "amd64", true, "kild-cli_0.4.2_windows_amd64.zip", "kild.exe"},
		{"windows", "amd64", false, "kild-cli_0.4.2_windows_amd64.zip", "kild.exe"}, // the full Windows archive is no longer published
	} {
		a, b := releaseArchive("0.4.2", c.goos, c.arch, c.slim)
		if a != c.archive || b != c.bin {
			t.Errorf("%s/%s slim=%v: got %s %s", c.goos, c.arch, c.slim, a, b)
		}
	}
}

func TestCompareSelf(t *testing.T) {
	if err := compareSelf("0.4.2", "0.4.2", selfPlan{}); !errors.Is(err, errUpToDate) {
		t.Fatal("same version should be up to date:", err)
	}
	if err := compareSelf("0.4.2", "0.5.0", selfPlan{}); err != nil {
		t.Fatal(err)
	}
	if err := compareSelf("0.5.0-beta.1", "0.4.2", selfPlan{}); !errors.Is(err, errUpToDate) {
		t.Fatal("an older channel head is not a downgrade offer:", err)
	}
	if err := compareSelf("0.5.0", "0.4.2", selfPlan{Version: "0.4.2"}); err == nil || errors.Is(err, errUpToDate) {
		t.Fatal("an asked-for older version needs --allow-downgrade:", err)
	}
	if err := compareSelf("0.5.0", "0.4.2", selfPlan{Version: "0.4.2", AllowDowngrade: true}); err != nil {
		t.Fatal(err)
	}
	if err := compareSelf("dev", "0.4.2", selfPlan{}); err == nil {
		t.Fatal("a development build needs --force")
	}
}

func TestSwapIn(t *testing.T) {
	dir := t.TempDir()
	exe, newBin := filepath.Join(dir, "kild"), filepath.Join(dir, "download")
	_ = os.WriteFile(exe, []byte("old"), 0o755)
	_ = os.WriteFile(newBin, []byte("new"), 0o755)
	_ = os.WriteFile(previousPath(exe), []byte("older"), 0o755)
	if err := swapIn(exe, newBin); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "new" {
		t.Fatalf("exe = %q", b)
	}
	if b, _ := os.ReadFile(previousPath(exe)); string(b) != "old" {
		t.Fatalf("previous = %q", b)
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatal("the staged file is left behind")
	}
}
