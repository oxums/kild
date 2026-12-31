package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/netx"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

// A router on a node (D356). A machine that serves public traffic runs n/caddy
// under its agent, put there and taken away by the server. Everything it keeps
// (certificates and their keys, the last route table) is in the instance's own
// directory below agent.state.dir, root's alone, so taking the instance away
// takes all of it: when the server deletes it, when this machine leaves the
// server, and when the server says it removed this machine.

// NodeSide lists the components an agent runs on a node only. On the server's
// own machine they run inside the server, so they are not in HostSide.
var NodeSide = []string{"n/caddy"}

// Runs reports whether an agent of this version can run a component.
func Runs(componentID string) bool {
	return slices.Contains(HostSide, componentID) || slices.Contains(NodeSide, componentID)
}

func isRouter(componentID string) bool { return strings.HasPrefix(componentID, "n/") }

// routerOnNode are the settings whose default differs from a server's router:
// the server checks where domains point (they point at any of several
// machines), and a node has no local CA to trust.
var routerOnNode = map[string]any{"dnsCheckSeconds": 0, "installTrust": false}

// routerConfig is the schema's defaults, then a node's, then what was given.
func routerConfig(defaults, over json.RawMessage) (json.RawMessage, error) {
	node, _ := json.Marshal(routerOnNode)
	base, err := mergeConfig(defaults, node)
	if err != nil {
		return nil, err
	}
	merged, err := mergeConfig(base, over)
	if err != nil {
		return nil, err
	}
	var c struct {
		StorageDir string `json:"storageDir"`
	}
	if err := json.Unmarshal(merged, &c); err == nil && c.StorageDir != "" {
		return nil, fmt.Errorf("/storageDir: a node keeps its router's certificates in the agent's own directory, so that they are gone when the machine leaves. Leave storageDir out (it was %q)", c.StorageDir)
	}
	return merged, nil
}

// routerPort is a port a router opens, and the setting that changes it.
type routerPort struct {
	setting, bind string
	port          int
}

// routerPorts are what a router opens for websites: nothing when it only
// carries ports of services (D436), so a web server on the machine can stay.
func routerPorts(cfg json.RawMessage) []routerPort {
	var c struct {
		HTTP      int    `json:"httpPort"`
		HTTPS     int    `json:"httpsPort"`
		Bind      string `json:"bindHost"`
		PortsOnly bool   `json:"portsOnly"`
	}
	_ = json.Unmarshal(cfg, &c)
	if c.PortsOnly {
		return nil
	}
	return []routerPort{{"httpPort", c.Bind, c.HTTP}, {"httpsPort", c.Bind, c.HTTPS}}
}

// portProblem says why a router could not listen on p, "" when it could, or when
// what holds the port is the router that runs here (mine).
func portProblem(p routerPort, mine bool, owner func(int) string) string {
	l, err := netx.Listen("tcp", net.JoinHostPort(p.bind, strconv.Itoa(p.port)))
	if err == nil {
		_ = l.Close()
		return ""
	}
	change := fmt.Sprintf("or give the router another port with %s; visitors and Let's Encrypt come to 80 and 443, so another port needs something in front of it", p.setting)
	if !netx.InUse(err) {
		return fmt.Sprintf("the router cannot listen on port %d (%v). The agent needs to run as root for ports below 1024, %s", p.port, err, change)
	}
	who := owner(p.port)
	if mine && (who == "" || strings.HasPrefix(who, "kild ") || strings.Contains(who, fmt.Sprintf("(pid %d)", os.Getpid()))) {
		return ""
	}
	if who == "" {
		who = fmt.Sprintf("another program (see which: sudo ss -ltnp 'sport = :%d')", p.port)
	}
	return fmt.Sprintf("port %d on this machine is used by %s, and the router needs it. Stop that program and keep it from starting again (sudo systemctl disable --now <its service>), %s", p.port, who, change)
}

func portOwner(port int) string { return doctor.Default().PortOwner(port) }

