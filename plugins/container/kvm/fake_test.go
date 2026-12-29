package kvm

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/coder/websocket"

	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"
	"github.com/lu2000luk/kild/plugins/container/vmnet"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// An Incus made for these tests from what its source (6.0.6 and 7.0.2) does:
// the same answers, operations, websockets and refusals. What it is asked is
// kept, whole, so that a test can compare every key that was ever sent.

type fakeRequest struct {
	Method, Path string // the path without /1.0, unescaped by nobody
	Body         map[string]any
	Header       http.Header
}

type fakeInstance struct {
	instance
	agent    bool
	ignores  bool // it does not shut down when asked
	lag      int  // so many more answers say that it runs, although it is off
	frozen   bool // its writes are held
	attached bool
	console  chan string // what the machine writes on it
	started  time.Time   // zero: Incus does not say
	log      string      // empty: "earlier line"
	typed    chan string
	kept     map[string]instance // by snapshot: the configuration goes back too
	wasHeld  map[string]bool     // by snapshot
}

type fakeOp struct {
	operation
	done  chan struct{}
	socks map[string]chan *websocket.Conn // by secret
}

type fakeIncus struct {
	t       *testing.T
	address string

	mu         sync.Mutex
	down       bool
	version    string
	driver     string
	warning    string
	pools      []pool
	project    map[string]string // nil: there is none
	instances  map[string]*fakeInstance
	ops        map[string]*fakeOp
	picture    string // of every machine's screen
	n          int
	reqs       []fakeRequest
	listeners  []chan any
	createHold chan struct{} // creating waits for it
	createErr  string
	startErr   string
	patchErr   string
	backupErr  string
	imported   map[string]string // what an archive has in it
	initOut    string            // what cloud-init says in a machine
	noFreeze   bool
	stubs      map[string]bool // instances whose state it cannot read
	lost       map[string]bool // instances that it cannot read by themselves either
	restoreErr string          // putting a snapshot back fails, after the disk was written to
	refuses    string          // putting a snapshot back is not begun
	noLimit    bool            // it cannot limit a project to one image server
	hidden     bool            // the list was made before the instances were
	maxMemory  string          // starting one with this much fails
	hang       string          // paths with this in them get no answer
	starting   bool            // it answers, and is not ready yet
	stopping   bool            // it goes off with the whole server, and takes no changes
	importErr  string          // it takes an archive, and then cannot unpack it
	used, then uint64          // what a copy of a machine's disk takes, and one of its snapshot's
	free       uint64          // in the pool
	reserve    uint64          // of that, only root may fill
	inputs     []string        // of commands, as they ended
	net        *fakeNet
	conns      map[net.Conn]bool
}

const indexJSON = `{"products":{
 "debian:trixie:amd64:cloud":{"aliases":"debian/trixie/cloud,debian/13/cloud","arch":"amd64","os":"Debian","release":"trixie","variant":"cloud","requirements":{},"versions":{"20261219":{"items":{"d":{"ftype":"disk-kvm.img","size":1}}},"20261220":{"items":{"d":{"ftype":"disk-kvm.img","size":300000000},"r":{"ftype":"root.tar.xz","size":5}}}}},
 "debian:trixie:amd64:default":{"aliases":"debian/trixie/default,debian/13/default,debian/trixie,debian/13","arch":"amd64","os":"Debian","release":"trixie","variant":"default","versions":{"1":{"items":{"d":{"ftype":"disk-kvm.img","size":290000000}}}}},
 "alpine:3.23:amd64:cloud":{"aliases":"alpine/3.23/cloud","arch":"amd64","os":"Alpine","release":"3.23","variant":"cloud","requirements":{"secureboot":"false"},"versions":{"1":{"items":{"d":{"ftype":"disk-kvm.img","size":91000000}}}}},
 "almalinux:10:amd64:cloud":{"aliases":"almalinux/10/cloud","arch":"amd64","os":"Almalinux","release":"10","variant":"cloud","requirements":{"cdrom_agent":"true"},"versions":{"1":{"items":{"d":{"ftype":"disk-kvm.img","size":500000000}}}}},
 "debian:trixie:arm64:cloud":{"aliases":"debian/trixie/cloud,debian/13/cloud","arch":"arm64","os":"Debian","release":"trixie","variant":"cloud","versions":{"1":{"items":{"d":{"ftype":"disk-kvm.img","size":1}}}}},
 "devuan:excalibur:amd64:default":{"aliases":"devuan/excalibur","arch":"amd64","os":"Devuan","release":"excalibur","variant":"default","versions":{"1":{"items":{"r":{"ftype":"root.tar.xz","size":5}}}}}}}`

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newFake(t *testing.T) *fakeIncus {
	f := &fakeIncus{t: t, version: "7.0.2", used: 3 * gib, free: 90 * gib, driver: "lxc | qemu", pools: []pool{{Name: "default", Driver: "btrfs"}}, instances: map[string]*fakeInstance{}, ops: map[string]*fakeOp{},
		conns: map[net.Conn]bool{}, imported: map[string]string{keyTemporary: "true", keyImage: "debian/13/cloud", "limits.cpu": "2", "limits.memory": "2147483648", "volatile.uuid": "x", "image.os": "Debian"}}
	f.net = &fakeNet{f: f, taps: map[string]string{}, asked: map[string]bool{}, wires: map[string]*fakeWire{}}
	srv := httptest.NewServer(f)
	f.address = srv.Listener.Addr().String()
	t.Cleanup(srv.Close)
	return f
}

