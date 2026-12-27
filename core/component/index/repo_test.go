package index

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/component"
	indexrepo "github.com/lu2000luk/kild/index"
)

// folder is an index repository on disk: the one in index/ with files added.
func folder(t *testing.T, files map[string]any) string {
	t.Helper()
	dir := t.TempDir()
	err := fs.WalkDir(indexrepo.Files, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := indexrepo.Files.ReadFile(p)
		dst := filepath.Join(dir, filepath.FromSlash(p))
		return errors.Join(err, os.MkdirAll(filepath.Dir(dst), 0o750), os.WriteFile(dst, b, 0o600))
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range files {
		b, err := json.Marshal(v)
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(err, os.MkdirAll(filepath.Dir(dst), 0o750), os.WriteFile(dst, b, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func entry(id string) Entry {
	return Entry{ID: id, Kind: "egress", Name: "Thing", Summary: "Does a thing.", Publisher: "acme", Versions: []Version{{Version: "1.0.0", Published: time.Now(),
		Contracts: map[string]string{"egress": "1.0"}, Packages: []Package{{Platforms: []string{"linux/amd64"}, SHA256: strings.Repeat("ab", 32), Size: 10, URLs: []string{"https://acme.example/a.kpkg"}}}}}}
}

// Edge case 7: n/caddy in other letters does not get past the index's own check.
func TestIndexLookalikes(t *testing.T) {
	builtins := []Named{{"n/caddy", "Caddy router"}, {"s/minio", "MinIO"}, {"g/gitlab", "GitLab"}, {"e/ts", "Tailscale egress"}}
	for id, want := range map[string]string{
		"n/caddy": "built into Kild", "n/cad-dy": "looks like n/caddy", "s/rninio": "looks like s/minio", "s/m1ni0": "looks like s/minio", "g/gitiab": "looks like g/gitlab",
		"n/cadddy": "warning", "n/cadyd": "warning", "e/tss": "", "n/nginx": "", "b/caddy": "",
	} {
		dir := folder(t, map[string]any{"publishers/acme.json": Publisher{Name: "Acme", Key: signer(t).Key.String()}, "components/" + id + ".json": entry(id)})
		found, err := Check(context.Background(), dir, CheckOptions{Builtins: builtins})
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case want == "" && len(found) > 0, want == "warning" && (len(found) != 1 || !found[0].Warning),
			want != "" && want != "warning" && (len(found) == 0 || found[0].Warning || !strings.Contains(found[0].Text, want)):
			t.Errorf("%s: %+v, want %q", id, found, want)
		}
	}
}

func TestNames(t *testing.T) {
	for name, want := range map[string]bool{
		"Kild": true, "KILD": true, "K1LD": true, "k-i-l-d": true, "К\u0456ld": true, "K\u0456ld": true, "Kíld": true, "kild-official": true, "The Kild Team": true, "Official": true, "0fficial Kild": true,
		"Kild fans of Oslo": false, "Kildare": false, "Acme": false, "Discord for Kild": false, "Team": false, "": false, "\u3164": false,
	} {
		if PassesForKild(name) != want {
			t.Errorf("PassesForKild(%q) is not %v", name, want)
		}
	}
	for _, c := range [][2]string{{"official", "officlal"}, {"minio", "rninio"}, {"Caddy", "C\u0430ddy"}, {"Caddy", "Cáddy"}, {"Caddy", "Cad\u3164dy"}, {"Acme Labs", "ACME-LABS"}} {
		if !alike(c[0], c[1]) {
			t.Errorf("%q and %q are not alike", c[0], c[1])
		}
	}
	for _, c := range [][2]string{{"Acme", "Acne"}, {"", ""}, {"\u3164", "\u2800"}, {"مكون", "رسمي"}} {
		if alike(c[0], c[1]) {
			t.Errorf("%q and %q are alike", c[0], c[1])
		}
	}
	for in, want := range map[string]string{"\u3164": "", "\u2800\u2800": "", "\uFE0F": "", "★": "", "\u0301": "", " Ca\u115Fddy ": "Caddy", "Кедр": "Кедр", "7": "7"} {
		if got := called(in, 60); got != want {
			t.Errorf("called(%q) = %q, want %q", in, got, want)
		}
	}
	if got := text("Made with ❤\uFE0F", 100); got != "Made with ❤\uFE0F" {
		t.Errorf("an emoji lost its colour: %q", got)
	}
}

func TestIndexNames(t *testing.T) {
	builtins := []Named{{"n/caddy", "Caddy router"}, {"n/cf", "Cloudflare Tunnel"}}
	for name, c := range map[string]struct {
		id, name, kind string
		says           string
		warning        bool
	}{
		"its own name":                 {"n/web", "Harbor", "ingress", "", false},
		"a card like the built-in one": {"n/web", "Cl0udflare tunnel", "ingress", "reads like Kild's own n/cf", false},
		"a name like a built-in id":    {"n/web", "Caddy", "ingress", "reads like Kild's own n/caddy", false},
		"the same name, another kind":  {"b/web", "Caddy", "builder", "", false},
		"passes for Kild":              {"n/web", "Kild Official", "ingress", "would pass for Kild itself", false},
		"an id that passes for Kild":   {"n/official", "Harbor", "ingress", "would pass for Kild itself", false},
		"nothing to read":              {"n/web", "\u3164", "ingress", "nothing people could read", false},
		"a kind nobody knows":          {"n/web", "Harbor", "teleport", "not one this Kild knows (ai,", false},
		"like somebody else's":         {"n/web", "Beac0n", "ingress", "reads like that of n/beacon", true},
	} {
		e, theirs := entry(c.id), entry("n/beacon")
		e.Name, e.Kind = c.name, c.kind
		theirs.Name, theirs.Kind, theirs.Publisher = "Beacon", "ingress", "zeta"
		dir := folder(t, map[string]any{"settings.json": Settings{Name: "mine", ValidDays: 30}, "publishers/acme.json": Publisher{Name: "Acme", Key: signer(t).Key.String()},
			"publishers/zeta.json": Publisher{Name: "Zeta", Key: signer(t).Key.String()}, "components/" + c.id + ".json": e, "components/n/beacon.json": theirs})
		found, err := Check(context.Background(), dir, CheckOptions{Builtins: builtins})
		if err != nil {
			t.Fatal(err)
		}
		found = slices.DeleteFunc(found, func(f Finding) bool { return f.File == "components/n/beacon.json" }) // the same said the other way round
		if c.says == "" && len(found) > 0 || c.says != "" && !slices.ContainsFunc(found, func(f Finding) bool { return f.Warning == c.warning && strings.Contains(f.Text, c.says) }) {
			t.Errorf("%s: %+v, want %q", name, found, c.says)
		}
	}
	// In Kild's own index one of them is Kild: the reviewer is told of each.
	ours := entry("n/official")
	ours.Name, ours.Kind, ours.Publisher = "Harbor", "ingress", "acme"
	own := folder(t, map[string]any{"settings.json": Settings{Name: OfficialName, ValidDays: 30}, "components/n/official.json": ours,
		"publishers/acme.json": Publisher{Name: "K1LD Team", Key: signer(t).Key.String()}})
	if found, err := Check(context.Background(), own, CheckOptions{Builtins: builtins}); err != nil || len(found) != 2 || !found[0].Warning || !found[1].Warning ||
		!strings.Contains(found[0].Text, "its key is Kild's own") || !strings.Contains(found[1].Text, "its publisher acme is Kild") {
		t.Errorf("%+v %v", found, err)
	}
	dir := folder(t, map[string]any{"settings.json": Settings{Name: "kild-index", ValidDays: 30}})
	if found, err := Check(context.Background(), dir, CheckOptions{}); err != nil || len(found) != 1 || !strings.Contains(found[0].Text, "passes for Kild's own index") {
		t.Errorf("%+v %v", found, err)
	}
}

func TestIndexCheck(t *testing.T) {
	pub, other := signer(t), signer(t)
	acme := Publisher{Name: "Acme", Key: pub.Key.String()}
	from, to := pub.Key.String(), other.Key.String()
	moved := Publisher{Name: "Acme", Key: to, KeyChanges: []KeyChange{{From: from, To: to, Signature: string(pub.Sign(KeyStatement("acme", from, to), ""))}}}
	base := func() map[string]any {
		return map[string]any{"publishers/acme.json": acme, "components/e/thing.json": entry("e/thing"),
			"revoked.json": []Revocation{{Component: "e/thing", Versions: []string{"0.9.0"}, Type: "malware", Reason: "Bad.", Date: time.Now()}}}
	}
	_, prev, err := Build(folder(t, base()), nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		change func(map[string]any)
		says   string
	}{
		"nothing changed":    {func(map[string]any) {}, ""},
		"file and id differ": {func(f map[string]any) { f["components/e/thing.json"] = entry("e/thing2") }, "the file says"},
		"misspelled field": {func(f map[string]any) {
			f["components/e/thing.json"] = map[string]any{"id": "e/thing", "permisions": 1}
		}, "permisions"},
		"no such publisher": {func(f map[string]any) {
			e := entry("e/thing")
			e.Publisher = "nobody"
			f["components/e/thing.json"] = e
		}, "no publishers/nobody.json"},
		"icon from elsewhere": {func(f map[string]any) {
			e := entry("e/thing")
			e.Icon = "https://x.example/i.png"
			f["components/e/thing.json"] = e
		}, "never an address"},
		"other alphabet": {func(f map[string]any) { e := entry("e/thing"); e.Name = "C\u0430ddy"; f["components/e/thing.json"] = e }, "another alphabet"},
		"invisible text": {func(f map[string]any) {
			e := entry("e/thing")
			e.Summary = "a\u202Eb"
			f["components/e/thing.json"] = e
		}, "invisible"},
		"permission without a target": {func(f map[string]any) {
			e := entry("e/thing")
			e.Versions[0].Permissions = []component.Permission{{Name: "programs"}}
			f["components/e/thing.json"] = e
		}, "must say which"},
		"unknown permission": {func(f map[string]any) {
			e := entry("e/thing")
			e.Versions[0].Permissions = []component.Permission{{Name: "kernel"}}
			f["components/e/thing.json"] = e
		}, "not one Kild knows"},
		"published version replaced": {func(f map[string]any) {
			e := entry("e/thing")
			e.Versions[0].Packages[0].SHA256 = strings.Repeat("cd", 32)
			f["components/e/thing.json"] = e
		}, "never changes"},
		"published permissions changed": {func(f map[string]any) {
			e := entry("e/thing")
			e.Versions[0].Permissions = []component.Permission{{Name: "root"}}
			f["components/e/thing.json"] = e
		}, "permissions or contracts changed"},
		"the old key signs something new": {func(f map[string]any) {
			e := entry("e/thing")
			v := e.Versions[0]
			v.Version, v.Key = "1.1.0", pub.Key.String()
			e.Versions = append(e.Versions, v)
			f["components/e/thing.json"], f["publishers/acme.json"] = e, moved
		}, "version 1.1.0 is new and signed with a key that was replaced"},
		"a stranger's key": {func(f map[string]any) {
			e := entry("e/thing")
			e.Versions[0].Key = signer(t).Key.String()
			f["components/e/thing.json"] = e
		}, "not one acme used before"},
		"a name twice": {func(f map[string]any) { f["publishers/acme2.json"] = Publisher{Name: "AC-ME", Key: other.Key.String()} }, "people can tell apart"},
		"a name with nothing in it": {func(f map[string]any) {
			f["publishers/acme2.json"] = Publisher{Name: "Ac\u200Bme", Key: other.Key.String()}
		}, "invisible"},
		"a name like ours": {func(f map[string]any) {
			f["settings.json"] = Settings{Name: "mine", ValidDays: 30}
			f["publishers/k.json"] = Publisher{Name: "Kild", Key: other.Key.String()}
		}, "pass for Kild"},
		"handed to somebody else": {func(f map[string]any) {
			e := entry("e/thing")
			e.Publisher = "evil"
			f["components/e/thing.json"], f["publishers/evil.json"] = e, Publisher{Name: "Evil", Key: other.Key.String()}
		}, "needs a new id"},
		"revocation removed":    {func(f map[string]any) { f["revoked.json"] = []Revocation{} }, "would stop warning"},
		"key changed":           {func(f map[string]any) { f["publishers/acme.json"] = Publisher{Name: "Acme", Key: other.Key.String()} }, "without proof"},
		"no key":                {func(f map[string]any) { f["publishers/acme.json"] = Publisher{Name: "Acme"} }, "a key is missing"},
		"new kind of key":       {func(f map[string]any) { f["publishers/acme.json"] = Publisher{Name: "Acme", Key: "U0abc"} }, "minisign -G -E"},
		"the index was renamed": {func(f map[string]any) { f["settings.json"] = Settings{Name: "other", ValidDays: 30} }, "changes its name"},
	} {
		files := base()
		c.change(files)
		found, err := Check(context.Background(), folder(t, files), CheckOptions{Previous: prev})
		if err != nil {
			t.Fatal(err)
		}
		all := ""
		for _, f := range found {
			all += f.File + ": " + f.Text + "\n"
		}
		if c.says == "" && all != "" || !strings.Contains(all, c.says) {
			t.Errorf("%s: %q, want %q", name, all, c.says)
		}
	}
}

// The check downloads what is new, compares it with its entry, and runs nothing: the program in here is no program.
func TestIndexCheckPackages(t *testing.T) {
	pub := signer(t)
	web := newSite(t)
	perms := []component.Permission{{Name: "internet"}}
	data := build(t, release{version: "1.0.0", signer: pub, perms: perms})
	web.serve("/a.kpkg", bytesOf(data))
	e := entry("e/hello")
	v := &e.Versions[0]
	v.Contracts, v.Permissions = map[string]string{"component": "1", "egress": ">=1.0 <2"}, perms
	v.Packages[0] = Package{Platforms: []string{component.Platform()}, SHA256: fullHash(data), Size: int64(len(data)), URLs: []string{web.URL + "/a.kpkg"}}
	check := func() string {
		t.Helper()
		dir := folder(t, map[string]any{"publishers/acme.json": Publisher{Name: "Acme", Key: pub.Key.String()}, "components/e/hello.json": e})
		found, err := Check(context.Background(), dir, CheckOptions{Packages: true, Client: web.trusts})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) == 0 {
			return ""
		}
		return found[0].Text
	}
	if s := check(); s != "" {
		t.Fatal(s)
	}
	v.Permissions = nil
	contains(t, check(), "asks for more")
	v.Permissions = append(perms, component.Permission{Name: "root"})
	contains(t, check(), "does not ask for")
	v.Permissions = perms
	v.Packages[0].Platforms = []string{"linux/riscv64"}
	contains(t, check(), "no build for linux/riscv64")

	// wasm says "runs in a sandbox" to whoever installs it, so it is never said of a program, and always of WebAssembly.
	v.Packages[0].Platforms = []string{component.WasmPlatform, "linux/amd64"}
	contains(t, check(), "wasm alone")
	v.Packages[0].Platforms = []string{component.WasmPlatform}
	contains(t, check(), "run.mode process")
	wasm := build(t, release{version: "1.0.0", signer: pub, perms: perms, bin: []byte("\x00asm\x0d\x00\x01\x00"), manifest: func(m *component.PackageManifest) {
		m.Run.Mode, m.Run.Binaries = component.ModeWasm, map[string]string{component.WasmPlatform: helloFile}
	}})
	web.serve("/a.kpkg", bytesOf(wasm))
	v.Packages[0].SHA256, v.Packages[0].Size = fullHash(wasm), int64(len(wasm))
	if s := check(); s != "" {
		t.Error(s)
	}
	v.Packages[0].Platforms = []string{"linux/amd64"}
	contains(t, check(), "linux/amd64")
	v.Packages[0].SHA256 = strings.Repeat("ab", 32)
	contains(t, check(), "sha256")
}

// What build writes is what a server accepts, and the number goes up.
func TestIndexBuild(t *testing.T) {
	key := signer(t)
	dir := folder(t, map[string]any{"publishers/acme.json": Publisher{Name: "Acme", Key: signer(t).Key.String()}, "components/e/thing.json": entry("e/thing")})
	b, first, err := Build(dir, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d, err := Verify(key.Key, b, key.Sign(b, ""))
	if err != nil || d.Version != 1 || len(d.Components) != 1 || d.Expires.Sub(d.Created) != 30*24*time.Hour {
		t.Fatalf("%+v %v", d, err)
	}
	_, next, err := Build(dir, first, time.Now())
	if err != nil || next.Version != 2 || next.Components[0].Versions[0].Key != "" {
		t.Fatalf("%+v %v", next, err)
	}
	// After a key change the old version keeps its key, also in every list after that.
	was, now := next.Publishers["acme"].Key, signer(t).Key.String()
	b, err = json.Marshal(Publisher{Name: "Acme", Key: now, KeyChanges: []KeyChange{{From: was, To: now, Reviewed: "Met them."}}})
	if err := errors.Join(err, os.WriteFile(filepath.Join(dir, "publishers", "acme.json"), b, 0o600)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, next, err = Build(dir, next, time.Now()); err != nil || next.Components[0].Versions[0].Key != was {
			t.Fatalf("%+v %v", next, err)
		}
		if found, err := Check(context.Background(), dir, CheckOptions{Previous: next}); err != nil || len(found) > 0 {
			t.Fatalf("%+v %v", found, err)
		}
	}
}
