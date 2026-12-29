package issues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/issues/envelope"
)

// sdkEvent is an event as an SDK sends it.
type sdkEvent struct {
	Platform    string         `json:"platform"`
	Timestamp   any            `json:"timestamp,omitempty"`
	Message     string         `json:"message,omitempty"`
	Release     string         `json:"release,omitempty"`
	ServerName  string         `json:"server_name,omitempty"`
	Fingerprint []string       `json:"fingerprint,omitempty"`
	Exception   []sdkError     `json:"exception,omitempty"`
	Breadcrumbs []any          `json:"breadcrumbs,omitempty"`
	Tags        map[string]any `json:"tags,omitempty"`
	Request     map[string]any `json:"request,omitempty"`
	Contexts    map[string]any `json:"contexts,omitempty"`
	Debug       map[string]any `json:"debug_meta,omitempty"`
}

type sdkError struct {
	Type  string `json:"type"`
	Value string `json:"value"`
	Stack struct {
		Frames []sdkFrame `json:"frames"`
	} `json:"stacktrace"`
}

type sdkFrame struct {
	File  string `json:"filename"`
	Fn    string `json:"function"`
	Line  int    `json:"lineno"`
	Col   int    `json:"colno"`
	InApp bool   `json:"in_app"`
}

func thrown(typ, msg string, frames ...sdkFrame) sdkError {
	e := sdkError{Type: typ, Value: msg}
	slices.Reverse(frames) // given newest first
	e.Stack.Frames = frames
	return e
}

const page = "https://shop.example.com/cart?email=ada@example.com#top"

func inPage(e sdkError) sdkEvent {
	return sdkEvent{Platform: "javascript", Exception: []sdkError{e}, Request: map[string]any{"url": page}}
}

// send is an SDK. It returns what the queue said.
func (h *harness) send(v any) error {
	h.t.Helper()
	b, ok := v.([]byte)
	if !ok {
		b, _ = json.Marshal(v)
	}
	ev, err := envelope.Parse(b, h.s.SDKLimits())
	if err != nil {
		h.t.Fatal(err)
	}
	h.seq++
	return h.s.SDK(h.svc, ev, h.clock, "DE")
}

func (h *harness) sent(v any) {
	h.t.Helper()
	if err := h.send(v); err != nil {
		h.t.Fatal(err)
	}
}

// built has the source maps of a deployment read, as after it went live.
func (h *harness) built(dep string, maps map[string]string) {
	h.t.Helper()
	if h.maps == nil {
		h.maps = map[string]map[string]string{}
	}
	h.maps[dep] = maps
	h.s.Deployed(h.svc, dep)
	h.s.readMaps(context.Background())
	list, read, note, err := h.s.MapsOf(context.Background(), proj, h.svc, dep)
	if err != nil || !read || note != "" || len(list) != len(maps) {
		h.t.Fatal(list, read, note, err)
	}
}

// recordedSDK is the event of a recording that is not packed.
func recordedSDK(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("envelope", "testdata", "recorded", name+".body"))
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.Read(b, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	return env.Event
}