// start gives a component that uses this Incus, and a client of it.
func (f *fakeIncus) start(change map[string]any) (*backend, containerv1connect.ContainerServiceClient) {
	f.t.Helper()
	b := f.backend()
	if err := b.configure(f.t.Context(), config(change)); err != nil {
		f.t.Fatal(err)
	}
	eventually(f.t, "it follows the events", f.followed)
	return b, f.client(b)
}

func config(change map[string]any) []byte {
	c := map[string]any{"project": "kild", "imageRemote": "https://images.linuxcontainers.org", "imageListMinutes": 60, "requestTimeout": 5, "makeTimeout": 1, "processors": 2, "memoryMiB": 2048,
		"diskGiB": 20, "minFreeGiB": 1, "stopTimeout": 1, "startTimeout": 5, "freezeTimeout": 5, "guestTimeout": 5, "statusCache": 0.01, "consoleIdle": 1, "consoleBuffer": 4, "firmwareWait": 1.5, "leaseMinutes": 60, "addressWait": 1000,
		"netnsRoots": []string{"/run/netns"}, "reconcileInterval": 1000, "eventRetry": 0.02, "minStatsMs": 100, "logKiB": 64}
	maps.Copy(c, change)
	raw, _ := json.Marshal(c)
	return raw
}

func (f *fakeIncus) backend() *backend {
	b := newBackend(&sdk.Env{InstanceID: "kvm", StateDir: f.t.TempDir(), Logger: slog.New(slog.DiscardHandler)}, func(ctx context.Context, _ string) (net.Conn, error) {
		f.mu.Lock()
		down := f.down
		f.mu.Unlock()
		if down {
			return nil, &net.OpError{Op: "dial", Net: "unix", Err: syscall.ECONNREFUSED}
		}
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", f.address)
		if err == nil {
			f.mu.Lock()
			f.conns[c] = true
			f.mu.Unlock()
		}
		return c, err
	}, f.net)
	b.arch, b.installed = "amd64", func() error { return nil }
	b.images.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Status: "200 OK", Body: io.NopCloser(strings.NewReader(indexJSON)), Request: r}, nil
	})
	f.t.Cleanup(b.cancel)
	return b
}

func (f *fakeIncus) client(b *backend) containerv1connect.ContainerServiceClient {
	mux := http.NewServeMux()
	mux.Handle(containerv1connect.NewContainerServiceHandler(b))
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	f.t.Cleanup(func() { b.cancel(); srv.CloseClientConnections(); srv.Close() })
	return containerv1connect.NewContainerServiceClient(srv.Client(), srv.URL)
}

// stopAll is a restart of incusd: every connection ends, and machines run on.
func (f *fakeIncus) stopAll() {
	f.mu.Lock()
	f.down = true
	for c := range f.conns {
		_ = c.Close()
	}
	clear(f.conns)
	f.listeners = nil
	f.mu.Unlock()
}

func (f *fakeIncus) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// sent lists the requests that change something.
func (f *fakeIncus) sent(method, path string) []fakeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRequest
	for _, r := range f.reqs {
		if (method == "" && r.Method != "GET" || r.Method == method) && strings.Contains(r.Path, path) {
			out = append(out, r)
		}
	}
	return out
}

// changes are the requests that change something, without the commands that ask a machine about cloud-init.
func (f *fakeIncus) changes() []fakeRequest {
	return slices.DeleteFunc(f.sent("", ""), func(r fakeRequest) bool { return strings.HasSuffix(r.Path, "/exec") })
}

// made are the requests that make an instance.
func (f *fakeIncus) made() []fakeRequest {
	return slices.DeleteFunc(f.sent("POST", ""), func(r fakeRequest) bool { return r.Path != "/instances" })
}

func (f *fakeIncus) add(in instance) *fakeInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in.Type == "" {
		in.Type = typeVM
	}
	if in.StatusCode == 0 {
		in.StatusCode = statusStopped
	}
	if in.Devices == nil {
		in.Devices = map[string]map[string]string{}
	}
	i := &fakeInstance{instance: in, agent: true, console: make(chan string, 64), typed: make(chan string, 64), kept: map[string]instance{}, wasHeld: map[string]bool{}}
	f.instances[in.Name] = i
	return i
}

func (f *fakeIncus) emit(ev any) {
	for _, l := range f.listeners {
		l <- ev
	}
}

