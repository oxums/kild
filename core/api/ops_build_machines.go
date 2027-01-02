package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/audit"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/placement"
	"github.com/lu2000luk/kild/core/registry"
	"github.com/lu2000luk/kild/core/store"
)

// Builds on other machines (core/buildnodes, D412 to D414): what this server
// gives to who hands them out, builds among the work of a machine, and what a
// machine is for.

// newBuilders decides which machine builds an image, and has nodes build.
func (s *Server) newBuilders() *buildnodes.Manager {
	if s.dataDir == "" { // tests without a data directory
		return nil
	}
	return buildnodes.New(buildnodes.Options{Config: s.cfg, Log: s.log.With("area", "build"), Machines: s.nodes, Dir: filepath.Join(s.dataDir, "build-sources"),
		Registry: func() *registry.Registry { return s.cache.reg }, // set after New (SetRegistry)
		Settings: func(ctx context.Context, instance string) (json.RawMessage, error) {
			c, err := s.host.Config(ctx, instance) // what is secret in it is left out
			return c.Config, err
		},
		Audit: func(ctx context.Context, action, node string, meta any) {
			s.auditQuiet(ctx, audit.Entry{Action: action, TargetKind: "node", TargetID: node, TargetName: s.nodes.Name(node), Meta: meta})
		},
		Cache:   http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.cache.tc.ServeHTTP(w, r) }), // set later in New
		Changed: s.machineChanged,
		Lists:   s.newBuildLists(),
		Server:  s.serverFree,
		Short:   func(node string) string { return s.deploy.NoBuilds(node) }, // the engine is made after this
	})
}

// machineChanged tells the pages to read a machine again ("server": this one).
func (s *Server) machineChanged(node string) {
	s.bus.PublishEphemeral(domain.Event{Topic: domain.TopicNodes, Kind: "node.changed", SubjectID: node, Time: time.Now().UTC()})
}

// builds adds what is built on each node.
func (w nodeWork) builds(out map[string][]nodes.Work) {
	for _, b := range w.s.builders.Running() {
		out[b.Node] = append(out[b.Node], nodes.Work{Kind: nodes.WorkBuild, ID: b.Deployment, Name: b.Name, ProjectID: b.Project, EnvID: b.Environment, ResourceID: b.Service, State: "building", Running: true, InUse: true})
	}
}

// serverRole is what the server's own machine is for.
func (s *Server) serverRole() string {
	switch services, builds := placement.SetUseServer.Get(s.cfg, config.Instance), buildnodes.SetUseServer.Get(s.cfg, config.Instance); {
	case services && builds:
		return nodes.RoleBoth
	case services:
		return nodes.RoleServices
	case builds:
		return nodes.RoleBuilds
	}
	return nodes.RoleNone
}

func (s *Server) setServerRole(ctx context.Context, role string) error {
	was, ref := s.serverRole(), config.Ref{Scope: config.ScopeInstance}
	set := []struct {
		key string
		on  bool
	}{{placement.SetUseServer.Key, role != nodes.RoleBuilds}, {buildnodes.SetUseServer.Key, nodes.Builds(role)}}
	for _, x := range set { // before any is changed
		if r := s.cfg.Resolve(x.key, config.Instance); r.Locked != "" && r.Value != x.on {
			return problem(http.StatusConflict, "setting_locked", "Set outside Kild", fmt.Sprintf("What the server is for depends on %s, and that is set by %s. Change it there, then restart Kild.", x.key, r.Locked))
		}
	}
	for _, x := range set {
		if s.cfg.Resolve(x.key, config.Instance).Value == x.on {
			continue
		}
		if err := s.cfg.Set(ref, x.key, x.on, store.Actor(ctx)); err != nil {
			return err
		}
		s.publishSetting(ctx, ref, x.key)
	}
	s.auditQuiet(ctx, audit.Entry{Action: "node.role", TargetKind: "node", TargetID: nodes.ServerID, TargetName: nodes.ServerID, Meta: map[string]string{"from": was, "to": role}})
	s.machineChanged(nodes.ServerID)
	s.builders.Kick()
	return nil
}