func recordedMap(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("envelope", "testdata", "recorded", "index-CTMaL58O.js.map"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRecordedInTheBrowser: what a Vite build with the current browser SDK sends shows the line of TypeScript.
func TestRecordedInTheBrowser(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	dep := h.deploy("dep_1")
	h.built(dep, map[string]string{"/app/dist/assets/index-CTMaL58O.js": recordedMap(t)})
	h.sent(recordedSDK(t, "browser-1"))
	i := h.one()
	if i.Kind != KindSDK || i.Type != "TypeError" || i.File != "src/cart.ts" || i.Line != 6 || i.Language != "javascript" || i.FirstDep != dep {
		t.Fatal(dump(i))
	}
	r := h.events(i.ID)[0].Report
	f := r.Trace.Exceptions[0].Frames
	if len(f) != 3 || f[2].NoMap != "missing" || f[0].Built != "/assets/index-CTMaL58O.js:1:1048" || !strings.Contains(strings.Join(f[0].Code, "\n"), "item.price!.amount") || f[0].Code[6-f[0].CodeLine] != "    sum += item.price!.amount // the one that has no price throws" ||
		f[1].Built != "/assets/index-CTMaL58O.js:1:1064" || !f[0].App {
		t.Fatal(dump(r))
	}
	if !r.FromBrowser || r.Browser != "Chrome 161" || r.OS != "Linux" || r.Country != "DE" || r.Page != "http://localhost:4179/" || r.SDK != "sentry.javascript.browser 11.29.0" || len(r.Breadcrumbs) != 3 || r.Breadcrumbs[0].URL != "/api/cart" {
		t.Fatal(dump(r))
	}
}

// TestNamesOfCalls: a build renames functions, and where one is called the map has its real name.
func TestNamesOfCalls(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	h.built(h.deploy("dep_1"), map[string]string{"/app/dist/a.js": `{"version":3,"sources":["a.ts"],"names":["pay"],"mappings":"AAAA,UAGAA"}`})
	h.sent(inPage(thrown("Error", "x", sdkFrame{"https://shop.example.com/a.js", "t", 1, 5, true}, sdkFrame{"https://shop.example.com/a.js", "e", 1, 15, true})))
	f := h.events(h.one().ID)[0].Report.Trace.Exceptions[0].Frames
	if f[0].Function != "pay" || f[0].Line != 1 || f[1].Function != "" || f[1].Line != 4 {
		t.Fatal(dump(f))
	}
}

// TestSdkFloodKeepsLogs: the key is in every page, so somebody floods it. The logs' errors are found, listed,
// kept and told as if nothing was.
func TestSdkFloodKeepsLogs(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.max": 100, "issues.sdk.max": 40, "issues.new.max_per_hour": 30, "issues.alerts.max_per_hour": 5})
	h.sdk = true
	flood := func(from int) (busy int) {
		for i := range 700 {
			if h.send(inPage(thrown("Kind"+letters(from+i)+"Error", "x", sdkFrame{"https://shop.example.com/a.js", "f" + letters(i), 1, 1, true}))) != nil {
				busy++
			}
		}
		return busy
	}
	for hour := range 4 {
		if busy := flood(hour * 700); busy != 200 { // a quarter of the queue is what one service gets
			t.Fatalf("%d were turned away", busy)
		}
		h.print("", fmt.Sprintf("ERROR Printed%s went wrong", letters(hour)))
		h.pass(6 * time.Second)
		h.pass(time.Hour)
	}
	h.print("", jsTrace)
	flood(5000)
	l := h.list(Filter{})
	logs, sdks, others := 0, 0, 0
	for _, i := range l {
		switch {
		case i.Other:
			others++
			if i.Kind != KindSDK {
				t.Fatal("the logs' errors went into Other:", dump(i))
			}
		case i.Kind == KindLog:
			logs++
		default:
			sdks++
		}
	}
	if logs != 5 || others != 1 || sdks == 0 || sdks > 40 {
		t.Fatalf("%d of the logs, %d of SDKs, %d others", logs, sdks, others)
	}
	told := 0
	for _, a := range h.alerts {
		if a.Issues[0].Kind == KindLog {
			told++
		}
	}
	if told != 5 {
		t.Fatalf("%d of the logs' errors were told: %s", told, dump(h.alerts))
	}
	// And the other way: a project full of errors from the logs still takes some of an SDK, without removing one.
	h = newHarness(t, map[string]any{"issues.max": 100, "issues.new.max_per_hour": 1000})
	h.sdk = true
	for i := range 99 {
		h.print("", fmt.Sprintf("ERROR Printed%s went wrong", letters(i)))
	}
	h.pass(6 * time.Second)
	flood(0)
	logs = 0
	for _, i := range h.list(Filter{}) {
		if i.Kind == KindLog {
			logs++
		}
	}
	if logs != 99 {
		t.Fatalf("%d of 99 errors of the logs are left", logs)
	}
}

// TestSdkQueueIsFair: a flood of one service neither holds up nor pushes out another's.
func TestSdkQueueIsFair(t *testing.T) {
	t.Parallel()
	q := newSDKQueue()
	item := func(s string) *sdkItem { return &sdkItem{Line: Line{Resource: s}, size: 100} }
	for range 100 {
		q.push(item("a"), 100, 1<<20)
	}
	if q.n != 25 || !q.push(item("b"), 100, 1<<20) || q.push(item("c"), 100, 100) {
		t.Fatal(q.n)
	}
	every := func(*sdkItem) bool { return true }
	if a, b := q.due(every), q.due(every); a.Resource == b.Resource {
		t.Fatal("b waits behind all of a")
	}
	for it := q.due(every); it != nil; it = q.due(every) {
		q.hand(it)
	}
	if q.done(1000); q.n != 2 || q.bytes != 200 || len(q.by) != 0 || len(q.order) != 0 { // the two taken above
		t.Fatal(q.n, q.bytes, q.order)
	}
}

// TestFullFileCountsOnly: past issues.sdk.max_share of the file, events of SDKs are counted and their text is not kept.
func TestFullFileCountsOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"projdb.file.max_bytes": 1 << 20, "issues.sdk.max_share": 20, "issues.new.max_per_hour": 1000})
	h.sdk = true
	long := strings.Repeat("ab ", 5000)
	for i := range 200 {
		h.sent(inPage(thrown("K"+letters(i)+"Error", long, sdkFrame{"https://shop.example.com/a.js", "f", 1, 1, true})))
		h.pass(6 * time.Second)
	}
	if p := h.s.ProblemOf(proj); p != nil {
		t.Fatal("the file is full:", dump(p))
	}
	n := int64(0)
	for _, i := range h.list(Filter{}) {
		n += i.Count
	}
	h.print("", jsTrace)
	h.pass(6 * time.Second)
	l := h.list(Filter{})
	i := l[slices.IndexFunc(l, func(i *Issue) bool { return i.Kind == KindLog })]
	if n != 200 || len(h.events(i.ID)) != 1 {
		t.Fatal(n, dump(i))
	}
}

