package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/netx"
)

// Nodes pull the images Kild built through the network between nodes (D353): a
// second listener on the server's address in it, for pulls only. A node logs in
// as itself, and gets the images of what this server placed on it and nothing
// else: not another project's, not the list of what there is, and no way to
// write. The connection is plain HTTP inside WireGuard, so it is encrypted and
// comes from a machine that has a key of this installation. The firewall lets
// nodes in at this one port, so what else they need of the server is behind it
// too (Around, Relay).

// NodeAccess decides who may pull what. Both are asked on every request, so a
// node that is removed is refused at once.
type NodeAccess struct {
	// Login is the node a user name and password belong to.
	Login func(user, password string) (node string, ok bool)
	// Images are the references of what runs on a node, "kild/api@sha256:..." or "kild/api:tag", without the host.
	Images func(ctx context.Context, node string) ([]string, error)
	// Around, when set, sees every request on the nodes' port first and passes on those for the registry.
	Around func(http.Handler) http.Handler
	// Relay, when set, takes the connections on that port that begin with a PROXY protocol header: a node's
	// router has a visitor for something only the server reaches (D439). They get nothing of the registry.
	Relay func(net.Conn)
}

// NodeListener serves pulls to nodes on one address at a time.
type NodeListener struct {
	r     *Registry
	h     http.Handler
	pulls http.Handler
	relay func(net.Conn)

	mu   sync.Mutex
	addr netip.Addr
	srv  *http.Server
	port int
	last string // the last failure logged
}

// ForNodes makes the listener; Listen opens it.
func (r *Registry) ForNodes(a NodeAccess) *NodeListener {
	pulls := r.nodeHandler(a)
	h := pulls
	if a.Around != nil {
		h = a.Around(h)
	}
	return &NodeListener{r: r, h: h, pulls: pulls, relay: a.Relay}
}

// Pulls answers the same requests where they do not come through the network
// between nodes, but over a node's own connection to the server (D428).
func (l *NodeListener) Pulls() http.Handler { return l.pulls }

// morePorts is how many ports after the wanted one are tried. A registry that
// listens on every address (registry.listen 0.0.0.0) has that one on this address too.
const morePorts = 20

// Listen serves on addr, or stops for an invalid one, and answers the port in
// use, 0 while there is none: the address is there only once the network is up,
// so the caller asks again.
func (l *NodeListener) Listen(addr netip.Addr) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.srv != nil && l.addr == addr {
		return l.port
	}
	if l.srv != nil {
		_ = l.srv.Close()
		l.srv, l.port = nil, 0
	}
	if !addr.IsValid() {
		return 0
	}
	_, p, err := net.SplitHostPort(setListen.Get(l.r.cfg, config.Instance))
	first, perr := strconv.Atoi(p)
	if err != nil || perr != nil || first == 0 {
		first = 5100
	}
	var ln net.Listener
	for port := first; port <= min(first+morePorts, 65535); port++ {
		if ln, err = net.Listen("tcp", netip.AddrPortFrom(addr, uint16(port)).String()); err == nil { //nolint:gosec // checked above
			break
		}
	}
	if err != nil {
		if l.last != err.Error() {
			l.last = err.Error()
			l.r.log.Debug("the registry does not listen for nodes yet", "address", addr, "err", err)
		}
		return 0
	}
	l.addr, l.last = addr, ""
	l.port = ln.Addr().(*net.TCPAddr).Port
	if l.relay != nil {
		ln = netx.SplitProxied(ln, func() time.Duration { return setReadHeaderTimeout.Get(l.r.cfg, config.Instance) }, l.relay)
	}
	l.srv = &http.Server{Handler: l.h, ReadHeaderTimeout: setReadHeaderTimeout.Get(l.r.cfg, config.Instance), IdleTimeout: setIdleTimeout.Get(l.r.cfg, config.Instance),
		ErrorLog: slog.NewLogLogger(l.r.log.Handler(), slog.LevelDebug)}
	srv := l.srv
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) { // the address went away with the network: the next Listen opens it again
			l.r.log.Warn("the registry stopped listening for nodes", "err", err)
			l.mu.Lock()
			if l.srv == srv {
				l.srv, l.port = nil, 0
			}
			l.mu.Unlock()
		}
	}()
	l.r.log.Info("registry listening for nodes", "addr", ln.Addr().String())
	return l.port
}

