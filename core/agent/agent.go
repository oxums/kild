// Package agent is `kild agent`, the only root process (docs/03-architecture.md).
// It exposes kild.agent.v1 on a unix socket readable by root and the kild
// group, with a bearer token on every call, and does the root-only work:
//
//   - the host image service (core/image) over the node's containerd;
//   - supervising host-side components (c/container, v/dir, and later net/*):
//     each runs as `kild agent component <id>` in process mode, and its kind
//     services are proxied under /components/<instance name>/ on the same socket.
//
// Workloads are never children of the agent or its components: restarting or
// upgrading the agent leaves them running, and components re-adopt them.
package agent

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/gen/kild/agent/v1/agentv1connect"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
	"github.com/lu2000luk/kild/gen/kild/container/v1/containerv1connect"

	"github.com/lu2000luk/kild/core/initsys"
)

var (
	SetSocket = config.NewString("agent.socket.path", "/run/kild/agent.sock", config.NeedsRestart(),
		config.Desc("Agent socket", "Unix socket the agent listens on and the server dials."))
	setSocketGroup = config.NewString("agent.socket.group", "kild", config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("Agent socket group", "Group allowed to use the agent socket (the server's group). If the group does not exist, only root can."))
	// Outside the kild user's data directory, root-owned 0700 (D51): the root agent never follows a link the kild user planted.
	setStateDir = config.NewString("agent.state.dir", "/var/lib/kild-agent", config.NeedsRestart(),
		config.Desc("Agent state directory", "Host-side component instances, their state (logs, ID ranges) and volumes. Root-owned, mode 0700; the agent refuses a symlink here."))
	// The server reads the token, so it can't live in the 0700 state directory (D51).
	setTokenFile = config.NewString("agent.token.file", "/etc/kild/agent.token", config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("Agent token file", "Bearer token for the agent socket (root:kild 0640). The server and the agent must agree on it. Empty: agent.token in the agent state directory (root only)."))
	setDefaults = config.NewBool("agent.components.defaults", true,
		config.Desc("Create default host components", "On first start, create the c/container instance \"container\", the v/dir instance \"dir\" and the net/bridge instance \"bridge\"."))
	setRequireRoot = config.NewBool("agent.require_root", true, config.IsAdvanced(),
		config.Desc("Agent requires root", "Refuse to start unless running as root. Turn off only for development."))
	setContainerd = config.NewString("agent.containerd.address", "/run/containerd/containerd.sock", config.NeedsRestart(),
		config.Desc("containerd socket", "The node's containerd, used by the image service and passed to c/container."))
	setNamespace = config.NewString("agent.containerd.namespace", "kild", config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("containerd namespace", "Where Kild's images and workloads live, apart from Docker's and Kubernetes'."))
	setCgroupParent = config.NewString("agent.cgroup.parent", "/kild", config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("Workload cgroup", "cgroup v2 parent for workloads; passed to c/container. Change it only to run two Kild installs on one host."))
	setVolumeRoot = config.NewString("agent.volumes.dir", "", config.NeedsRestart(),
		config.Desc("Volume directory", "Where v/dir keeps volumes; passed to v/dir and c/container. Empty: volumes in the agent state directory."))
	setNetPrefix = config.NewString("agent.network.prefix", "kild-", config.NeedsRestart(), config.IsAdvanced(),
		config.Desc("Network name prefix", "namePrefix of the default net/bridge instance: its bridges, veths, namespaces and nftables table. "+
			"Anything on the host with this prefix that Kild does not know is removed, so a second Kild on the host needs its own (up to 9 characters)."))
	setShutdown = config.NewDuration("agent.shutdown.timeout", 15*time.Second, config.UnitOf("ms"), config.Range(0, 600_000),
		config.Desc("Agent shutdown grace", "How long a stopping agent waits for calls and components. Workloads are never stopped."))
	setDeleteWait = config.NewDuration("agent.component.delete_wait", 10*time.Second, config.UnitOf("ms"), config.Range(0, 600_000), config.IsAdvanced(),
		config.Desc("Wait before a backend is deleted", "How long Kild waits for a container backend to say what still runs on it, before it deletes one that does not answer."))
	setPullMinFree = config.NewFloat("image.pull.min_free_gib", 2, config.Range(0, 1_048_576), config.UnitOf("GiB"),
		config.Desc("Free space floor for pulls", "The image service refuses to pull when the disk holding containerd's store has less free space."))
	setPullConcurrency = config.NewInt("image.pull.concurrency", 3, config.Range(1, 32), config.IsAdvanced(),
		config.Desc("Parallel layer downloads", "Layers downloaded at once per pull."))
	setGCMinAge = config.NewDuration("image.gc.min_age", 24*time.Hour, config.UnitOf("ms"), config.Range(0, 365*24*3_600_000),
		config.Desc("Image GC: minimum age", "Unused images younger than this are kept by prune, so a quick rollback never re-pulls."))
)