func lifecycle(action, name string) any {
	return map[string]any{"type": "lifecycle", "project": "kild", "metadata": map[string]any{"action": action, "source": "/1.0/instances/" + name + "?project=kild"}}
}

func logged(message, name, key, value string) any {
	return map[string]any{"type": "logging", "metadata": map[string]any{"message": message, "level": "warning", "context": map[string]string{"instance": name, "instanceType": typeVM, "project": "kild", key: value}}}
}

func (f *fakeIncus) followed() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.listeners) > 0 }

func (f *fakeIncus) reply(w http.ResponseWriter, v any) {
	raw, _ := json.Marshal(v)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": json.RawMessage(raw)})
}

func (f *fakeIncus) fail(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": code, "error": msg})
}

// op starts an operation. It needs f.mu; work gets it too.
func (f *fakeIncus) op(name, desc string, hold <-chan struct{}, work func(*fakeOp) error) *fakeOp {
	f.n++
	o := &fakeOp{operation: operation{ID: fmt.Sprintf("op-%d", f.n), Desc: desc, StatusCode: 103, CreatedAt: time.Now(), Metadata: map[string]any{}, Resources: map[string][]string{"instances": {"/1.0/instances/" + name}}}, done: make(chan struct{})}
	f.ops[o.ID] = o
	end := func(err error) {
		if o.StatusCode != 103 {
			return
		}
		o.StatusCode = opOK
		if err != nil {
			o.StatusCode, o.Err = opFailed, err.Error()
		}
		close(o.done)
	}
	if hold == nil {
		end(work(o))
		return o
	}
	go func() {
		select {
		case <-hold:
		case <-o.done:
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if o.StatusCode == 103 {
			end(work(o))
		}
	}()
	return o
}

func (f *fakeIncus) async(w http.ResponseWriter, o *fakeOp) {
	raw, _ := json.Marshal(o.operation)
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/" + o.ID, "metadata": json.RawMessage(raw)})
}

func stringMap(v any) map[string]string {
	out := map[string]string{}
	m, _ := v.(map[string]any)
	for k, x := range m {
		out[k], _ = x.(string)
	}
	return out
}

func merge(into map[string]string, from map[string]string) {
	for k, v := range from {
		if v == "" {
			delete(into, k)
		} else {
			into[k] = v
		}
	}
}

func deviceMap(v any) map[string]map[string]string {
	out := map[string]map[string]string{}
	m, _ := v.(map[string]any)
	for k, d := range m {
		out[k] = stringMap(d)
	}
	return out
}

func (f *fakeIncus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/1.0")
	rec := fakeRequest{Method: r.Method, Path: path, Header: r.Header.Clone()}
	raw := r.Header.Get("Content-Type") == "application/octet-stream"
	if !raw && r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&rec.Body)
	}
	seg := strings.Split(strings.Trim(path, "/"), "/")
	f.mu.Lock()
	f.reqs = append(f.reqs, rec)
	f.mu.Unlock()
	f.mu.Lock()
	hangs, starting, stopping, project := f.hang != "" && strings.Contains("/"+path, f.hang), f.starting, f.stopping, f.project
	f.mu.Unlock()
	if hangs {
		<-r.Context().Done()
		return
	}
	if starting { // the check of d.setupChan in cmd/incusd/daemon.go
		f.fail(w, 503, "Daemon is starting up")
		return
	}
	if stopping && r.Method != "GET" { // the check of d.shutdownCtx there
		f.fail(w, 503, "Incus is shutting down")
		return
	}
	if s := seg[0]; (s == "instances" || s == "operations" || s == "events") && r.URL.Query().Get("project") != "kild" {
		f.t.Errorf("%s %s without Kild's project", r.Method, r.URL)
	}
	switch seg[0] {
	case "events":
		if project == nil { // cmd/incusd/events.go looks it up
			f.fail(w, 404, "Project not found")
			return
		}
		f.serveEvents(w, r)
		return
	case "operations":
		f.serveOperation(w, r, seg)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch seg[0] {
	case "":
		extensions := []string{"projects_restricted_image_servers"}
		if f.noLimit {
			extensions = nil
		}
		f.reply(w, map[string]any{"auth": "trusted", "api_extensions": extensions, "environment": map[string]any{"server_version": f.version, "driver": f.driver, "kernel_version": "6.12.0"}})
	case "warnings":
		f.reply(w, []map[string]any{{"type": "Instance type not operational", "last_message": f.warning}})
	case "resources":
		f.reply(w, map[string]any{"memory": map[string]any{"total": 8 << 30}})
	case "storage-pools":
		if len(seg) == 1 {
			f.reply(w, f.pools)
			return
		}
		if len(seg) == 3 { // resources
			f.reply(w, map[string]any{"space": map[string]uint64{"used": 10 * gib, "total": 10*gib + f.free}})
			return
		}
		f.reply(w, f.pools[slices.IndexFunc(f.pools, func(p pool) bool { return p.Name == seg[1] })])
	case "projects":
		switch {
		case r.Method == "POST" || r.Method == "PUT":
			f.project = stringMap(rec.Body["config"])
			f.reply(w, nil)
		case f.project == nil:
			f.fail(w, 404, "Project not found")
		default:
			f.reply(w, map[string]any{"config": f.project})
		}
	case "instances":
		f.serveInstances(w, r, seg, rec.Body, raw)
	default:
		f.fail(w, 404, "not found")
	}
}