// TestCountedOnce: a program prints an error and its SDK sends it.
func TestCountedOnce(t *testing.T) {
	t.Parallel()
	node := func() sdkEvent {
		return sdkEvent{Platform: "node", ServerName: "r1", Exception: []sdkError{thrown("TypeError", "Cannot read properties of undefined (reading 'name')",
			sdkFrame{"/app/dist/index-a1b2c3d4.js", "findUser", 3, 20, true}, sdkFrame{"/app/src/server.js", "handle", 6, 10, true})}}
	}
	for name, first := range map[string]func(h *harness){
		"printed first": func(h *harness) { h.print("dep_1", jsTrace); h.sent(node()) },
		"sent first":    func(h *harness) { h.sent(node()); h.print("dep_1", jsTrace) },
	} {
		h := newHarness(t, nil)
		h.sdk = true
		h.deploy("dep_1")
		first(h)
		i := h.one()
		ev := h.events(i.ID)
		if i.Count != 1 || i.Kind != KindLog || len(ev) != 2 || len(h.alerts) != 1 {
			t.Fatal(name, dump(i), dump(ev))
		}
		k := slices.IndexFunc(ev, func(o Occurrence) bool { return o.Report != nil })
		if k < 0 || ev[k].Deployment != "dep_1" || ev[1-k].Report != nil {
			t.Fatal(name, dump(ev))
		}
		// Twice sent and once printed is two. And later, only sent: it is the same error, and counts.
		h.sent(node())
		h.pass(time.Minute)
		if i = h.one(); i.Count != 2 {
			t.Fatal(name, "sent alone:", dump(i))
		}
		// Two at a time are two.
		h.print("dep_1", jsTrace)
		h.print("dep_1", jsTrace)
		h.sent(node())
		h.sent(node())
		if i = h.one(); i.Count != 4 {
			t.Fatal(name, "two at once:", dump(i))
		}
		// A visitor who sends the same words is not the server.
		e := inPage(node().Exception[0])
		h.print("dep_1", jsTrace)
		h.sent(e)
		h.pass(6 * time.Second)
		n := int64(0)
		for _, i := range h.list(Filter{}) {
			n += i.Count
		}
		if n != 6 {
			t.Fatal(name, "with a browser's:", n)
		}
	}

	// Go's log names no type and the SDK does; a trace id is enough where the words differ.
	h := newHarness(t, nil)
	h.sdk = true
	h.print("", "panic: runtime error: invalid memory address or nil pointer dereference\n[signal SIGSEGV: segmentation violation]\n\ngoroutine 1 [running]:\nmain.crash(...)\n\t/app/main.go:15\nmain.main()\n\t/app/main.go:24 +0x1d\nexit status 2")
	h.sent(recordedSDK(t, "go-2"))
	if i := h.one(); i.Count != 1 {
		t.Fatal(dump(i))
	}
	h = newHarness(t, nil)
	h.sdk = true
	h.line(Line{Text: "ValueError: something else", TraceID: "4bf92f3577b34da6a3ce929d0e0e4736"})
	e := sdkEvent{Platform: "python", Exception: []sdkError{thrown("ValueError", "cart 7 has no total")}, Contexts: map[string]any{"trace": map[string]any{"trace_id": "4bf92f3577b34da6a3ce929d0e0e4736"}}}
	h.sent(e)
	if i := h.one(); i.Count != 1 {
		t.Fatal(dump(i))
	}
	// Without a service that takes them, the logs remember nothing.
	h.sdk = false
	h.line(Line{Text: "ValueError: something else"})
	h.pass(time.Minute)
	if len(h.s.twins) != 0 {
		t.Fatal(h.s.twins)
	}
}