func (r *Registry) nodeHandler(a NodeAccess) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		user, pass, _ := req.BasicAuth()
		node, ok := a.Login(user, pass)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="kild-nodes"`)
			writeErr(w, errf(401, "UNAUTHORIZED", "this is not the login of a node of this Kild, or an old one. Nodes get theirs by themselves when they connect: sudo systemctl restart kild-agent"))
			return
		}
		if err := r.nodeRoute(w, req, a, node); err != nil {
			var re *regErr
			if !errors.As(err, &re) {
				r.log.Error("a node's registry request failed", "node", node, "path", req.URL.Path, "err", err)
				re = errf(500, "UNKNOWN", "the registry could not answer; its log says why (journalctl -u kild)")
			}
			writeErr(w, re)
		}
	})
}

func (r *Registry) nodeRoute(w http.ResponseWriter, req *http.Request, a NodeAccess, node string) error {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return errf(405, "UNSUPPORTED", "nodes only pull")
	}
	rest, ok := strings.CutPrefix(req.URL.Path, "/v2/")
	if !ok || rest == "" {
		if ok || req.URL.Path == "/v2" {
			return r.route(w, req) // the version check a client starts with
		}
		return errf(404, "NOT_FOUND", "%s is not a registry path; the API lives under /v2/", req.URL.Path)
	}
	repo, ref, blob := "", "", false
	if m := reManifest.FindStringSubmatch(rest); m != nil {
		repo, ref = m[1], m[2]
	} else if m := reBlob.FindStringSubmatch(rest); m != nil {
		repo, ref, blob = m[1], m[2], true
	}
	denied := errf(403, "DENIED", "nothing this node runs uses %s", rest)
	if repo == "" || !validName(repo) || r.isMirrorRepo(repo) {
		return denied
	}
	images, err := a.Images(req.Context(), node)
	if err != nil {
		return err
	}
	for _, img := range images {
		name, want := splitRef(img)
		if name != repo {
			continue
		}
		top, err := r.resolve(name, want)
		if err != nil {
			if !blob && ref == want {
				return err // it may have this one, and it is not there: say that
			}
			continue
		}
		if !blob && (ref == want || ref == top.Digest) || r.within(top, ref, blob) {
			if blob {
				return r.blobRoute(w, req, repo, ref)
			}
			return r.manifestRoute(w, req, repo, ref)
		}
	}
	return denied
}

// splitRef splits "kild/api:tag" or "kild/api@sha256:..." into name and tag or digest.
func splitRef(s string) (name, ref string) {
	if name, ref, ok := strings.Cut(s, "@"); ok {
		if i := strings.LastIndexByte(name, ':'); i > strings.LastIndexByte(name, '/') {
			name = name[:i] // "name:tag@digest": the digest decides
		}
		return name, ref
	}
	if i := strings.LastIndexByte(s, ':'); i > strings.LastIndexByte(s, '/') {
		return s[:i], s[i+1:]
	}
	return s, "latest"
}

// within reports whether a digest belongs to an image: one of the platforms of
// an index, or, for a blob, a layer or the config of one of them.
func (r *Registry) within(top Descriptor, digest string, blob bool) bool {
	hx, err := parseDigest(top.Digest)
	if err != nil {
		return false
	}
	m, err := r.readManifest(hx)
	if err != nil {
		return false
	}
	for _, d := range m.refs() {
		child := isIndex(top.MediaType) && isManifest(d.MediaType)
		switch {
		case d.Digest == digest && child == !blob:
			return true
		case blob && child:
			if chx, err := parseDigest(d.Digest); err == nil {
				if c, err := r.readManifest(chx); err == nil {
					for _, x := range c.refs() {
						if x.Digest == digest {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

func isManifest(mt string) bool { return mt == mtOCIManifest || mt == mtDockerManifest }

// ForNode is an image reference as a node has to ask for it: one in this
// registry by the server's address in the network between nodes, any other as it is.
func ForNode(cfg *config.Resolver, ref string, at netip.AddrPort) string {
	if rest, ok := strings.CutPrefix(ref, RefHost(cfg)+"/"); ok {
		return at.String() + "/" + rest
	}
	return ref
}

// Own reports whether a reference is in this registry, and what it is called without the host.
func Own(cfg *config.Resolver, ref string) (string, bool) {
	return strings.CutPrefix(ref, RefHost(cfg)+"/")
}

// ErrNotForNodes says that images of this registry cannot be pulled on other machines now, and why.
func ErrNotForNodes(ref, why string) error {
	return fmt.Errorf("%s is in this server's own registry, which the node cannot reach: %s", ref, why)
}
