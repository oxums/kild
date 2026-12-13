package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/doctor"
)

var update = flag.Bool("update", false, "rewrite testdata/cli/*.golden")

// golden compares got with testdata/cli/<name>.golden (go test -update rewrites it).
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	p := filepath.Join("testdata", "cli", name+".golden")
	if *update {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("%v (run go test ./cmd/kild -run %s -update)", err, t.Name())
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Errorf("%s differs from the golden file:\n--- got ---\n%s\n--- want ---\n%s", name, got, want)
	}
}

func testTW(uni bool, prof int) (*tw, *bytes.Buffer) {
	var b bytes.Buffer
	return &tw{w: &b, uni: uni, prof: prof, width: 60}, &b
}

// screen draws one of everything: a login flow, an error, a panel, a doctor report.
func screen(t *tw) {
	t.brand("Sign in")
	t.step("server", gOK, "Kild 0.3.0"+t.paint(rDim, t.dot()+"https://kild.example.com"))
	t.step("login", gDone, "Email"+t.paint(rDim, t.dot()+"ada@example.com"))
	t.step("auth", gOK, "Signed in as Ada Lovelace <ada@example.com>"+t.paint(rDim, t.dot()+"owner"))
	t.step("token", gWarn, "A long warning that has to wrap onto a second line because the terminal is only sixty columns wide.")
	sp := t.spin("deploy", "Building…") // not a TTY: no frames, one final line
	sp.end(gOK, "Live")
	t.step("", gActive, "Choose a service")
	t.step("", gInfo, "Info")
	t.blank()
	t.problem("login", &cliError{What: "Nothing is listening at kild.example.com:7680",
		Why: "The connection was refused: Kild is not running there, or it listens on another port (the default is 7680).",
		Fix: "Start the server, or use the right port, e.g.:", Cmd: "kild login http://kild.example.com:7680"})
	t.blank()
	t.panel("Next steps", t.cmdRows([][2]string{{"kild link", "attach this directory to a service"}, {"kild logs -f", "follow the logs"}}))
	t.blank()
	renderReport(t, "This computer", doctor.Report{At: time.Unix(0, 0), Checks: []doctor.Check{
		{Group: "host", Title: "Operating system", Status: doctor.OK, Value: "Ubuntu 24.04"},
		{Group: "host", Title: "Memory", Status: doctor.Warn, Value: "1.8 GB", Detail: "Less than 2 GB: builds may run out of memory.", Fix: "Add a 2 GB swap file with the command.", Command: "sudo fallocate -l 2G /swapfile"},
		{Group: "network", Title: "Port 443", Status: doctor.Fail, Value: "in use by nginx", Detail: "The ingress needs it.", Fix: "Stop and disable nginx with the command, or move it to another port.", Command: "sudo systemctl disable --now nginx"},
		{Group: "network", Title: "Public address", Status: doctor.Skip},
	}})
	printVariables(t, "web", []apiVariable{{Name: "DATABASE_URL", Value: "postgres://x"}, {Name: "API_KEY", Sealed: true}, {Name: "KILD_SERVICE_NAME", Value: "web", Platform: true}}, false)
}

func TestRenderGolden(t *testing.T) {
	for _, c := range []struct {
		name string
		uni  bool
		prof int
	}{{"screen_unicode", true, profNone}, {"screen_ascii", false, profNone}, {"screen_color256", true, prof256}} {
		t.Run(c.name, func(t *testing.T) {
			w, b := testTW(c.uni, c.prof)
			screen(w)
			golden(t, c.name, b.Bytes())
		})
	}
}

func TestDetect(t *testing.T) {
	t.Setenv("FORCE_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	t.Setenv("NO_COLOR", "1")
	if detectProfile(true) != profNone {
		t.Error("NO_COLOR must turn colour off")
	}
	t.Setenv("NO_COLOR", "")
	if detectProfile(false) != profNone {
		t.Error("no colour when not a TTY")
	}
	t.Setenv("CLICOLOR_FORCE", "1")
	if detectProfile(false) == profNone {
		t.Error("CLICOLOR_FORCE must force colour")
	}
	t.Setenv("KILD_ASCII", "1")
	if detectUnicode() {
		t.Error("KILD_ASCII=1 must force ASCII")
	}
}

func TestHuhTheme(t *testing.T) {
	for _, uni := range []bool{true, false} {
		for _, prof := range []int{profNone, prof16, profTrue} {
			w, _ := testTW(uni, prof)
			if s := w.huhTheme().Theme(true); s == nil || s.Focused.SelectSelector.String() == "" {
				t.Errorf("uni %v prof %d: theme incomplete", uni, prof)
			}
		}
	}
}