// HostSide lists the components the agent runs (as `kild agent component <id>`).
// net/bridge needs root for bridges, namespaces and nftables.
var HostSide = []string{"c/container", "v/dir", "net/bridge", "v/btrfs", "v/zfs", "c/gvisor", "v/nfs"} // c/gvisor and v/nfs: P3 runtime (D90, D92)

// Options configure Run.
type Options struct {
	Config *config.Resolver
	Logger *slog.Logger
	// Exe and Args start a host-side component: Exe Args… <component id>.
	Exe  string
	Args []string
}

// Agent is a running agent.
type Agent struct {
	o      Options
	cfg    *config.Resolver
	log    *slog.Logger
	host   *component.Host
	token  string
	images *imageService
	remote *remote // the connection to the server this machine joined, if it did
}

// Run starts the agent and blocks until ctx ends. Workloads keep running after it returns.
func Run(ctx context.Context, o Options) error {
	cfg, log := o.Config, o.Logger
	if setRequireRoot.Get(cfg, config.Instance) {
		if err := requireRoot(); err != nil {
			return err
		}
	}
	state := StateDir(cfg)
	if err := secureDir(state); err != nil {
		return err
	}
	token, err := loadToken(TokenPath(cfg), setSocketGroup.Get(cfg, config.Instance))
	if err != nil {
		return err
	}
	store, err := newFileStore(filepath.Join(state, "components.json"))
	if err != nil {
		return err
	}
	h := component.New(component.Options{Store: store, Config: cfg, Logger: log, StateDir: filepath.Join(state, "components")})
	for _, id := range slices.Concat(HostSide, NodeSide) {
		h.Register(component.Definition{ID: id, Mode: component.ModeProcess, Binary: o.Exe, Args: append(append([]string{}, o.Args...), id)})
	}
	a := &Agent{o: o, cfg: cfg, log: log, host: h, token: token, images: newImageService(cfg, log)}
	if err := h.Start(ctx); err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), setShutdown.Get(cfg, config.Instance))
		defer cancel()
		_ = h.Close(cctx) // stops components; their workloads keep running
		a.images.close()
	}()
	if setDefaults.Get(cfg, config.Instance) {
		a.ensureDefaults(ctx)
	}

	ln, err := listen(SetSocket.Get(cfg, config.Instance), setSocketGroup.Get(cfg, config.Instance))
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle(agentv1connect.NewAgentServiceHandler(&service{a: a}))
	mux.Handle("/components/", http.HandlerFunc(a.proxy))
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true) // h2c: bidirectional streams (Exec) over the socket
	a.remote = newRemote(cfg, a, mux)
	go a.remote.run(ctx)
	srv := &http.Server{Handler: a.auth(mux), Protocols: &protocols, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("agent listening", "socket", ln.Addr().String(), "components", len(h.List()))
	select {
	case <-ctx.Done():
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), setShutdown.Get(cfg, config.Instance))
	defer cancel()
	_ = srv.Shutdown(sctx)
	_ = os.Remove(ln.Addr().String())
	return nil
}

// StateDir is the agent's state directory for these settings.
func StateDir(cfg *config.Resolver) string { return setStateDir.Get(cfg, config.Instance) }

// volumeRoot is agent.volumes.dir, or volumes in the state directory.
func volumeRoot(cfg *config.Resolver) string {
	if v := setVolumeRoot.Get(cfg, config.Instance); v != "" {
		return v
	}
	return filepath.Join(StateDir(cfg), "volumes")
}

// secureDir creates the state directory root-owned 0700 and refuses a symlink
// in its place: the agent runs as root and must not write through a link.
func secureDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("the agent state directory %s is a symlink; the root agent refuses to follow it. "+
			"Remove the link (sudo rm %s) and restart the agent, or set agent.state.dir to a real directory", dir, dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create the agent state directory %s: %w (run the agent as root, or set agent.state.dir)", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("make the agent state directory %s private (0700): %w", dir, err)
	}
	return chownRoot(dir)
}

// TokenPath is where the agent token lives for these settings.
func TokenPath(cfg *config.Resolver) string {
	if p := setTokenFile.Get(cfg, config.Instance); p != "" {
		return p
	}
	return filepath.Join(setStateDir.Get(cfg, config.Instance), "agent.token")
}