func (f *fakeIncus) serveInstances(w http.ResponseWriter, r *http.Request, seg []string, body map[string]any, raw bool) {
	if len(seg) == 1 {
		switch {
		case r.Method == "GET":
			if f.project == nil {
				f.fail(w, 404, "Project not found")
				return
			}
			list := []instance{}
			for _, n := range slices.Sorted(maps.Keys(f.instances)) {
				switch {
				case f.hidden:
				case f.stubs[n]: // resultErrListAppend of cmd/incusd/instances_get.go
					list = append(list, instance{Name: n, Type: typeVM, StatusCode: statusError})
				default:
					list = append(list, f.instances[n].view())
				}
			}
			f.reply(w, list)
		case raw:
			f.serveImport(w, r)
		default:
			f.serveCreate(w, body)
		}
		return
	}
	name, _ := url.PathUnescape(seg[1])
	in := f.instances[name]
	if in == nil {
		f.fail(w, 404, "Instance not found")
		return
	}
	what := strings.Join(seg[2:min(len(seg), 3)], "")
	switch r.Method + " " + what {
	case "GET ":
		if f.lost[name] {
			f.fail(w, 500, "Failed fetching the instance from its server")
			return
		}
		v := in.view()
		if f.stubs[name] {
			if r.URL.Query().Get("recursion") != "" {
				f.fail(w, 500, "Storage pool \"default\" unavailable on this server")
				return
			}
			v.State, v.Snapshots = nil, nil
		}
		f.reply(w, v)
	case "GET console":
		if r.URL.Query().Get("type") == "vga" {
			_, _ = io.WriteString(w, f.picture)
			return
		}
		_, _ = io.WriteString(w, cmp.Or(in.log, "earlier line\r\n"))
	case "PATCH ":
		if f.patchErr != "" {
			f.fail(w, 400, f.patchErr)
			return
		}
		if f.forbids(w, name, stringMap(body["config"])) {
			return
		}
		merge(in.Config, stringMap(body["config"]))
		maps.Copy(in.Devices, deviceMap(body["devices"]))
		f.reply(w, nil)
	case "PUT ":
		s, _ := body["restore"].(string)
		if in.StatusCode == statusError {
			f.t.Error("a disk was put back under a process that may still write to it: Incus does not refuse that")
		}
		if f.refuses != "" {
			f.fail(w, 400, f.refuses)
			return
		}
		f.async(w, f.op(name, "Restoring snapshot", nil, func(*fakeOp) error {
			if f.restoreErr != "" {
				return errors.New(f.restoreErr)
			}
			old := in.kept[s]
			in.Config, in.Devices = maps.Clone(old.Config), maps.Clone(old.Devices)
			return nil
		}))
	case "PUT state":
		f.serveState(w, in, body)
	case "DELETE ":
		f.async(w, f.op(name, "Deleting instance", nil, func(*fakeOp) error {
			if in.StatusCode == statusError {
				f.t.Error("deleted under a process that may still write to it: Incus does not refuse that")
			}
			if in.on() {
				return errors.New("Instance is running")
			}
			delete(f.instances, name)
			f.emit(lifecycle("instance-deleted", name))
			return nil
		}))
	case "POST snapshots":
		s, _ := body["name"].(string)
		f.async(w, f.op(name, "Snapshotting instance", nil, func(*fakeOp) error {
			in.wasHeld[s] = in.frozen
			in.kept[s] = instance{Config: maps.Clone(in.Config), Devices: maps.Clone(in.Devices)}
			in.Snapshots = append(in.Snapshots, instanceSnapshot{Name: s, CreatedAt: time.Now().Add(time.Duration(len(in.Snapshots)) * time.Second), Size: 1000})
			return nil
		}))
	case "DELETE snapshots":
		f.async(w, f.op(name, "Deleting snapshot", nil, func(*fakeOp) error {
			in.Snapshots = slices.DeleteFunc(in.Snapshots, func(s instanceSnapshot) bool { return s.Name == seg[3] })
			return nil
		}))
	case "POST backups":
		f.op(name, "Backing up instance", nil, func(*fakeOp) error {
			if f.backupErr != "" {
				return errors.New(f.backupErr)
			}
			return nil
		})
		w.WriteHeader(200)
		_, _ = w.Write([]byte(strings.Repeat("archive!", 100_000)))
	case "POST exec":
		if !in.agent {
			f.async(w, f.op(name, "Executing command", nil, func(*fakeOp) error { return errors.New("VM agent isn't currently running") }))
			return
		}
		f.serveExec(w, in, body)
	case "POST console":
		if in.attached {
			f.fail(w, 500, "This console is already connected. Force is required to take it over.")
			return
		}
		in.attached = true
		if body["type"] == "vga" {
			f.async(w, f.serveScreen(name, in))
			return
		}
		o := f.sockets(name, "Showing console", []string{"0", "control"}, func(c map[string]*websocket.Conn) int {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				for {
					_, p, err := c["0"].Read(ctx)
					if err != nil {
						cancel()
						return
					}
					in.typed <- string(p)
				}
			}()
			for {
				select {
				case s := <-in.console:
					if s == "\x00end" {
						return 0
					}
					_ = c["0"].Write(ctx, websocket.MessageBinary, []byte(s))
				case <-ctx.Done():
					return 0
				}
			}
		}, func() { in.attached = false })
		f.async(w, o)
	default:
		f.fail(w, 404, "not found: "+r.Method+" "+what)
	}
}

