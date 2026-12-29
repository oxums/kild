package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"connectrpc.com/connect"

	networkv1 "github.com/lu2000luk/kild/gen/kild/network/v1"
	"github.com/lu2000luk/kild/gen/kild/network/v1/networkv1connect"
	nodev1 "github.com/lu2000luk/kild/gen/kild/node/v1"
)

// A node pulls the images Kild built from the server's registry, through the
// network between nodes (D353). containerd keeps logins per host in a hosts.toml
// that is read at every pull, so the login is only ever sent to that one host,
// never to one an image's name asks for, and a new one needs no restart. The
// scheme is http because the connection is inside the tunnel already.
// https://github.com/containerd/containerd/blob/main/docs/hosts.md

const registryMark = "# Written by Kild for the server's own registry. Do not edit: it is replaced when this machine's certificate is.\n"

const defaultCertsDir = "/etc/containerd/certs.d"

// pulls: this component gets its images with containerd.
func pulls(component string) bool {
	return component == "c/container" || component == "c/gvisor" || component == "c/microvm"
}

// certsDirs are the hosts directories of this machine's containerd components.
func (a *Agent) certsDirs(ctx context.Context) []string {
	var out []string
	for _, s := range a.host.List() {
		if !pulls(s.Component) {
			continue
		}
		rc, err := a.host.Config(ctx, s.ID)
		if err != nil {
			continue
		}
		var c struct {
			CertsDir string `json:"certsDir"`
		}
		if json.Unmarshal(rc.Config, &c) == nil && c.CertsDir != "" && !slices.Contains(out, c.CertsDir) {
			out = append(out, c.CertsDir)
		}
	}
	if len(out) == 0 {
		out = append(out, defaultCertsDir)
	}
	return out
}

// leaveServer takes back what the server of a node set up here, once this machine
// is no node of it any more: the login of its registry, its router with the certificates, and
// the network between its nodes. An agent that never was a node does nothing here, as the network
// component of a server's own machine belongs to that server. It reports false
// while that component is still starting: then it is to be called again.
func (a *Agent) leaveServer(ctx context.Context) (done bool) {
	done = true
	a.dropRouters(ctx)
	for _, dir := range a.certsDirs(ctx) {
		if err := writeRegistry(dir, "", "", "", ""); err != nil {
			a.log.Warn("the login of the old server's registry stays", "err", err)
		}
	}
	for _, s := range a.host.List() {
		if !strings.HasPrefix(s.Component, "net/") {
			continue
		}
		conn, err := a.host.Conn(s.ID)
		if err != nil {
			continue
		}
		c := networkv1connect.NewNetworkServiceClient(conn.HTTPClient, conn.BaseURL)
		held, err := c.SetMesh(ctx, connect.NewRequest(&networkv1.SetMeshRequest{})) // asks only
		if err == nil {
			_, err = c.SetMesh(ctx, connect.NewRequest(&networkv1.SetMeshRequest{Generation: held.Msg.GetStatus().GetGeneration() + 1}))
		}
		switch code := connect.CodeOf(err); {
		case err == nil || code == connect.CodeUnimplemented:
		case code == connect.CodeUnavailable:
			done = false
		default:
			a.log.Warn("the network between the old server's nodes could not be taken down here; remove its interface with: sudo ip link del kild-m0", "component", s.Component, "err", err)
		}
	}
	return done
}

func (n *nodeService) SetRegistry(ctx context.Context, req *connect.Request[nodev1.SetRegistryRequest]) (*connect.Response[nodev1.SetRegistryResponse], error) {
	m := req.Msg
	if m.Host != "" {
		if _, err := netip.ParseAddrPort(m.Host); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("/host: %q is not ip:port", m.Host))
		}
		if strings.ContainsFunc(m.Username+m.Password, unicode.IsControl) || strings.Contains(m.Username, ":") {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("/username: a login has no control characters, and its name no colon"))
		}
	}
	at := m.Host
	if m.Host != "" && m.OverLink {
		var err error
		if at, err = n.r.pulls.open(&n.r.own, n.r.log); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	for _, dir := range n.r.certs(ctx) {
		if err := writeRegistry(dir, m.Host, at, m.Username, m.Password); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&nodev1.SetRegistryResponse{}), nil
}

// writeRegistry leaves one hosts.toml of ours in dir, for host; none for "". at is
// where containerd really asks: host itself, or the node's own connection (pullProxy).
func writeRegistry(dir, host, at, user, password string) error {
	keep := ""
	if host != "" {
		i := strings.LastIndex(host, ":")
		keep = host[:i] + "_" + host[i+1:] + "_" // containerd's own spelling of host:port, looked at first
	}
	for p := range ourLogins(dir) {
		if filepath.Base(filepath.Dir(p)) != keep {
			if err := os.RemoveAll(filepath.Dir(p)); err != nil {
				return fmt.Errorf("remove the old login %s: %w", p, err)
			}
		}
	}
	if host == "" {
		return nil
	}
	url := "http://" + at
	text := registryMark + fmt.Sprintf("server = %q\n\n[host.%q]\n  capabilities = [\"pull\", \"resolve\"]\n  [host.%q.header]\n    Authorization = %q\n",
		url, url, url, "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+password)))
	path := filepath.Join(dir, keep, "hosts.toml")
	if b, err := os.ReadFile(path); err == nil && string(b) == text {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // as containerd's own; the file is root's alone
		return fmt.Errorf("make %s: %w. Images Kild built cannot be pulled on this machine until it can write there", filepath.Dir(path), err)
	}
	return putLogin(path, text)
}

// ourLogins are the files that writeRegistry left in dir, with what they say.
func ourLogins(dir string) map[string]string {
	out := map[string]string{}
	files, _ := filepath.Glob(filepath.Join(dir, "*", "hosts.toml"))
	for _, p := range files {
		if b, err := os.ReadFile(p); err == nil && strings.HasPrefix(string(b), registryMark) {
			out[p] = string(b)
		}
	}
	return out
}

var localPort = regexp.MustCompile(`http://127\.0\.0\.1:\d+`)

// repoint has a login that the agent left when it stopped lead to the port it opens
// now (pullProxy). Whoever else on this machine took the old one would be sent it.
func (r *remote) repoint(ctx context.Context) {
	for _, dir := range r.certs(ctx) {
		for path, text := range ourLogins(dir) {
			old := localPort.FindString(text)
			if old == "" {
				continue
			}
			at, err := r.pulls.open(&r.own, r.log)
			if err == nil {
				err = putLogin(path, strings.ReplaceAll(text, old, "http://"+at))
			}
			if err != nil {
				_ = os.Remove(path)
				r.log.Warn("images of the server cannot be pulled here until it gives this machine its login again", "err", err)
			}
		}
	}
}

func putLogin(path, text string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return fmt.Errorf("write %s: %w. Images Kild built cannot be pulled on this machine until it can write there", path, err)
	}
	return os.Rename(tmp, path)
}