const (
	oldMap = `{"version":3,"sources":["src/old.ts"],"sourcesContent":["const a = 1\nexport function pay() {\n  throw new Error()\n}"],"names":[],"mappings":"AAEE"}`
	newMap = `{"version":3,"sources":["src/new.ts"],"sourcesContent":["const a = 1\nexport function pay() {\n  throw new Error()\n}"],"names":[],"mappings":"AACE"}`
)

// TestOldPageOldMap: a page that was opened before the last deploy runs the code of then.
func TestOldPageOldMap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	first, second := h.deploy("dep_1"), h.deploy("dep_2")
	h.built(first, map[string]string{"/app/dist/assets/index-aaaa1111.js": oldMap, "/app/dist/steady.js": oldMap})
	h.clock = h.clock.Add(time.Hour)
	h.built(second, map[string]string{"/app/dist/assets/index-bbbb2222.js": newMap, "/app/dist/steady.js": newMap})
	h.live = Live{Deployment: second, Since: h.clock}
	h.clock = h.clock.Add(time.Hour)
	at := func(file string) sdkEvent {
		return inPage(thrown("Error", "in "+file, sdkFrame{"https://shop.example.com/" + file, "o", 1, 9, true}))
	}
	where := func(e sdkEvent) (string, string) {
		t.Helper()
		h.sent(e)
		h.pass(6 * time.Second)
		for _, i := range h.list(Filter{}) {
			if strings.Contains(i.Message, e.Exception[0].Value) {
				o := h.events(i.ID)[0]
				return o.Deployment, o.Report.Trace.Exceptions[0].Frames[0].File
			}
		}
		t.Fatal("not listed")
		return "", ""
	}
	if dep, file := where(at("assets/index-aaaa1111.js")); dep != first || file != "src/old.ts" {
		t.Fatal("the old page:", dep, file)
	}
	if dep, file := where(at("assets/index-bbbb2222.js")); dep != second || file != "src/new.ts" {
		t.Fatal("the new page:", dep, file)
	}
	// A name without a hash is in both: the newest that was live by then.
	if dep, file := where(at("steady.js")); dep != second || file != "src/new.ts" {
		t.Fatal("a steady name:", dep, file)
	}
	early := at("steady.js")
	early.Exception[0].Value, early.Timestamp = "early", h.clock.Add(-90*time.Minute).Unix()
	if dep, file := where(early); dep != first || file != "src/old.ts" {
		t.Fatal("before the second went live:", dep, file)
	}
	// The app says which deployment it is of (release), and then that counts.
	said := at("steady.js")
	said.Exception[0].Value, said.Release = "said", first
	if dep, file := where(said); dep != first || file != "src/old.ts" {
		t.Fatal("a named deployment:", dep, file)
	}
	// A Debug ID beats every name.
	const id = "11111111-2222-3333-4444-555555555555"
	if _, err := h.s.AddMap(context.Background(), svc, first, "/other/name.js", []byte(strings.Replace(oldMap, "{", `{"debugId":"`+id+`",`, 1))); err != nil {
		t.Fatal(err)
	}
	ided := at("steady.js")
	ided.Exception[0].Value = "by id"
	ided.Debug = map[string]any{"images": []any{map[string]any{"type": "sourcemap", "code_file": "https://shop.example.com/steady.js", "debug_id": id}}}
	if _, file := where(ided); file != "src/old.ts" {
		t.Fatal("a Debug ID:", file)
	}
	// Without a map it says why.
	for file, why := range map[string]string{"https://shop.example.com/assets/gone-cccc3333.js": "missing", "https://cdn.example.net/lib-dddd4444.js": "elsewhere"} {
		h.sent(inPage(thrown("Error", why, sdkFrame{file, "o", 1, 9, true})))
		h.pass(6 * time.Second)
		l := h.list(Filter{Search: why})
		if len(l) != 1 || h.events(l[0].ID)[0].Report.Trace.Exceptions[0].Frames[0].NoMap != why {
			t.Fatal(why, dump(l))
		}
	}
}