// roleQuestion is what somebody has to know before a machine is for something
// else, "" when there is nothing.
func (s *Server) roleQuestion(n *nodes.Node, role string) string {
	var say []string
	name := n.Name
	if n.Server {
		name = "the server"
	}
	if !n.Server && nodes.Builds(role) && !nodes.Builds(n.Role) {
		say = append(say, n.Name+" will build images for every project, and sees the source code, the build secrets and the logins for private base images of what it builds. Whoever controls that machine sees them too, and decides what is in the images")
	}
	if nodes.Builds(n.Role) && !nodes.Builds(role) && !s.others(n.ID, true) {
		say = append(say, "No other machine may build images, so every build fails until one may")
	}
	if role == nodes.RoleBuilds && (n.Role == nodes.RoleBoth || n.Role == nodes.RoleServices) {
		say = append(say, "What runs on "+name+" stays there. Services without a volume start on another machine with their next deployment")
		if !s.others(n.ID, false) {
			say = append(say, "No other machine runs services, so every deployment waits until one does")
		}
	}
	if ports := s.deploy.CarriedPorts()[n.ID]; len(ports) > 0 && !s.nodes.CarriesAs(n.ID, role) {
		say = append(say, "A machine that only builds carries no ports, so nobody can connect to these any more until they open on another server: "+portNames(ports)+". To keep them there, first run kild nodes set "+n.Name+" --carries-ports on")
	}
	return strings.Join(say, ". ")
}

// others says whether another machine than this one may build, or run services.
func (s *Server) others(than string, build bool) bool {
	if build {
		list, _ := s.nodes.BuildPlaces()
		return than != nodes.ServerID && buildnodes.SetUseServer.Get(s.cfg, config.Instance) ||
			slices.ContainsFunc(list, func(p nodes.BuildPlace) bool { return p.ID != than && nodes.Builds(p.Role) })
	}
	return than != nodes.ServerID && placement.SetUseServer.Get(s.cfg, config.Instance) ||
		FlagPlacement.On(s.cfg, config.Instance) && slices.ContainsFunc(s.fleet.List(), func(n placement.Node) bool { return n.ID != than && n.ID != placement.Server && !n.OnlyBuilds })
}

// setRole changes what a machine is for, once somebody knows what that means.
func (s *Server) setRole(ctx context.Context, ref, role string, confirmed bool) error {
	server := s.serverNode()
	n := &server
	if ref != nodes.ServerID {
		var err error
		if n, err = s.nodes.Get(ctx, ref); err != nil {
			return err
		}
	}
	if q := s.roleQuestion(n, role); q != "" && !confirmed {
		return problem(http.StatusPreconditionRequired, "confirmation_required", "Confirmation required", q+". Repeat the request with ?confirm=true.")
	}
	if n.Server {
		return s.setServerRole(ctx, role)
	}
	if err := s.nodes.SetRole(ctx, n.ID, role); err != nil {
		return err
	}
	s.deploy.ResyncRoutes() // whether it carries ports may depend on it
	return nil
}

// meshMachines are those with a private network between them. One that only
// builds needs none and may lack what it takes, unless something from before
// still runs there or an admin lets it carry ports.
func (s *Server) meshMachines() ([]nodes.Machine, bool) {
	list, known := s.nodes.Machines()
	placed := s.nodePlaced.Load()
	return slices.DeleteFunc(list, func(m nodes.Machine) bool {
		if !m.OnlyBuilds || m.Carries || placed == nil || !s.fleet.Book.Loaded() || len(s.fleet.Book.On(m.ID)) > 0 {
			return false
		}
		for id, boxes := range *placed {
			if node, _, _ := deploy.ParseAgentID(id); node == m.ID && len(boxes) > 0 {
				return false
			}
		}
		return true
	}), known
}