func (in *fakeInstance) view() instance {
	v := in.instance
	v.Config, v.Devices, v.Snapshots = maps.Clone(in.Config), maps.Clone(in.Devices), slices.Clone(in.Snapshots)
	if in.lag > 0 {
		in.lag--
		v.StatusCode = statusRunning
	}
	if v.on() {
		v.State = &instanceState{Pid: 42, Processes: -1, StartedAt: in.started}
		if in.agent {
			v.State.Processes = 30
			v.State.Memory.Usage = 500 << 20
		}
	}
	return v
}

// lowLevel is what a restricted project forbids (isVMLowLevelOptionForbidden in
// internal/server/project/permissions.go).
var lowLevel = regexp.MustCompile(`^(boot\.host_shutdown_.*|limits\.memory\.(hugepages|oom_priority)|raw\..*|security\.selinux\..*)$`)

func (f *fakeIncus) forbids(w http.ResponseWriter, name string, config map[string]string) bool {
	for k := range config {
		if lowLevel.MatchString(k) {
			f.fail(w, 500, fmt.Sprintf("Use of low-level config %q on virtual-machine %q of project \"kild\" is forbidden", k, name))
			return true
		}
	}
	return false
}

func (f *fakeIncus) serveCreate(w http.ResponseWriter, body map[string]any) {
	name, _ := body["name"].(string)
	src, _ := body["source"].(map[string]any)
	if f.instances[name] != nil {
		f.fail(w, 400, fmt.Sprintf("Instance %q already exists", name))
		return
	}
	made := instance{Name: name, Type: typeVM, StatusCode: statusStopped, Config: map[string]string{}, Devices: deviceMap(body["devices"]), CreatedAt: time.Now()}
	desc := "Creating instance"
	if src["type"] == "copy" {
		from, _, _ := strings.Cut(src["source"].(string), "/")
		made.Config = maps.Clone(f.instances[from].Config)
		for n, d := range f.instances[from].Devices { // createFromCopy: also everything that the request does not name
			if made.Devices[n] == nil {
				made.Devices[n] = maps.Clone(d)
			}
		}
	}
	if f.forbids(w, name, stringMap(body["config"])) {
		return
	}
	merge(made.Config, stringMap(body["config"]))
	f.async(w, f.op(name, desc, f.createHold, func(*fakeOp) error {
		if f.createErr != "" {
			return errors.New(f.createErr)
		}
		f.instances[name] = &fakeInstance{instance: made, agent: true, console: make(chan string, 64), typed: make(chan string, 64), kept: map[string]instance{}, wasHeld: map[string]bool{}}
		return nil
	}))
}

func (f *fakeIncus) serveImport(w http.ResponseWriter, r *http.Request) {
	f.mu.Unlock()
	_, err := io.Copy(io.Discard, r.Body)
	f.mu.Lock()
	if err != nil {
		f.fail(w, 500, err.Error())
		return
	}
	name := r.Header.Get("X-Incus-name")
	c, set := maps.Clone(f.imported), map[string]string{}
	for kv := range strings.FieldsSeq(r.Header.Get("X-Incus-config")) {
		k, v, _ := strings.Cut(kv, "=")
		set[k] = v
	}
	if f.forbids(w, name, set) {
		return
	}
	maps.Copy(c, set)
	f.async(w, f.op(name, "Creating instance", nil, func(*fakeOp) error {
		if f.importErr != "" {
			return errors.New(f.importErr)
		}
		m := machine{Handle: tempPrefix + "1", Pool: r.Header.Get("X-Incus-pool"), Disk: 20 * gib}
		f.instances[name] = &fakeInstance{instance: instance{Name: name, Type: typeVM, StatusCode: statusStopped, Config: c, Devices: m.devices(), CreatedAt: time.Now()}, agent: true}
		return nil
	}))
}