// TestSourceMapsGo: they are the owner's code, so nothing of them stays behind.
func TestSourceMapsGo(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.sourcemaps.keep": 2})
	h.sdk = true
	files := func() (n int) {
		_ = filepath.WalkDir(filepath.Join(h.dir, "sourcemaps"), func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				n++
				old := time.Now().Add(-2 * time.Hour) // the sweep leaves fresh ones to an upload under way
				_ = os.Chtimes(p, old, old)
			}
			return nil
		})
		return n
	}
	for i := range 3 {
		h.built(h.deploy(fmt.Sprintf("dep_%d", i)), map[string]string{"/app/dist/a.js": strings.Replace(oldMap, "old.ts", fmt.Sprintf("old%d.ts", i), 1), "/app/dist/same.js": newMap})
	}
	if n := files(); n != 4 {
		t.Fatalf("%d files: the same map is stored once", n)
	}
	ctx := context.Background()
	have := func(dep string) int {
		l, _, _, err := h.s.MapsOf(ctx, proj, svc, dep)
		if err != nil {
			t.Fatal(err)
		}
		return len(l)
	}
	if err := h.s.sweepMaps(ctx, proj); err != nil || have("dep_0") != 0 || have("dep_1") != 2 || files() != 3 {
		t.Fatal(err, have("dep_0"), have("dep_1"), files())
	}
	delete(h.deps, "dep_1") // the deployment was removed
	if err := h.s.sweepMaps(ctx, proj); err != nil || have("dep_1") != 0 || have("dep_2") != 2 || files() != 2 {
		t.Fatal(err, have("dep_1"), have("dep_2"), files())
	}
	if err := h.s.DeleteService(ctx, proj, svc); err != nil || have("dep_2") != 0 || files() != 0 {
		t.Fatal(err, files())
	}
	h.built(h.deploy("dep_4"), map[string]string{"/app/dist/a.js": oldMap})
	if err := h.s.DeleteProject(ctx, proj); err != nil || files() != 0 {
		t.Fatal(err, files())
	}
}