// loadToken reads the token, creating it on first start (0640, root:group).
func loadToken(path, group string) (string, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		if t := strings.TrimSpace(string(data)); len(t) >= 32 {
			return t, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	t := hex.EncodeToString(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { // the server's user must reach the file
		return "", err
	}
	if err := os.WriteFile(path, []byte(t+"\n"), 0o640); err != nil {
		return "", err
	}
	shareWithGroup(path, group, 0o640)
	return t, nil
}

func (a *Agent) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + a.token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			http.Error(w, "missing or wrong agent token: send \"Authorization: Bearer <token>\" with the token from "+TokenPath(a.cfg), http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// instanceByName finds a host-side component instance.
func (a *Agent) instanceByName(name string) (component.Snapshot, bool) {
	for _, s := range a.host.List() {
		if s.Name == name {
			return s, true
		}
	}
	return component.Snapshot{}, false
}

// proxy forwards /components/<name>/<service path> to the instance, streams included.
func (a *Agent) proxy(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/components/")
	name, path, _ := strings.Cut(rest, "/")
	snap, ok := a.instanceByName(name)
	if !ok {
		http.Error(w, fmt.Sprintf("no host component named %q on this agent (see ListComponents)", name), http.StatusNotFound)
		return
	}
	conn, err := a.host.Conn(snap.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	base, _ := url.Parse(conn.BaseURL)
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.URL.Path, pr.Out.URL.RawPath = base.Scheme, base.Host, "/"+path, ""
			pr.Out.Host = base.Host
			pr.Out.Header.Del("Authorization") // the component transport adds the component's own token
		},
		Transport:     doTransport{conn.HTTPClient},
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var ce *connect.Error
			if errors.As(err, &ce) && ce.Code() == connect.CodeUnavailable {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			http.Error(w, err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

type doTransport struct{ c connect.HTTPClient }

func (t doTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.RequestURI = "" // ReverseProxy keeps the server-side value; http.Client refuses it
	return t.c.Do(r)
}

// ensureDefaults creates the default instances once, configured from the agent's settings.
func (a *Agent) ensureDefaults(ctx context.Context) {
	defs := []struct {
		name, id string
		cfg      map[string]any
	}{
		{"container", "c/container", map[string]any{"containerdAddress": setContainerd.Get(a.cfg, config.Instance),
			"namespace": setNamespace.Get(a.cfg, config.Instance), "volumeRoot": volumeRoot(a.cfg),
			"cgroupParent": setCgroupParent.Get(a.cfg, config.Instance)}},
		{"dir", "v/dir", map[string]any{"root": volumeRoot(a.cfg)}},
		{"bridge", "net/bridge", map[string]any{"namePrefix": setNetPrefix.Get(a.cfg, config.Instance)}}, // the rest: the schema's defaults
	}
	for _, d := range defs {
		if _, ok := a.instanceByName(d.name); ok {
			continue
		}
		raw, _ := json.Marshal(d.cfg)
		if _, err := a.put(ctx, d.name, d.id, raw); err != nil {
			a.log.Warn("creating default host component", "name", d.name, "component", d.id, "err", err)
		}
	}
}

var putMu sync.Mutex

// put creates or reconfigures an instance; cfg is merged over the schema defaults.
func (a *Agent) put(ctx context.Context, name, componentID string, cfg json.RawMessage) (component.Snapshot, error) {
	putMu.Lock()
	defer putMu.Unlock()
	if !Runs(componentID) {
		return component.Snapshot{}, fmt.Errorf("%s is not a host-side component this agent runs (known: %s)", componentID, strings.Join(slices.Concat(HostSide, NodeSide), ", "))
	}
	info, err := a.host.Describe(ctx, componentID)
	if err != nil {
		return component.Snapshot{}, err
	}
	merge := mergeConfig
	if isRouter(componentID) {
		merge = routerConfig
	}
	merged, err := merge(info.Defaults, cfg)
	if err != nil {
		return component.Snapshot{}, err
	}
	s, exists := a.instanceByName(name)
	if exists && s.Component != componentID {
		return component.Snapshot{}, fmt.Errorf("instance %q is a %s; delete it before reusing the name for %s", name, s.Component, componentID)
	}
	if isRouter(componentID) {
		if err := checkRouterPorts(merged, a.routerInstance(ctx, componentID)); err != nil {
			return component.Snapshot{}, err
		}
	}
	if exists {
		return a.host.Update(ctx, s.ID, component.UpdateRequest{Config: merged})
	}
	return a.host.Create(ctx, component.CreateRequest{ID: "agent-" + name, Component: componentID, Name: name, Config: merged})
}

// defaultNames are the instances ensureDefaults creates: deployments bind to them, so they can't be deleted.
var defaultNames = []string{"container", "dir", "bridge"}

// del stops and deletes the instance called name (one added from Settings → Components, such as c/gvisor).
func (a *Agent) del(ctx context.Context, name string) error {
	if slices.Contains(defaultNames, name) {
		return fmt.Errorf("%q is one of the agent's default instances and deployments run on it, so it can't be deleted. Reconfigure it instead", name)
	}
	putMu.Lock()
	defer putMu.Unlock()
	s, ok := a.instanceByName(name)
	if !ok {
		return fmt.Errorf("the agent runs no instance called %q (kild agent status lists them)", name)
	}
	if err := a.unused(ctx, s); err != nil {
		return err
	}
	return a.deleteInstance(ctx, s)
}

// errInUse: an instance was not deleted because something still runs on it.
var errInUse = errors.New("still in use")

// unused refuses to delete a container backend that still has workloads: its
// files go with it, and nothing could stop or show those workloads afterwards.
// One that does not answer for agent.component.delete_wait can be deleted, or it
// could never be got rid of.
func (a *Agent) unused(ctx context.Context, s component.Snapshot) error {
	if !strings.HasPrefix(s.Component, "c/") {
		return nil
	}
	conn, err := a.host.Conn(s.ID)
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	wait, cancel := context.WithTimeout(ctx, setDeleteWait.Get(a.cfg, config.Instance))
	defer cancel()
	client := containerv1connect.NewContainerServiceClient(conn.HTTPClient, conn.BaseURL)
	res, err := client.List(wait, connect.NewRequest(&containerv1.ListRequest{}))
	for ; err != nil && wait.Err() == nil; res, err = client.List(wait, connect.NewRequest(&containerv1.ListRequest{})) {
		select { // containerd restarts, for one
		case <-wait.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return err // the caller gave up, which is no answer
	}
	if err != nil {
		return nil //nolint:nilerr // see above
	}
	n, shared := 0, a.sharesWorkloads(ctx, s)
	for _, w := range res.Msg.GetWorkloads() {
		if shared { // the list has the other instance's too: a workload's logs are with the one that runs it
			if _, err := os.Stat(filepath.Join(instanceDir(StateDir(a.cfg), s.ID), "logs", w.Handle)); errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		n++
	}
	if n == 0 {
		return nil
	}
	some := map[bool]string{true: "one service, job or sandbox", false: fmt.Sprintf("%d services, jobs or sandboxes", n)}[n == 1]
	return fmt.Errorf("%w: %q has %s on this machine, and nothing could stop them once it is gone. For each service, choose another Container backend in its Settings, Deploy, and deploy it. Delete the sandboxes. Then delete %q again",
		errInUse, s.Name, some, s.Name)
}

// sharesWorkloads: another instance of the same component uses the same
// containerd namespace, so each of the two lists the other's workloads as well.
func (a *Agent) sharesWorkloads(ctx context.Context, s component.Snapshot) bool {
	place := func(id string) (p struct {
		Namespace         string `json:"namespace"`
		ContainerdAddress string `json:"containerdAddress"`
	}, ok bool,
	) {
		rc, err := a.host.Config(ctx, id)
		return p, err == nil && json.Unmarshal(rc.Config, &p) == nil
	}
	own, ok := place(s.ID)
	return ok && slices.ContainsFunc(a.host.List(), func(o component.Snapshot) bool {
		if o.ID == s.ID || o.Component != s.Component {
			return false
		}
		p, ok := place(o.ID)
		return ok && p == own
	})
}

func mergeConfig(defaults, over json.RawMessage) (json.RawMessage, error) {
	base := map[string]any{}
	_ = json.Unmarshal(defaults, &base)
	if len(over) > 0 {
		var o map[string]any
		if err := json.Unmarshal(over, &o); err != nil {
			return nil, fmt.Errorf("config must be a JSON object: %w", err)
		}
		for k, v := range o {
			base[k] = v
		}
	}
	return json.Marshal(base)
}

// listen opens the socket: 0660 root:group. A live socket means another agent runs.
func listen(path, group string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		_ = c.Close()
		return nil, fmt.Errorf("another kild agent is already listening on %s. Stop it first (%s), or set agent.socket.path", path, initsys.Host().Hint("stop", "kild-agent"))
	}
	_ = os.Remove(path) // a stale socket from a crashed agent
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	shareWithGroup(path, group, 0o660)
	return ln, nil
}