func (f *fakeIncus) serveState(w http.ResponseWriter, in *fakeInstance, body map[string]any) {
	f.async(w, f.op(in.Name, "Changing state", nil, func(*fakeOp) error {
		force, _ := body["force"].(bool)
		switch {
		case body["action"] == "start" && in.on():
			return errors.New("The instance is already running") //nolint:staticcheck // Incus' words
		case body["action"] == "start":
			if f.startErr != "" {
				return errors.New(f.startErr)
			}
			if f.maxMemory != "" && in.Config["limits.memory"] == f.maxMemory {
				return errors.New("cannot set up guest memory 'mem0': Cannot allocate memory")
			}
			f.boot(in)
			f.emit(lifecycle("instance-started", in.Name))
		case in.StatusCode == statusError && !force:
			return errors.New("The instance cannot be cleanly shutdown as in Error status") //nolint:staticcheck // Incus' words
		case in.off():
			return errors.New("The instance is already stopped") //nolint:staticcheck // Incus' words
		case in.ignores && !force:
			return errors.New(`Failed shutting down instance, status is "Running": context deadline exceeded`) //nolint:staticcheck // Incus' words
		default:
			f.halt(in)
			f.emit(lifecycle(map[bool]string{true: "instance-stopped", false: "instance-shutdown"}[force], in.Name))
		}
		return nil
	}))
}

func (f *fakeIncus) boot(in *fakeInstance) {
	in.StatusCode, in.LastUsedAt = statusRunning, time.Now()
	f.net.make(in.Devices["eth0"]["host_name"])
}

func (f *fakeIncus) halt(in *fakeInstance) {
	in.StatusCode = statusStopped
	f.net.lose(in.Devices["eth0"]["host_name"])
}

// reboot is a restart from inside: Incus replaces QEMU, and so the tap. The old
// one is in a namespace where Incus does not find it, and stays.
func (f *fakeIncus) reboot(in *fakeInstance) {
	in.LastUsedAt = time.Now()
	f.net.make(in.Devices["eth0"]["host_name"])
}

// cut is a restart from inside of which only the first half works: a build of
// Incus stops the machine, and refuses itself the start (lxc/incus#4698). No
// lifecycle event tells of it, only a line of its log.
func (f *fakeIncus) cut(in *fakeInstance) {
	f.halt(in)
	in.Config["volatile.vm.needs_reset"] = "true"
	f.emit(logged("Failed to cleanly stop instance", in.Name, "err", `Failed to create instance start operation: Instance is busy running a "restart" operation`))
}

// sockets makes an operation with websockets; run starts when all are there.
func (f *fakeIncus) sockets(name, desc string, fds []string, run func(map[string]*websocket.Conn) int, after func()) *fakeOp {
	never := make(chan struct{})
	o := f.op(name, desc, never, func(*fakeOp) error { return nil })
	o.socks = map[string]chan *websocket.Conn{}
	secrets := map[string]any{}
	for _, fd := range fds {
		secrets[fd] = o.ID + "-" + fd
		o.socks[o.ID+"-"+fd] = make(chan *websocket.Conn, 1)
	}
	o.Metadata["fds"] = secrets
	go func() {
		got := map[string]*websocket.Conn{}
		for _, fd := range fds {
			select {
			case got[fd] = <-o.socks[o.ID+"-"+fd]:
			case <-time.After(10 * time.Second):
				return
			}
		}
		code := run(got)
		f.mu.Lock()
		defer f.mu.Unlock()
		if after != nil {
			after()
		}
		if o.StatusCode == 103 {
			o.Metadata = map[string]any{"return": code}
			o.StatusCode = opOK
			close(o.done)
		}
		for _, c := range got {
			go func() { _ = c.Close(websocket.StatusNormalClosure, "") }()
		}
	}()
	return o
}

// serveScreen is a console operation of type vga: every websocket on fd 0 is a
// connection of its own, which this one echoes, until control closes.
func (f *fakeIncus) serveScreen(name string, in *fakeInstance) *fakeOp {
	o := f.op(name, "Showing console", make(chan struct{}), func(*fakeOp) error { return nil })
	data, control := make(chan *websocket.Conn, 1), make(chan *websocket.Conn, 1)
	o.socks = map[string]chan *websocket.Conn{o.ID + "-0": data, o.ID + "-control": control}
	o.Metadata["fds"] = map[string]any{"0": o.ID + "-0", "control": o.ID + "-control"}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		c := <-control
		_, _, _ = c.Read(ctx)
		cancel()
		f.mu.Lock()
		defer f.mu.Unlock()
		in.attached = false
		o.StatusCode = opOK
		close(o.done)
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case c := <-data:
				go func() {
					defer func() { _ = c.CloseNow() }()
					for {
						_, p, err := c.Read(ctx)
						if err != nil || c.Write(ctx, websocket.MessageBinary, p) != nil {
							return
						}
					}
				}()
			}
		}
	}()
	return o
}