// TestUploadedSourceMap: what may be uploaded, and how much of it.
func TestUploadedSourceMap(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.sourcemaps.max_files": 10})
	h.sdk = true
	h.deploy("dep_1")
	ctx := context.Background()
	add := func(name, m string) (*SourceMap, error) { return h.s.AddMap(ctx, svc, "dep_1", name, []byte(m)) }
	for _, name := range []string{"assets/a.js.map", `\assets\a.js`, "/../../assets/a.js"} {
		if m, err := add(name, oldMap); err != nil || m.Path != "/assets/a.js" {
			t.Fatal(name, m, err)
		}
	}
	for name, m := range map[string]string{"": oldMap, "/index.html": oldMap, "/a.js": "no map", "/b.js": "{}", "/c\x00.js": oldMap} {
		if _, err := add(name, m); err == nil {
			t.Fatalf("%q was taken", name)
		}
	}
	const own = "/app/dist/a.js"
	if _, err := add(own, newMap); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		if _, err := add(fmt.Sprintf("/n%d.js", i), newMap); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := add("/one-too-many.js", newMap); err == nil || !strings.Contains(err.Error(), "issues.sourcemaps.max_files") {
		t.Fatal(err)
	}
	if _, err := add("/assets/a.js", newMap); err != nil { // replacing one is not one more
		t.Fatal(err)
	}
	// An uploaded one stays when the deployment's own are read afterwards.
	h.maps = map[string]map[string]string{"dep_1": {own: oldMap + strings.Repeat(" ", 100)}}
	h.s.Deployed(svc, "dep_1")
	h.s.readMaps(ctx)
	if l, _, _, _ := h.s.MapsOf(ctx, proj, svc, "dep_1"); len(l) != 10 || l[0].Path != own || l[0].Bytes != int64(len(newMap)) {
		t.Fatal(dump(l))
	}
}

// TestBrowserNoise: what a site can do nothing about is one quiet entry.
func TestBrowserNoise(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	for i := range 200 {
		h.sent(inPage(thrown("TypeError", "ext "+letters(i), sdkFrame{"chrome-extension://" + letters(i) + "/inject.js", "x", 1, 1, true}, sdkFrame{"https://shop.example.com/a.js", "y", 1, 1, true})))
	}
	h.sent(inPage(thrown("Error", "Script error.")))
	h.sent(inPage(thrown("ReferenceError", "x", sdkFrame{"safari-web-extension://1234/a.js", "x", 1, 1, true})))
	if l := h.list(Filter{}); len(l) != 1 || l[0].Kind != KindNoise || l[0].Status != Ignored || l[0].Count != 202 || l[0].Message != NoiseTitle {
		t.Fatal(dump(l))
	}
	if len(h.alerts) != 0 {
		t.Fatal(dump(h.alerts))
	}
	// An error of the page that an extension only passed on is one of the page.
	h.sent(inPage(thrown("TypeError", "mine", sdkFrame{"https://shop.example.com/a.js", "y", 1, 1, true}, sdkFrame{"chrome-extension://abc/inject.js", "x", 1, 1, true})))
	if l := h.list(Filter{}); len(l) != 2 || len(h.alerts) != 1 {
		t.Fatal(dump(l), dump(h.alerts))
	}
}