// checkRouterPorts refuses a configuration whose ports another program holds.
// The ports of the running instance (old) are its own.
func checkRouterPorts(cfg, old json.RawMessage) error {
	have := routerPorts(old)
	var errs []error
	for _, p := range routerPorts(cfg) {
		if slices.ContainsFunc(have, func(h routerPort) bool { return old != nil && h.port == p.port }) {
			continue
		}
		if why := portProblem(p, false, portOwner); why != "" {
			errs = append(errs, errors.New(why))
		}
	}
	return errors.Join(errs...)
}

// routerInstance is the router this agent runs, with its configuration.
func (a *Agent) routerInstance(ctx context.Context, componentID string) json.RawMessage {
	for _, s := range a.host.List() {
		if s.Component == componentID {
			if c, err := a.host.Config(ctx, s.ID); err == nil {
				return c.Config
			}
		}
	}
	return nil
}

// routerFound is what CheckRequirements says about the ports of a router: free,
// or used by the router this agent runs.
func (a *Agent) routerFound(ctx context.Context, componentID string) []*agentv1.RequirementFound {
	cfg := a.routerInstance(ctx, componentID)
	runs := cfg != nil
	if !runs {
		info, err := a.host.Describe(ctx, componentID)
		if err != nil {
			return []*agentv1.RequirementFound{{Name: "ports", Problem: err.Error()}}
		}
		cfg = info.Defaults
	}
	var out []*agentv1.RequirementFound
	for _, p := range routerPorts(cfg) {
		why := portProblem(p, runs, portOwner)
		out = append(out, &agentv1.RequirementFound{Name: "port " + strconv.Itoa(p.port), Met: why == "", Problem: why})
	}
	return out
}

// dropRouters stops and deletes every router here, with its certificates, their
// keys and its last route table.
func (a *Agent) dropRouters(ctx context.Context) {
	putMu.Lock()
	defer putMu.Unlock()
	for _, s := range a.host.List() {
		if !isRouter(s.Component) {
			continue
		}
		if err := a.deleteInstance(ctx, s); err != nil {
			a.log.Warn("the router of the old server could not be deleted here", "instance", s.Name, "err", err)
			continue
		}
		a.log.Info("deleted the old server's router, with its certificates and their keys", "instance", s.Name)
	}
}

// deleteInstance deletes an instance. For a router it also makes sure that the
// keys are gone from the disk, which the host does not report.
func (a *Agent) deleteInstance(ctx context.Context, s component.Snapshot) error {
	err := a.host.Delete(ctx, s.ID)
	if !isRouter(s.Component) {
		return err
	}
	dir := instanceDir(StateDir(a.cfg), s.ID)
	if err == nil || errors.Is(err, component.ErrNotFound) {
		err = os.RemoveAll(dir)
	}
	if err != nil {
		return fmt.Errorf("the router's certificates and their keys may still be on this machine (%w). Delete them there with: sudo rm -rf %s", err, dir)
	}
	return nil
}

// instanceDir is where the component host keeps an instance's files (its safeName).
func instanceDir(state, instanceID string) string {
	return filepath.Join(state, "components", strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, instanceID))
}

// forgetRouters deletes from the disk what routers keep, for a machine that
// leaves while its agent may be stopped. An agent that runs deletes the
// instances as well (dropRouters).
func forgetRouters(state string) error {
	st, err := newFileStore(filepath.Join(state, "components.json"))
	if err != nil {
		return fmt.Errorf("find this machine's router, whose certificates are to be deleted: %w", err)
	}
	var errs []error
	for _, r := range st.sorted() {
		if isRouter(r.Component) {
			errs = append(errs, os.RemoveAll(instanceDir(state, r.ID)))
		}
	}
	return errors.Join(errs...)
}

// tooOld turns an old agent's answer about a component it does not know, which
// this version does, into what to do about it.
func tooOld(componentID string, err error) error {
	if err == nil || !Runs(componentID) || !strings.Contains(err.Error(), "is not a host-side component this agent runs") {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, errors.New(tooOldText(componentID)))
}

func tooOldText(componentID string) string {
	return "the agent on that machine is older than the server and does not know " + componentID + ". Update the node: kild nodes update <its name>, then try again"
}
