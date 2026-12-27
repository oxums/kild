package templates_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/lu2000luk/kild/core/templates"
)

func TestConditions(t *testing.T) {
	vals := lookup(map[string]string{"TYPE": "PAPER", "ON": "true", "OFF": "false", "N": "8", "V": "1.20.4", "S": "a b"})
	for expr, want := range map[string]bool{
		"":                              true,
		"${ON}":                         true,
		"${OFF}":                        false,
		"!${OFF}":                       true,
		"${TYPE} != VANILLA":            true,
		"${TYPE} == PAPER":              true,
		"TYPE == PAPER":                 true, // a bare name on the left is the input
		"TYPE == VANILLA || ${ON}":      true,
		"${ON} && (${OFF} || ${N} > 4)": true,
		"${N} >= 10":                    false,
		"${V} >= 1.20":                  true,
		"${V} < 1.9":                    false,
		`${S} == "a b"`:                 true,
		"${MISSING}":                    false,
	} {
		if got := templates.Holds(expr, vals); got != want {
			t.Errorf("Holds(%q) = %v, want %v", expr, got, want)
		}
	}
	for _, bad := range []string{"${A} ==", "(${A}", "${A} == 'x", "&&"} {
		if templates.CheckCondition(bad) == nil {
			t.Errorf("CheckCondition(%q): want an error", bad)
		}
	}
	for in, want := range map[string]string{
		"${ON ? yes : no}":              "yes",
		"${OFF ? yes : no}":             "no",
		"${!OFF ? yes : no}":            "yes",
		"${TYPE == PAPER ? p : o}":      "p",
		"${TYPE != PAPER ? p}":          "",
		`${ON ? "x ${N}" : 'lit ${N}'}`: "x 8",
		`${OFF ? "x" : 'lit ${N}'}`:     "lit ${N}",
		"${N:-1}":                       "8", // Compose forms still work
		"${MISSING?}":                   "",  // (an error, checked below)
	} {
		got, err := templates.Interpolate(in, vals)
		if in == "${MISSING?}" {
			if err == nil {
				t.Error("${MISSING?} must still be Compose's required form")
			}
			continue
		}
		if err != nil || got != want {
			t.Errorf("Interpolate(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, c := range [][2]string{{"1.9", "1.20"}, {"1.20", "1.20.1"}, {"26.4-rc-1", "26.4"}, {"1.21.11", "26.1"}, {"v1", "v2"}} {
		if templates.CompareVersions(c[0], c[1]) >= 0 || templates.CompareVersions(c[1], c[0]) <= 0 {
			t.Errorf("want %s < %s", c[0], c[1])
		}
	}
}

const dynamicTpl = `
services:
  app:
    image: app:${VERSION}
    environment:
      MODE: "${FAST ? turbo : safe}"
      SIZE: ${SIZE}
      LABEL: ${LABEL}
    ports: ["8080"]
    x-kild:
      domains:
        - port: 8080
        - { kind: tcp, port: 9000, when: "${EXPOSE}" }
  worker:
    image: worker
    x-kild:
      when: ${FAST}
x-kild:
  version: 1
  inputs:
    - { name: EULA, type: boolean, required: true, link: "https://example.com/eula" }
    - { name: FAST, type: boolean }
    - { name: EXPOSE, type: boolean, default: "true" }
    - { name: SIZE, type: number, min: 1, max: 8, default: "2" }
    - { name: CODE, pattern: "[a-z]+", when: "${FAST}", required: true }
    - { name: LABEL, default: "size-${SIZE}" }
    - name: VERSION
      options: [{ value: "2", label: Two }, "1"]
`

func TestDynamicInputs(t *testing.T) {
	tp, err := templates.Load([]byte(dynamicTpl), "dyn")
	if err != nil {
		t.Fatal(err)
	}
	if tp.Inputs[0].Type != "boolean" || tp.Inputs[0].Default != "false" || tp.Inputs[6].Type != "enum" || tp.Inputs[6].Labels["2"] != "Two" {
		t.Fatalf("normalised inputs: %+v", tp.Inputs)
	}
	render := func(v map[string]string) (*templates.Plan, error) {
		return templates.Render(tp, templates.RenderInput{Values: v})
	}
	if _, err := render(nil); err == nil || !strings.Contains(err.Error(), "turned on") {
		t.Errorf("a required boolean must be on: %v", err)
	}
	p, err := render(map[string]string{"EULA": "true"})
	if err != nil {
		t.Fatal(err)
	}
	app := find(p, "app")
	if find(p, "worker") != nil {
		t.Error("worker's when is false: it must be left out")
	}
	if app.Image != "app:2" || app.Variables["MODE"] != "safe" || app.Variables["LABEL"] != "size-2" {
		t.Errorf("defaults, labels and the conditional: %s %v", app.Image, app.Variables)
	}
	if len(app.Domains) != 2 || app.Domains[0].Kind != "http" || app.Domains[1].Kind != "tcp" || app.Domains[1].Port != 9000 || app.Variables["PORT"] != "8080" {
		t.Errorf("domains: %+v", app.Domains)
	}
	// FAST shows CODE (now required, with a pattern), adds the worker and switches the conditional.
	if _, err := render(map[string]string{"EULA": "true", "FAST": "true"}); err == nil || !strings.Contains(err.Error(), "CODE is required") {
		t.Errorf("a shown required input: %v", err)
	}
	if _, err := render(map[string]string{"EULA": "true", "FAST": "true", "CODE": "ABC"}); err == nil || !strings.Contains(err.Error(), "must match") {
		t.Errorf("pattern: %v", err)
	}
	p, err = render(map[string]string{"EULA": "true", "FAST": "true", "CODE": "abc", "EXPOSE": "false"})
	if err != nil {
		t.Fatal(err)
	}
	if find(p, "worker") == nil || find(p, "app").Variables["MODE"] != "turbo" || len(find(p, "app").Domains) != 1 {
		t.Errorf("FAST and EXPOSE: %+v", p.Resources)
	}
	for v, want := range map[string]string{"0": "at least 1", "9": "at most 8", "x": "a number"} {
		if _, err := render(map[string]string{"EULA": "true", "SIZE": v}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SIZE=%s: %v, want %q", v, err, want)
		}
	}
	if _, err := render(map[string]string{"EULA": "true", "VERSION": "3"}); err == nil {
		t.Error("a closed option list must refuse 3")
	}
}

func TestDynamicLoadErrors(t *testing.T) {
	for name, src := range map[string]string{
		"bad type":          "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, type: colour}]}\n",
		"bad bool":          "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, type: boolean, default: maybe}]}\n",
		"out of range":      "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, type: number, max: 3, default: '5'}]}\n",
		"bad pattern":       "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, pattern: '('}]}\n",
		"bad when":          "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, when: '${B} =='}]}\n",
		"source no url":     "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, source: {path: x}}]}\n",
		"source bad sort":   "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, source: {url: 'https://x.dev', sort: random}}]}\n",
		"source depends":    "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, source: {url: 'https://x.dev/${B}', depends: [B]}}, {name: B}]}\n",
		"domain no port":    "services:\n  a: {image: x, x-kild: {domains: [{kind: http}]}}\n",
		"domain bad kind":   "services:\n  a: {image: x, x-kild: {domains: [{kind: ftp, port: 21}]}}\n",
		"database domain":   "services:\n  a: {image: x, x-kild: {kind: database, domains: [{port: 5432}]}}\n",
		"bad service when":  "services:\n  a: {image: x, x-kild: {when: '(('}}\n",
		"bad depends cond":  "services:\n  a: {image: x, depends_on: {b: {condition: whenever}}}\n  b: {image: y}\n",
		"bad link":          "services:\n  a: {image: x}\nx-kild: {version: 1, inputs: [{name: A, link: 'javascript:alert(1)'}]}\n",
		"healthcheck shape": "services:\n  a: {image: x, healthcheck: {test: [WHAT, x]}}\n",
	} {
		if _, err := templates.Load([]byte(src), "t"); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestMinecraftTemplate(t *testing.T) {
	c := catalog(t)
	tp := c.Get("minecraft")
	if tp == nil {
		t.Fatal("no minecraft template")
	}
	if _, err := templates.Render(tp, templates.RenderInput{}); err == nil || !strings.Contains(err.Error(), "EULA") {
		t.Errorf("the EULA must be accepted: %v", err)
	}
	// No source reachable: the version is the fallback LATEST.
	p, err := templates.Render(tp, templates.RenderInput{Values: map[string]string{"EULA": "true", "MEMORY": "6"}, Adopt: c.Adopt, VolumeSize: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	mc := find(p, "minecraft")
	for k, want := range map[string]string{"EULA": "TRUE", "TYPE": "PAPER", "DIFFICULTY": "normal", "MODE": "survival", "ONLINE_MODE": "true", "ENABLE_RCON": "false",
		"MAX_PLAYERS": "20", "MEMORY": "", "MINECRAFT_ADDRESS": "${{ KILD_TCP_PROXY_DOMAIN }}:${{ KILD_TCP_PROXY_PORT }}"} {
		if mc.Variables[k] != want {
			t.Errorf("minecraft %s = %q, want %q", k, mc.Variables[k], want)
		}
	}
	if mc.Variables["VERSION"] != "latest" && mc.Variables["VERSION"] != "LATEST" {
		t.Errorf("without its source the version falls back: %q", mc.Variables["VERSION"])
	}
	if len(mc.Domains) != 1 || mc.Domains[0].Kind != "tcp" || mc.Domains[0].Port != 25565 {
		t.Errorf("a TCP proxy for 25565: %+v", mc.Domains)
	}
	if mc.Config["memoryLimit"] != int64(6<<30) {
		t.Errorf("memory limit from MEMORY: %v", mc.Config["memoryLimit"])
	}
	if v := find(p, "volume:data"); v == nil || v.Config["sizeBytes"] != int64(10<<30) || len(mc.Mounts) != 1 || mc.Mounts[0].Path != "/data" {
		t.Errorf("world volume: %+v %+v", v, mc.Mounts)
	}
	// The version input's options come from the source that matches the software.
	var version templates.Input
	for _, in := range tp.Inputs {
		if in.Name == "MC_VERSION" {
			version = in
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"project":{"id":"paper"},"versions":{"1.21":["1.21.4","1.21.4-rc-1","1.21"],"26.4":["26.4","26.4-rc-2"],"1.9":["1.9.4"]}}`)
	}))
	defer srv.Close()
	version.Sources = slices.Clone(version.Sources) // not the catalog's
	version.Sources[1].URL = srv.URL                // the Paper source
	f := &templates.Fetcher{}
	o, _ := f.OptionsFor(context.Background(), version, map[string]string{"SERVER_TYPE": "PAPER"}, testPolicy())
	if o.Fallback || strings.Join(o.Options, ",") != "26.4,1.21.4,1.21,1.9.4" {
		t.Errorf("Paper versions: %+v", o)
	}
	o, _ = f.OptionsFor(context.Background(), version, map[string]string{"SERVER_TYPE": "FORGE"}, testPolicy())
	if !o.Fallback || o.Options[0] != "LATEST" || o.Labels["LATEST"] != "Latest release" {
		t.Errorf("no source for FORGE: the fallback: %+v", o)
	}
}

func TestPumpkinTemplate(t *testing.T) {
	c := catalog(t)
	tp := c.Get("pumpkin")
	if tp == nil {
		t.Fatal("no pumpkin template")
	}
	for i, x := range c.List() {
		if x.ID == "minecraft" && c.List()[i+1].ID != "pumpkin" {
			t.Errorf("the gallery shows %s after Minecraft, want pumpkin", c.List()[i+1].ID)
		}
	}
	render := func(values map[string]string) (*templates.Resource, *templates.Plan) {
		t.Helper()
		p, err := templates.Render(tp, templates.RenderInput{Values: values, Adopt: c.Adopt, VolumeSize: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		return find(p, "pumpkin"), p
	}
	r, p := render(nil)
	for k, want := range map[string]string{"MOTD": "A Kild Pumpkin server", "MAX_PLAYERS": "20", "VIEW_DISTANCE": "10", "DIFFICULTY": "normal", "GAMEMODE": "Survival", "ONLINE_MODE": "true",
		"ENABLE_WHITELIST": "false", "TELEMETRY": "false", "MINECRAFT_ADDRESS": "${{ KILD_TCP_PROXY_DOMAIN }}:${{ KILD_TCP_PROXY_PORT }}"} {
		if r.Variables[k] != want {
			t.Errorf("pumpkin %s = %q, want %q", k, r.Variables[k], want)
		}
	}
	if r.Image != "ghcr.io/pumpkin-mc/pumpkin:latest" || r.Config["imageUpdates"] != "auto" || r.Config["memoryLimit"] != int64(2<<30) {
		t.Errorf("new releases arrive by themselves, in 2 GiB: %s %v", r.Image, r.Config)
	}
	if len(r.Domains) != 1 || r.Domains[0].Kind != "tcp" || r.Domains[0].Port != 25565 {
		t.Errorf("a TCP proxy for 25565: %+v", r.Domains)
	}
	if v := find(p, "volume:data"); v == nil || len(r.Mounts) != 1 || r.Mounts[0].Path != "/pumpkin" {
		t.Errorf("world volume: %+v %+v", v, r.Mounts)
	}

	motd := "He said \"hi\" \\ C:\\new # no comment $(id) `id` ''' \"\"\"\n[networking.java]\nmax_players = 1 é 🎃"
	r, _ = render(map[string]string{"VERSION": "0.3.1", "AUTO_UPDATE": "false", "MEMORY": "3", "MOTD": motd, "GAMEMODE": "Creative", "MAX_PLAYERS": "7", "WHITELIST_ON": "true", "WHITELIST": "Notch"})
	if r.Image != "ghcr.io/pumpkin-mc/pumpkin:0.3.1" || r.Config["imageUpdates"] != "default" || r.Config["memoryLimit"] != int64(3<<30) || r.Variables["WHITELIST"] != "Notch" {
		t.Errorf("chosen values: %s %v %v", r.Image, r.Config, r.Variables)
	}

	// The start command's awk program, on a file as the server writes it (with a multi-line message) and a hand edit.
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Skip("awk is not installed")
	}
	command, _ := r.Config["startCommand"].(string)
	_, prog, _ := strings.Cut(command, "awk '")
	prog, _, ok := strings.Cut(prog, "' pumpkin.toml >")
	if !ok {
		t.Fatalf("no awk program in the start command:\n%s", command)
	}
	script := filepath.Join(t.TempDir(), "config.awk") // a file: Windows drops backslashes from arguments
	if err := os.WriteFile(script, []byte(prog), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(file string) (string, error) {
		cmd := exec.Command(awk, "-f", script)
		cmd.Stdin = strings.NewReader(file)
		cmd.Env = os.Environ()
		for k, v := range r.Variables {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		out, err := cmd.Output()
		return string(out), err
	}
	file := "seed = \"42\"\ndefault_gamemode = \"Survival\"\nwhite_list = false\nspawn_protection = 3\n\n[networking.java]\nonline_mode = true\nmax_players = 1000\nview_distance = 16\n" +
		"motd = \"\"\"\nold\nmax_players = 5\"\"\"\n\n[networking.bedrock]\nmax_players = 1000\n\n[telemetry]\nenabled = true\n"
	out, err := run(file)
	if err != nil {
		t.Fatal(err)
	}
	type edition struct {
		Motd        string `toml:"motd"`
		MaxPlayers  int    `toml:"max_players"`
		View        int    `toml:"view_distance"`
		CheckOnline bool   `toml:"online_mode"`
	}
	var got struct {
		Seed       string `toml:"seed"`
		Gamemode   string `toml:"default_gamemode"`
		Whitelist  bool   `toml:"white_list"`
		Spawn      int    `toml:"spawn_protection"`
		Networking struct {
			Java    edition `toml:"java"`
			Bedrock edition `toml:"bedrock"`
		} `toml:"networking"`
		Telemetry struct {
			Enabled bool `toml:"enabled"`
		} `toml:"telemetry"`
	}
	if err := toml.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v in\n%s", err, out)
	}
	if want := (edition{motd, 7, 10, true}); got.Networking.Java != want {
		t.Errorf("[networking.java] = %+v, want %+v", got.Networking.Java, want)
	}
	if got.Gamemode != "Creative" || !got.Whitelist || got.Telemetry.Enabled {
		t.Errorf("the template's values: %+v", got)
	}
	if got.Seed != "42" || got.Spawn != 3 || got.Networking.Bedrock.MaxPlayers != 1000 {
		t.Errorf("an empty variable and every other key keep the file's value: %+v", got)
	}
	// A version that renamed the key must not open a server that is meant to be closed.
	if _, err := run(strings.Replace(file, "white_list", "allow_list", 1)); err == nil {
		t.Error("the whitelist could not be turned on, and the server starts anyway")
	}
}

func testPolicy() templates.FetchPolicy {
	return templates.FetchPolicy{Trusted: true, AllowPrivate: true, AllowHTTP: true, Timeout: 2 * time.Second, MaxBytes: 1 << 20, TTL: time.Minute, ErrorTTL: time.Minute, MaxOptions: 100}
}

func TestSources(t *testing.T) {
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/mojang", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("User-Agent") != "Kild/test" {
			t.Errorf("User-Agent %q", r.Header.Get("User-Agent"))
		}
		_, _ = fmt.Fprint(w, `{"versions":[{"id":"24w01a","type":"snapshot"},{"id":"1.20.4","type":"release"},{"id":"1.21","type":"release"},{"id":"1.20.4","type":"release"}]}`)
	})
	mux.HandleFunc("/fabric", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `[{"version":"1.21-rc1","stable":false},{"version":"1.21","stable":true},{"version":"1.20","stable":true}]`)
	})
	mux.HandleFunc("/down", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusBadGateway)
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "["+strings.Repeat(`"x",`, 1000)+`"y"]`)
	})
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	})
	mux.HandleFunc("/echo/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `[%q]`, strings.TrimPrefix(r.URL.EscapedPath(), "/echo/"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	ctx := context.Background()
	pol := testPolicy()
	pol.UserAgent = "Kild/test"
	in := func(src templates.Source) templates.Input {
		return templates.Input{Name: "V", Sources: []templates.Source{src}, Fallback: []string{"fallback"}}
	}
	f := &templates.Fetcher{}

	mojang := in(templates.Source{URL: srv.URL + "/mojang", Path: "versions", Value: "id", Filter: map[string]string{"type": "release"}, Sort: "semver-desc"})
	o, _ := f.OptionsFor(ctx, mojang, nil, pol)
	if strings.Join(o.Options, ",") != "1.21,1.20.4" || o.Fallback || o.FetchedAt.IsZero() {
		t.Errorf("filter, de-duplicate, sort: %+v", o)
	}
	_, _ = f.OptionsFor(ctx, mojang, nil, pol)
	if hits.Load() != 1 {
		t.Errorf("a fresh document is reused: %d fetches", hits.Load())
	}
	o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/fabric", Value: "version", Filter: map[string]string{"stable": "true"}, Limit: 1}), nil, pol)
	if strings.Join(o.Options, ",") != "1.21" {
		t.Errorf("boolean filter and limit: %+v", o)
	}
	// ${INPUT} in the URL is escaped.
	o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/echo/${T}"}), map[string]string{"T": "a b/c"}, pol)
	if len(o.Options) != 1 || o.Options[0] != "a%20b%2Fc" {
		t.Errorf("escaped URL value: %+v", o)
	}

	hits.Store(0)
	down := in(templates.Source{URL: srv.URL + "/down"})
	o, _ = f.OptionsFor(ctx, down, nil, pol)
	if !o.Fallback || o.Options[0] != "fallback" || !strings.Contains(o.Reason, "502") {
		t.Errorf("a failing source falls back with its reason: %+v", o)
	}
	_, _ = f.OptionsFor(ctx, down, nil, pol)
	if hits.Load() != 1 {
		t.Errorf("a failure is remembered for error_ttl: %d fetches", hits.Load())
	}
	small := pol
	small.MaxBytes = 100
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/big"}), nil, small); !o.Fallback || !strings.Contains(o.Reason, "max_bytes") {
		t.Errorf("size cap: %+v", o)
	}

	// The trust boundary: private addresses, plain http, hosts not allowed, redirects.
	strict := pol
	strict.AllowPrivate, strict.AllowHTTP = false, true
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/fabric?x=1", Value: "version"}), nil, strict); !o.Fallback || !strings.Contains(o.Reason, "allow_private") {
		t.Errorf("127.0.0.1 must be refused at connect time: %+v", o)
	}
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: "http://[64:ff9b::a00:5%25eth0]/fabric"}), nil, strict); !o.Fallback || !strings.Contains(o.Reason, "allow_private") {
		t.Errorf("10.0.0.5 through NAT64, with a zone: %+v", o)
	}
	strict.AllowHTTP = false
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/fabric?x=2", Value: "version"}), nil, strict); !o.Fallback || !strings.Contains(o.Reason, "https") {
		t.Errorf("plain http must be refused: %+v", o)
	}
	untrusted := pol
	untrusted.Trusted = false
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/fabric?x=3", Value: "version"}), nil, untrusted); !o.Fallback || !strings.Contains(o.Reason, "allowed_hosts") {
		t.Errorf("an imported template may only fetch allowed hosts: %+v", o)
	}
	untrusted.AllowedHosts = []string{"127.0.0.1"}
	if o, _ = f.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/fabric?x=4", Value: "version"}), nil, untrusted); o.Fallback {
		t.Errorf("an allowed host: %+v", o)
	}
	// Every redirect is checked again: here its target isn't an allowed host.
	f2 := &templates.Fetcher{}
	o, _ = f2.OptionsFor(ctx, in(templates.Source{URL: srv.URL + "/redirect"}), nil, untrusted)
	if !o.Fallback || !strings.Contains(o.Reason, "169.254.169.254") {
		t.Errorf("a redirect to the metadata address must be refused: %+v", o)
	}
}

// Ghost + MySQL (templates/ghost.yaml): the variables Ghost connects with
// point at the adopted MySQL's exports, Ghost waits for MySQL to be healthy
// (its ready check comes with the adopted image), and gets a domain so url
// resolves. A clash renames mysql and the references follow.
func TestGhostTemplate(t *testing.T) {
	c := catalog(t)
	for _, taken := range [][]string{nil, {"mysql"}} {
		p, err := templates.Render(c.Get("ghost"), templates.RenderInput{Adopt: c.Adopt, Taken: taken, VolumeSize: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		ghost, mysql := find(p, "ghost"), find(p, "mysql")
		db := "mysql"
		if taken != nil {
			db = "mysql-2"
		}
		if mysql.Name != db || mysql.Kind != "database" || mysql.Meta == nil || mysql.Meta.Engine != "mysql" {
			t.Fatalf("adopted mysql: %+v", mysql)
		}
		for k, want := range map[string]string{
			"url": "https://${{ KILD_PUBLIC_DOMAIN }}", "database__client": "mysql",
			"database__connection__host":     "${{ " + db + ".MYSQLHOST }}",
			"database__connection__port":     "${{ " + db + ".MYSQLPORT }}",
			"database__connection__user":     "${{ " + db + ".MYSQLUSER }}",
			"database__connection__password": "${{ " + db + ".MYSQLPASSWORD }}",
			"database__connection__database": "${{ " + db + ".MYSQLDATABASE }}",
			"PORT":                           "2368",
		} {
			if ghost.Variables[k] != want {
				t.Errorf("taken %v: ghost %s = %q, want %q", taken, k, ghost.Variables[k], want)
			}
		}
		for k, want := range map[string]string{"MYSQLHOST": "${{ KILD_PRIVATE_DOMAIN }}", "MYSQLPORT": "3306", "MYSQLUSER": "root",
			"MYSQLPASSWORD": "${{ MYSQL_ROOT_PASSWORD }}", "MYSQLDATABASE": "${{ MYSQL_DATABASE }}", "MYSQL_ROOT_PASSWORD": "${{ secret(32) }}", "MYSQL_DATABASE": "app"} {
			if mysql.Variables[k] != want {
				t.Errorf("mysql %s = %q, want %q", k, mysql.Variables[k], want)
			}
		}
		if cmd, _ := mysql.Config["healthcheckCommand"].(string); !strings.Contains(cmd, "mysqladmin ping -h 127.0.0.1") || !strings.Contains(cmd, `"$MYSQL_ROOT_PASSWORD"`) {
			t.Errorf("mysql's ready check (from templates/mysql.yaml): %q", cmd)
		}
		if ghost.Conditions["mysql"] != "healthy" {
			t.Errorf("ghost waits for mysql to be healthy: %v", ghost.Conditions)
		}
		if len(ghost.Domains) != 1 || ghost.Domains[0].Kind != "http" || ghost.Domains[0].Port != 2368 {
			t.Errorf("ghost's domain: %+v", ghost.Domains)
		}
		if ghost.Image != "ghost:6" || len(ghost.Mounts) != 1 || ghost.Mounts[0].Path != "/var/lib/ghost/content" {
			t.Errorf("ghost image and content volume: %s %+v", ghost.Image, ghost.Mounts)
		}
	}
}

func TestGitBuildContext(t *testing.T) {
	for in, want := range map[string]templates.GitBuild{
		"https://github.com/org/repo.git":                  {Repo: "github.com/org/repo"},
		"https://github.com/org/repo.git#main:apps/web":    {Repo: "github.com/org/repo", Ref: "main", Dir: "apps/web"},
		"https://github.com/org/repo#v1.2.3":               {Repo: "github.com/org/repo", Ref: "refs/tags/v1.2.3"},
		"https://git.example.com/team/app.git#0a1b2c3d":    {Repo: "git.example.com/team/app", Ref: "0a1b2c3d"},
		"https://user:tok@gitlab.com/g/sub/p.git#dev:../x": {Repo: "gitlab.com/g/sub/p", Ref: "dev", Dir: "x"},
		"git@github.com:org/repo.git#refs/pull/1/head":     {Repo: "github.com/org/repo", Ref: "refs/pull/1/head"},
		"ssh://git@git.example.com:2222/org/repo.git":      {Repo: "git.example.com/org/repo"},
		"git://github.com/org/repo":                        {Repo: "github.com/org/repo"},
		"github.com/org/repo#:sub":                         {Repo: "github.com/org/repo", Dir: "sub"},
	} {
		got, ok := templates.ParseGitContext(in)
		if !ok || got != want {
			t.Errorf("%s: %+v %v, want %+v", in, got, ok, want)
		}
	}
	for _, in := range []string{".", "./app", "../x", "https://example.com/context.tar.gz", "https://github.com/org", "#main:", "app#x"} {
		if g, ok := templates.ParseGitContext(in); ok {
			t.Errorf("%s: read as git: %+v", in, g)
		}
	}

	src := `services:
  api:
    image: ignored/name
    build:
      context: https://github.com/org/repo.git#release:services/api
      dockerfile: docker/Prod.Dockerfile
      args: { NODE_VERSION: "22" }
    ports: ["3000"]
  local:
    build: ./local
`
	tp, err := templates.Load([]byte(src), "git")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	api, local := find(p, "api"), find(p, "local")
	if api.Image != "" || api.Git == nil || *api.Git != (templates.GitBuild{Repo: "github.com/org/repo", Ref: "release", Dir: "services/api", Dockerfile: "docker/Prod.Dockerfile"}) {
		t.Fatalf("api builds from git: image %q %+v", api.Image, api.Git)
	}
	if api.Config["rootDirectory"] != "services/api" || api.Config["builder"] != "dockerfile" || api.Config["dockerfilePath"] != "docker/Prod.Dockerfile" || api.Variables["NODE_VERSION"] != "22" {
		t.Errorf("api config and build args: %v %v", api.Config, api.Variables)
	}
	if local.Git != nil {
		t.Errorf("a local context isn't git: %+v", local.Git)
	}
	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{"api builds from github.com/org/repo (ref release, folder services/api)", "install the Kild GitHub App", "image name ignored/name isn't used", "local builds from ./local: give it a repository"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
}

// Compose's build.dockerfile_inline (D72): kept as text, with a git context
// (it replaces the repository's Dockerfile) and without one (an empty context).
func TestDockerfileInline(t *testing.T) {
	src := `services:
  git:
    build:
      context: https://github.com/org/repo.git#main
      dockerfile_inline: |
        FROM alpine
        RUN echo $${HOME}
  bare:
    image: built/name
    build:
      dockerfile_inline: "FROM alpine:3.22\n"
      args: { V: "1" }
`
	tp, err := templates.Load([]byte(src), "inline")
	if err != nil {
		t.Fatal(err)
	}
	p, err := templates.Render(tp, templates.RenderInput{})
	if err != nil {
		t.Fatal(err)
	}
	g, bare := find(p, "git"), find(p, "bare")
	if g.Git == nil || g.Git.Repo != "github.com/org/repo" || g.Config["builder"] != "dockerfile" || g.Config["dockerfileInline"] != "FROM alpine\nRUN echo ${HOME}\n" {
		t.Errorf("git + inline: %+v %v", g.Git, g.Config)
	}
	if bare.Git != nil || bare.Image != "" || bare.Config["dockerfileInline"] != "FROM alpine:3.22\n" || bare.Variables["V"] != "1" {
		t.Errorf("inline without a repository: git %+v image %q config %v vars %v", bare.Git, bare.Image, bare.Config, bare.Variables)
	}
	notes := strings.Join(p.Notes, "\n")
	for _, want := range []string{"bare builds from its inline Dockerfile with no repository", "image name built/name isn't used"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}
	if strings.Contains(notes, "dockerfile_inline isn't supported") {
		t.Errorf("inline is supported now:\n%s", notes)
	}
	_, err = templates.Load([]byte("services:\n  x:\n    build: { dockerfile: Dockerfile, dockerfile_inline: FROM alpine }\n"), "both")
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("dockerfile and dockerfile_inline together: %v", err)
	}
}

func TestBuiltTemplates(t *testing.T) {
	c := catalog(t)
	fallback := func(in templates.Input, _ map[string]string) []string { return in.Fallback } // the API's hook when the source can't be fetched
	p, err := templates.Render(c.Get("pocketbase"), templates.RenderInput{Values: map[string]string{"SUPERUSER_EMAIL": "admin@example.com"}, Adopt: c.Adopt, VolumeSize: 1 << 30, Options: fallback})
	if err != nil {
		t.Fatal(err)
	}
	pb := find(p, "pocketbase")
	if pb.Git != nil || pb.Image != "" || len(pb.Domains) != 1 || pb.Domains[0].Port != 8080 ||
		len(pb.Mounts) != 1 || pb.Mounts[0].Path != "/pb/pb_data" || pb.Config["healthcheckCommand"] == nil {
		t.Errorf("pocketbase: %+v", pb)
	}
	// The guide's Dockerfile, built with no repository, at the fallback version.
	df, _ := pb.Config["dockerfileInline"].(string)
	for _, want := range []string{"FROM alpine:latest", "ARG PB_VERSION=v0.43.1", `v="${PB_VERSION#v}"`, "linux_${TARGETARCH:-amd64}.zip", "serve --http=0.0.0.0:8080", `superuser upsert \"$PB_SUPERUSER_EMAIL\" \"$PB_SUPERUSER_PASSWORD\"`} {
		if !strings.Contains(df, want) {
			t.Errorf("pocketbase Dockerfile lacks %q:\n%s", want, df)
		}
	}
	if pb.Config["builder"] != "dockerfile" {
		t.Errorf("pocketbase builder: %v", pb.Config)
	}

	// PB_VERSION's options: PocketBase's release server answers PocketBase records API JSON (a copy of its shape).
	var version templates.Input
	for _, in := range c.Get("pocketbase").Inputs {
		if in.Name == "PB_VERSION" {
			version = in
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"items":[{"draft":false,"tag":"v0.22.59"},{"draft":false,"tag":"v0.42.1"},{"tag":"v0.43.1","draft":false},{"tag":"v0.1.0-rc.1","draft":false}],"page":1,"perPage":200}`)
	}))
	defer srv.Close()
	version.Sources = slices.Clone(version.Sources) // not the catalog's
	version.Sources[0].URL = srv.URL
	if o, _ := (&templates.Fetcher{}).OptionsFor(context.Background(), version, nil, testPolicy()); o.Fallback || strings.Join(o.Options, ",") != "v0.43.1,v0.42.1,v0.22.59" {
		t.Errorf("pocketbase versions: %+v", o)
	}

	strapi := c.Get("strapi")
	if _, err := templates.Render(strapi, templates.RenderInput{Adopt: c.Adopt}); err == nil || !strings.Contains(err.Error(), "Repository") {
		t.Errorf("strapi without a repository: %v", err)
	}
	p, err = templates.Render(strapi, templates.RenderInput{Adopt: c.Adopt, Values: map[string]string{"REPO": "https://github.com/me/cms.git", "FOLDER": "backend"}})
	if err != nil {
		t.Fatal(err)
	}
	s := find(p, "strapi")
	if s.Git == nil || *s.Git != (templates.GitBuild{Repo: "github.com/me/cms", Ref: "main", Dir: "backend"}) || s.Conditions["postgres"] != "healthy" || len(s.Domains) != 1 || s.Domains[0].Port != 1337 {
		t.Errorf("strapi: %+v", s)
	}
	for _, k := range []string{"APP_KEYS", "API_TOKEN_SALT", "ADMIN_JWT_SECRET", "TRANSFER_TOKEN_SALT", "JWT_SECRET", "ENCRYPTION_KEY"} {
		if !strings.Contains(s.Variables[k], "secret(32)") {
			t.Errorf("strapi %s = %q, want a generated secret", k, s.Variables[k])
		}
	}
	if s.Variables["DATABASE_HOST"] != "${{ postgres.PGHOST }}" || s.Variables["DATABASE_CLIENT"] != "postgres" {
		t.Errorf("strapi database: %v", s.Variables)
	}
	if df, _ := s.Config["dockerfileInline"].(string); !strings.Contains(df, "ENV PATH=/opt/node_modules/.bin:$PATH") || !strings.Contains(df, `CMD ["npm", "run", "start"]`) {
		t.Errorf("strapi builds the guide's Dockerfile.prod, with $PATH kept: %q", df)
	}
}