// TestBreadcrumbsRedacted: addresses lose what is behind the question mark, and every text goes through the redactor.
func TestBreadcrumbsRedacted(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	e := inPage(thrown("Error", "login with hunter2 failed at https://api.example.com/login?token=t0ken#frag", sdkFrame{"https://ada:pa55@shop.example.com/a.js?v=t0ken", "go", 1, 1, true}))
	e.Breadcrumbs = []any{
		map[string]any{"category": "fetch", "data": map[string]any{"url": "https://ada:pa55@api.example.com/me?token=t0ken", "method": "GET", "status_code": 401}},
		map[string]any{"category": "navigation", "data": map[string]any{"from": "/reset?token=t0ken", "to": "/home#t0ken"}},
		map[string]any{"category": "console", "message": "the password is hunter2, see https://x.example.com/?q=t0ken", "data": map[string]any{"arguments": []any{"hunter2"}}},
	}
	e.Tags = map[string]any{"who": "hunter2"}
	e.Request["headers"] = map[string]any{"Cookie": "sid=t0ken", "User-Agent": "Mozilla/5.0 (Windows NT 10.0) Firefox/140.0"}
	e.Request["data"], e.Request["cookies"] = "hunter2", "t0ken"
	h.sent(e)
	i := h.one()
	ev := h.events(i.ID)
	all := dump(i) + dump(ev)
	for _, no := range []string{"hunter2", "t0ken", "pa55", "ada@example.com", "email="} {
		if strings.Contains(all, no) {
			t.Errorf("%q is kept: %s", no, all)
		}
	}
	r := ev[0].Report
	if len(r.Breadcrumbs) != 3 || r.Breadcrumbs[0].URL != "https://api.example.com/me" || r.Breadcrumbs[0].Status != "401" || r.Breadcrumbs[1].From != "/reset" || r.Breadcrumbs[1].To != "/home" ||
		!strings.Contains(r.Breadcrumbs[2].Message, "***") || r.Page != "https://shop.example.com/cart" || r.Browser != "Firefox 140" || r.OS != "Windows" || r.Tags[0].Value != "***" {
		t.Fatal(dump(r))
	}
}

// TestFutureEvent: a phone whose clock is years off.
func TestFutureEvent(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	now := h.clock
	year := 365 * 24 * time.Hour
	for name, c := range map[string]struct {
		at, sent time.Duration
		want     time.Duration
	}{
		"right":                                  {-time.Minute, 0, -time.Minute},
		"in 2031, sent a minute later":           {5 * year, 5*year + time.Minute, -time.Minute},
		"in 1999":                                {-27 * year, -27*year + time.Second, -time.Second},
		"in 2031, and says not when it was sent": {5 * year, -1, 0},
		"older than Kild keeps":                  {-100 * 24 * time.Hour, 0, 0},
	} {
		sent := now.Add(c.sent)
		if c.sent == -1 {
			sent = time.Time{}
		}
		if got := h.s.sdkTime(now.Add(c.at), sent, now); got != now.Add(c.want).UnixMilli() {
			t.Errorf("%s: %v", name, time.UnixMilli(got).Sub(now))
		}
	}
	e := inPage(thrown("Error", "x", sdkFrame{"https://shop.example.com/a.js", "y", 1, 1, true}))
	e.Timestamp = "2031-05-01T10:00:00Z"
	e.Breadcrumbs = []any{map[string]any{"timestamp": "2031-05-01T09:59:58Z", "message": "two seconds before"}, map[string]any{"message": "says not when"}}
	h.sent(e)
	i := h.one()
	if i.LastSeen.After(h.clock) {
		t.Fatal(dump(i))
	}
	// The steps before it are of the same wrong clock.
	kept := h.events(i.ID)[0]
	if b := kept.Report.Breadcrumbs; len(b) != 2 || kept.At.Sub(b[0].At) != 2*time.Second || !b[1].At.IsZero() {
		t.Fatal(kept.At, dump(b))
	}
}

// TestSdkResolve: an error of a page that says nothing about its deployment does not open what was fixed.
func TestSdkResolve(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	first := h.deploy("dep_1")
	h.live = Live{Deployment: first, Since: h.clock.Add(-time.Hour)}
	e := inPage(thrown("Error", "x", sdkFrame{"https://shop.example.com/a.js", "y", 1, 1, true}))
	h.sent(e)
	i := h.one()
	if i.FirstDep != first {
		t.Fatal(dump(i))
	}
	h.change(i.ID, Change{Status: Resolved, Deployment: first, Made: h.deps[first].Made})
	second := h.deploy("dep_2")
	h.live = Live{Deployment: second, Since: h.clock}
	h.sent(e) // just after the switch: it may be of a page of before
	if i = h.list(Filter{})[0]; i.Status != Resolved {
		t.Fatal(dump(i))
	}
	h.pass(time.Hour)
	h.sent(e)
	if i = h.list(Filter{})[0]; i.Status != Open || i.BackDep != second {
		t.Fatal(dump(i))
	}
}