func (f *fakeIncus) serveExec(w http.ResponseWriter, in *fakeInstance, body map[string]any) {
	var command []string
	for _, c := range body["command"].([]any) {
		command = append(command, c.(string))
	}
	f.async(w, f.sockets(in.Name, "Executing command", []string{"0", "1", "2", "control"}, func(c map[string]*websocket.Conn) int {
		ctx := context.Background()
		out := func(s string) { _ = c["1"].Write(ctx, websocket.MessageBinary, []byte(s)) }
		defer func() {
			_ = c["1"].Write(ctx, websocket.MessageText, nil)
			_ = c["2"].Write(ctx, websocket.MessageText, nil)
		}()
		input := func(take func(string)) {
			for {
				kind, p, err := c["0"].Read(ctx)
				if err != nil || kind == websocket.MessageText {
					f.set(func() { f.inputs = append(f.inputs, fmt.Sprintf("%s: whole %v", command[0], err == nil)) })
					return
				}
				take(string(p))
			}
		}
		script := command[len(command)-1]
		f.mu.Lock()
		initOut, noFreeze := f.initOut, f.noFreeze
		f.mu.Unlock()
		switch {
		case strings.Contains(script, "==status"):
			out(initOut)
		case strings.Contains(script, "fsfreeze"):
			if noFreeze {
				out("fsfreeze failed for /\n")
				return 1
			}
			f.set(func() { in.frozen = true })
			out("frozen\n")
			input(func(string) {})
			f.set(func() { in.frozen = false })
			out("held\n")
		default:
			out(strings.Join(command, " ") + "\n")
			_ = c["2"].Write(ctx, websocket.MessageBinary, []byte("to stderr"))
			input(func(s string) { out("got " + s) })
			return 7
		}
		return 0
	}, nil))
}

func (f *fakeIncus) serveOperation(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) == 1 {
		f.mu.Lock()
		defer f.mu.Unlock()
		by := map[string][]operation{}
		for _, o := range f.ops {
			by["running"] = append(by["running"], o.operation)
		}
		f.reply(w, by)
		return
	}
	f.mu.Lock()
	o := f.ops[seg[1]]
	f.mu.Unlock()
	switch {
	case o == nil:
		f.fail(w, 404, "Operation not found")
	case r.Method == "DELETE":
		f.mu.Lock()
		defer f.mu.Unlock()
		if o.StatusCode == 103 {
			o.StatusCode, o.Err = 401, "Operation cancelled"
			close(o.done)
		}
		f.reply(w, nil)
	case len(seg) == 3 && seg[2] == "websocket":
		ch := o.socks[r.URL.Query().Get("secret")]
		if ch == nil {
			f.fail(w, 403, "bad secret")
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ch <- c
		<-o.done // the connection is hijacked: it stays
	default:
		n, _ := strconv.Atoi(r.URL.Query().Get("timeout"))
		select {
		case <-o.done:
		case <-time.After(min(time.Duration(n)*time.Second, 200*time.Millisecond)):
		case <-r.Context().Done():
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reply(w, o.operation)
	}
}

func (f *fakeIncus) serveEvents(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ctx := c.CloseRead(context.Background())
	l := make(chan any, 256)
	f.set(func() { f.listeners = append(f.listeners, l) })
	defer f.set(func() { f.listeners = slices.DeleteFunc(f.listeners, func(x chan any) bool { return x == l }) })
	for {
		select {
		case ev := <-l:
			raw, _ := json.Marshal(ev)
			if c.Write(ctx, websocket.MessageText, raw) != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// ---- the part of the server that needs Linux ----

type fakeNet struct {
	f     *fakeIncus
	mu    sync.Mutex
	taps  map[string]string // where each is; "": in the server's own namespace
	asked map[string]bool   // by tap: it asks for its address
	wires map[string]*fakeWire
	joins []string
	dhcps []*dhcp
	fail  error
	guard bool // the rule for new taps is there
}

type fakeWire struct {
	n      *fakeNet
	tap    string
	closed bool
}

func (w *fakeWire) Alive() bool {
	w.n.mu.Lock()
	defer w.n.mu.Unlock()
	return !w.closed && w.n.wires[w.tap] == w && w.n.taps[w.tap] != ""
}
func (w *fakeWire) Asked() bool { w.n.mu.Lock(); defer w.n.mu.Unlock(); return w.n.asked[w.tap] }
func (w *fakeWire) Close()      { w.n.mu.Lock(); defer w.n.mu.Unlock(); w.closed = true }

func (n *fakeNet) make(tap string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.taps[tap] = ""
}

func (n *fakeNet) lose(tap string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.taps, tap)
	delete(n.wires, tap)
}

func (n *fakeNet) where(tap string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ns, ok := n.taps[tap]; ok {
		return "in " + ns
	}
	return "nowhere"
}

func (n *fakeNet) joined() int { n.mu.Lock(); defer n.mu.Unlock(); return len(n.joins) }

func (n *fakeNet) Check() error { return nil }
func (n *fakeNet) Guard(context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.guard = true
	return nil
}
func (n *fakeNet) Look(context.Context, string) (*link, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.fail != nil {
		return nil, n.fail
	}
	return &link{Link: vmnet.Link{Dev: "eth0", MTU: 1420, Addresses: []netip.Prefix{netip.MustParsePrefix("10.7.0.5/24")}}, Gateway: netip.MustParseAddr("10.7.0.1")}, nil
}

func (n *fakeNet) Join(_ context.Context, netns, _, tap string, _ *link, d *dhcp) (wire, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.taps[tap]
	if !ok {
		return nil, false, errNoTap
	}
	n.taps[tap] = netns
	w := &fakeWire{n: n, tap: tap}
	n.wires[tap] = w
	n.joins, n.dhcps = append(n.joins, tap+" "+netns), append(n.dhcps, d)
	return w, at == "", nil
}

func (n *fakeNet) Counters(string, string) (uint64, uint64, bool) {
	now := uint64(time.Now().UnixMilli())
	return now * 1000, now * 10, true // it sends a hundred times what it receives
}

func (n *fakeNet) Usage(int64) (time.Duration, uint64, bool) {
	return time.Duration(time.Now().UnixNano()), 900 << 20, true // one processor, all the time
}

func (n *fakeNet) Space(path string) (copied, free uint64, ok bool) {
	n.f.mu.Lock()
	defer n.f.mu.Unlock()
	const vms = "/var/lib/incus/storage-pools/default/virtual-machines"
	vm := "/kild_" + handleOf(wid)
	switch {
	case path == vms, path == "/var/lib/incus/backups":
	case path == vms+vm+"/root.img":
		copied = n.f.used
	case strings.HasPrefix(path, vms+"-snapshots"+vm+"/") && strings.HasSuffix(path, "/root.img"):
		copied = n.f.then
	default:
		return 0, 0, false
	}
	return copied, n.f.free - n.f.reserve, true
}

func (n *fakeNet) Drop(_ context.Context, _, tap string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.taps, tap)
	delete(n.wires, tap)
}

// ---- helpers ----

const wid = "res_box-vm"

func spec(change ...func(*containerv1.WorkloadSpec)) *containerv1.WorkloadSpec {
	s := &containerv1.WorkloadSpec{WorkloadId: wid, Labels: map[string]string{"kild.vm": "1", "kild.resource": "res_box"},
		Resources: &containerv1.Resources{CpuMillis: 2000, MemoryBytes: 2 << 30},
		Network:   &containerv1.NetworkJoin{NetnsPath: "/run/netns/kild-1", DnsServers: []string{"10.7.0.1"}, Hostname: "box"},
		Vm:        &containerv1.VmSpec{Image: "debian/13/cloud", DiskBytes: 20 << 30}}
	for _, c := range change {
		c(s)
	}
	return s
}

func apply(t *testing.T, c containerv1connect.ContainerServiceClient, s *containerv1.WorkloadSpec) (*containerv1.Workload, error) {
	t.Helper()
	res, err := c.Apply(t.Context(), connect.NewRequest(&containerv1.ApplyRequest{Spec: s}))
	if err != nil {
		return nil, err
	}
	return res.Msg.Workload, nil
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never: %s", what)
		}
	}
}