// TestOwnFingerprint: the app says what is the same.
func TestOwnFingerprint(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	for i, print := range [][]string{{"checkout"}, {"checkout"}, {"{{ default }}"}, nil} {
		e := inPage(thrown("K"+letters(i/2*2)+"Error", "x"+letters(i), sdkFrame{"https://shop.example.com/a.js", "f" + letters(i/2*2), 1, 1, true}))
		e.Fingerprint = print
		h.sent(e)
	}
	l := h.list(Filter{})
	if len(l) != 2 || l[0].Count != 2 || l[1].Count != 2 {
		t.Fatal(dump(l))
	}
}

// TestHugeReport: whatever is sent, what is kept has a limit, and is still the error.
func TestHugeReport(t *testing.T) {
	t.Parallel()
	h := newHarness(t, map[string]any{"issues.sdk.details.max_bytes": 8 << 10})
	h.sdk = true
	long := strings.Repeat("é<&", 600)
	var frames []sdkFrame
	for range 100 {
		frames = append(frames, sdkFrame{"https://shop.example.com/" + long, long, 1, 1, true})
	}
	e := inPage(thrown(long, long, frames...))
	for range 100 {
		e.Breadcrumbs = append(e.Breadcrumbs, map[string]any{"message": long, "category": long})
	}
	e.Exception = slices.Repeat(e.Exception, 4)
	h.sent(e)
	i := h.one()
	o := h.events(i.ID)[0]
	if b, _ := json.Marshal(o.Report); o.Report == nil || !o.Report.Cut || len(b) > 24<<10 || len(o.Text) > 17<<10 || len(o.Report.Trace.Exceptions) == 0 {
		t.Fatal(len(b), len(o.Text), dump(i))
	}
}

// TestReaderSurvivesOddEvents: nothing an event holds stops the counting of others.
func TestReaderSurvivesOddEvents(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.sdk = true
	for _, b := range []string{`{"exception":[{"stacktrace":{"frames":[{}]}}],"platform":"javascript"}`, `{"message":"\u0000\u0001"}`,
		`{"platform":"javascript","exception":[{"type":"E","stacktrace":{"frames":[{"filename":"https://","lineno":1,"colno":1},{"filename":"x.js","lineno":2147483647,"colno":2147483647}]}}]}`} {
		if err := h.send([]byte(b)); err != nil {
			t.Fatal(b, err)
		}
	}
	h.print("", jsTrace)
	if l := h.list(Filter{}); !slices.ContainsFunc(l, func(i *Issue) bool { return i.Kind == KindLog }) || len(l) < 2 {
		t.Fatal(dump(l))
	}
	for _, b := range []string{`{"type":"transaction","message":"x"}`, `{}`, `{"exception":[]}`, `{"exception":[{}]}`, `{"exception":{"values":[{"type":"","value":""}]},"fingerprint":[""]}`} {
		if err := h.send([]byte(b)); !errors.Is(err, ErrNoError) {
			t.Fatal(b, err)
		}
	}
}

func TestBuckets(t *testing.T) {
	t.Parallel()
	b, now := NewBuckets(2), time.Now()
	for range 3 {
		if b.Take("a", 1, 3, 1, now) != 0 {
			t.Fatal("less than its burst")
		}
	}
	if d := b.Take("a", 1, 3, 1, now); d != time.Second {
		t.Fatal(d)
	}
	b.Take("b", 1, 1, 1, now)
	if b.Take("c", 1, 1, 1, now) != 0 || b.Take("d", 1, 1, 1, now) == 0 || len(b.by) != 2 { // both share one
		t.Fatal("more keys than there may be")
	}
	if now = now.Add(time.Minute); b.Take("d", 1, 1, 1, now) != 0 || len(b.by) > 2 {
		t.Fatal("no room was made")
	}
	b.Charge("d", 10)
	if d := b.Take("d", 1, 1, 1, now); d < 10*time.Second {
		t.Fatal("what it cost was not taken:", d)
	}
}