func current(t *testing.T, c containerv1connect.ContainerServiceClient) *containerv1.Workload {
	t.Helper()
	res, err := c.List(t.Context(), connect.NewRequest(&containerv1.ListRequest{Labels: map[string]string{"kild.vm": "1"}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range res.Msg.Workloads {
		if w.WorkloadId == wid {
			return w
		}
	}
	return nil
}

func inState(t *testing.T, c containerv1connect.ContainerServiceClient, s containerv1.WorkloadState) *containerv1.Workload {
	t.Helper()
	var w *containerv1.Workload
	eventually(t, "state "+s.String(), func() bool { w = current(t, c); return w.GetState() == s })
	return w
}

const (
	running = containerv1.WorkloadState_WORKLOAD_STATE_RUNNING
	exited  = containerv1.WorkloadState_WORKLOAD_STATE_EXITED
	broken  = containerv1.WorkloadState_WORKLOAD_STATE_FAILED
)

// box makes the machine that most tests are about.
func box(t *testing.T, f *fakeIncus, c containerv1connect.ContainerServiceClient, change ...func(*containerv1.WorkloadSpec)) *fakeInstance {
	t.Helper()
	if _, err := apply(t, c, spec(change...)); err != nil {
		t.Fatal(err)
	}
	inState(t, c, running)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.instances[handleOf(wid)]
}

// logOf is what Kild wrote about a machine.
func logOf(t *testing.T, c containerv1connect.ContainerServiceClient, handle string) string {
	t.Helper()
	s, err := c.Logs(t.Context(), connect.NewRequest(&containerv1.LogsRequest{Handle: handle}))
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for s.Receive() {
		for _, e := range s.Msg().Entries {
			b.WriteString(e.Text + "\n")
		}
	}
	return b.String()
}

func wantErr(t *testing.T, err error, code connect.Code, parts ...string) {
	t.Helper()
	if connect.CodeOf(err) != code || err == nil {
		t.Fatalf("got %v (%v), want %v", err, connect.CodeOf(err), code)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("%q does not say %q", err, p)
		}
	}
}
