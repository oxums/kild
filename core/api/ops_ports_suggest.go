package api

// The ports a service can suggest wherever one is typed (D507): what listens in
// its running replicas, what its image exposes, its PORT variable, its template
// and what Kild knows of a database's engine. Each port is one item that says
// where it comes from; the answer also says which one to fill in, so that the
// dashboard, the CLI and other clients pick the same.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/authz"
	"github.com/oxums/kild/core/config"
	"github.com/oxums/kild/core/dbx"
	"github.com/oxums/kild/core/deploy"
	"github.com/oxums/kild/core/domain"
	"github.com/oxums/kild/core/registry"
	"github.com/oxums/kild/core/terminal"
	"github.com/oxums/kild/core/vars"
	containerv1 "github.com/oxums/kild/gen/kild/container/v1"
)

var (
	setSuggestTimeout = config.NewDuration("net.ports.suggest.timeout", 3*time.Second,
		config.Desc("Port suggestions timeout", "How long the suggestion of a service's ports waits for its machines and for its image's registry. What has answered by then is suggested."),
		config.UnitOf("ms"), config.Range(200, 60_000), config.IsAdvanced())
	setSuggestReplicas = config.NewInt("net.ports.suggest.replicas", 3,
		config.Desc("Replicas asked for their ports", "How many running replicas of a service are asked what listens in them. They run the same image, so a few are enough. 0: none is asked, and only the image and the settings count."),
		config.Range(0, 100), config.IsAdvanced())
	setSuggestMax = config.NewInt("net.ports.suggest.max", 20,
		config.Desc("Most ports suggested", "The best ones of a service that listens on more."),
		config.Range(1, 1000), config.IsAdvanced())
	setSuggestHigh = config.NewInt("net.ports.suggest.random_from", 32768,
		config.Desc("Random ports start at", "Linux gives ports from here up (net.ipv4.ip_local_port_range) to outgoing connections, so one that listens there is suggested only when the image, the template or PORT names it. 65536: suggest those too."),
		config.Range(1, 65536), config.IsAdvanced())
	setSuggestIgnore = config.NewString("net.ports.suggest.ignore", "9229, 9230, 5005, 2345, 68/udp, 1900/udp, 5353/udp",
		config.Desc("Ports never suggested", "Debuggers (Node.js, Java, Go) and local discovery listen there and have no business on the internet. Separated by commas, TCP unless it says /udp. One that the image, the template or PORT names is suggested all the same."),
		config.IsAdvanced())
)

// Where a suggested port comes from, best first.
const (
	portListening = "listening"
	portImage     = "image"
	portVariable  = "variable"
	portTemplate  = "template"
	portKnown     = "known"
)

// SuggestedPort is one port of a service with one protocol.
type SuggestedPort struct {
	Port      int      `json:"port"`
	Protocol  string   `json:"protocol" enum:"tcp,udp"`
	From      []string `json:"from" nullable:"false" enum:"listening,image,variable,template,known" doc:"Who says so, best first: listening (something in a running replica takes connections there now), image (EXPOSE), variable (PORT), template, known (what the database's engine or a virtual machine uses)."`
	Loopback  bool     `json:"loopback" doc:"Listens only on 127.0.0.1 or ::1 inside the service, so nothing outside gets to it. Make the app listen on 0.0.0.0."`
	Published []string `json:"published" nullable:"false" enum:"web,tcp,udp" doc:"How the service already publishes it, with your staged changes counted in: web (a domain), tcp or udp (a public port)."`
}

// SuggestedPorts is what a service suggests where a port is typed.
type SuggestedPorts struct {
	Items  []SuggestedPort `json:"items" nullable:"false" doc:"Best first."`
	Live   bool            `json:"live" doc:"A running replica was asked. false: items is what the image and the settings say."`
	Reason string          `json:"reason,omitempty" doc:"Why no replica was asked."`
	Web    int             `json:"web" doc:"The port to fill in for a web domain. 0: several could be it, or none is known, so ask."`
	TCP    int             `json:"tcp" doc:"The same for a public TCP port. One that is published already does not count."`
	UDP    int             `json:"udp" doc:"The same for a public UDP port."`
}

func (s *Server) registerPortSuggest() {
	huma.Register(s.api, huma.Operation{OperationID: "suggest-resource-ports", Method: http.MethodGet, Path: "/v1/resources/{id}/ports/suggested", Tags: []string{"Networking"},
		Summary: "Ports a service could publish",
		Description: "What listens in the running service, what its image exposes, its PORT, its template and its database engine, as one list with where each port comes from. Your staged changes count. " +
			"Looking wakes nothing and runs nothing in the service. Random high ports and debuggers are left out (net.ports.suggest.random_from, net.ports.suggest.ignore) unless the image, the template or PORT names them. " +
			"A service under gVisor, in a microVM or in a cluster is not looked into: there the rest still answers. Needs the right to change the service."},
		func(ctx context.Context, in *idPath) (*struct{ Body SuggestedPorts }, error) {
			p, err := me(ctx)
			if err != nil {
				return nil, s.fail(err)
			}
			e, pr, _, r, err := s.resourceOrStaged(ctx, p, in.ID)
			if err == nil {
				_, _, err = s.Authz.Env(ctx, p, authz.Stage, e.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			doc, err := s.draftOrHead(ctx, p, e)
			if err != nil {
				return nil, s.fail(err)
			}
			if d := doc.Resources[in.ID]; d != nil { // gone in the draft: what runs still answers
				r = d
			}
			return &struct{ Body SuggestedPorts }{s.suggestPorts(ctx, e, pr, in.ID, r)}, nil
		})
}

func (s *Server) suggestPorts(ctx context.Context, e *domain.Environment, pr *domain.Project, id string, r *domain.Resource) SuggestedPorts {
	chain := accessChain(e, pr)
	ctx, cancel := context.WithTimeout(ctx, setSuggestTimeout.Get(s.cfg, chain))
	defer cancel()
	var (
		out     SuggestedPorts
		exposed []string
		live    []*containerv1.ListeningPort
		wg      sync.WaitGroup
	)
	wg.Go(func() {
		live, out.Live, out.Reason = s.listening(ctx, e.ID, id, r, setSuggestReplicas.Get(s.cfg, chain))
	})
	wg.Go(func() { exposed = s.exposed(ctx, e, id, r) })
	wg.Wait()

	all := portList{}
	for _, x := range exposed {
		all.add(x, portImage)
	}
	if v, ok := r.Variables["PORT"]; ok && !vars.IsSealed(v) {
		all.add(strings.TrimSpace(v.Value), portVariable)
	}
	if m := templateMeta(r); m != nil {
		all.add(strconv.Itoa(m.Port), portTemplate)
		if c, err := bundledCatalog(); err == nil && c.Get(m.ID) != nil {
			for _, sv := range c.Get(m.ID).Services {
				for _, d := range sv.Domains {
					if sv.Key == m.Service {
						all.add(strconv.Itoa(d.Port)+"/"+protoOf(d.Kind), portTemplate)
					}
				}
			}
		}
	}
	noWeb := []string{"22"}
	if r.Kind == domain.KindVM {
		all.add("22", portKnown)
	}
	if eng := dbx.Engine(s.engineOf(r)); eng != "" {
		known := dbx.DefaultPort(eng)
		all.add(known, portKnown)
		if eng != dbx.CouchDB && eng != dbx.Qdrant { // those two speak HTTP
			noWeb = append(noWeb, known)
		}
	}
	all.listen(live, setSuggestHigh.Get(s.cfg, chain), strings.Split(setSuggestIgnore.Get(s.cfg, chain), ","))

	web := vars.HTTPPort(r, deploy.DefaultPort(s.cfg, e.ProjectID, e.ID))
	all.publish(r, web)
	out.Items = all.sorted(web)
	out.pick(web, noWeb)
	if r.Kind == domain.KindFunction { // its domains go to the fetch handler, never to a port
		out.Web = 0
	}
	out.Items = out.Items[:min(len(out.Items), setSuggestMax.Get(s.cfg, chain))]
	return out
}

// listening asks up to most running replicas, wherever they run, what listens
// in them. It wakes nothing. asked is false when none could be asked, and why says that in a sentence.
func (s *Server) listening(ctx context.Context, envID, id string, r *domain.Resource, most int) (ports []*containerv1.ListeningPort, asked bool, why string) {
	if most == 0 {
		return nil, false, "No replica is asked: net.ports.suggest.replicas is 0."
	}
	// Finding them waits for a machine that is silent: half of the time stays for those that answer.
	end, _ := ctx.Deadline()
	lctx, cancel := context.WithTimeout(ctx, time.Until(end)/2)
	defer cancel()
	wl, err := s.access.workloads.Look(lctx, envID, r, id)
	if err != nil {
		var no *terminal.Problem
		if errors.As(err, &no) && no.Code != "backend" {
			return nil, false, no.Title + "."
		}
		return nil, false, "The machine it runs on did not answer."
	}
	on := wl.Replicas[:min(len(wl.Replicas), most)]
	answers, errs := make([][]*containerv1.ListeningPort, len(on)), make([]error, len(on))
	var wg sync.WaitGroup
	for i, c := range on {
		wg.Go(func() {
			res, err := wl.Backend.ListPorts(ctx, connect.NewRequest(&containerv1.ListPortsRequest{Handle: c.Handle}))
			if err != nil {
				errs[i] = err
				return
			}
			answers[i] = res.Msg.Ports
		})
	}
	wg.Wait()
	for i := range on {
		if errs[i] == nil {
			asked = true
			ports = append(ports, answers[i]...)
		}
	}
	switch {
	case asked:
		return ports, true, ""
	case connect.CodeOf(errs[0]) == connect.CodeUnimplemented:
		return nil, false, "What listens in it cannot be read from outside on " + wl.BackendID + "."
	}
	s.log.Debug("reading what listens in a service", "resource", id, "err", errors.Join(errs...))
	return nil, false, "The machine it runs on did not answer."
}

// exposed is what the service's image exposes: the one in its settings, or the
// last one that was built of it. nil when nobody knows.
func (s *Server) exposed(ctx context.Context, e *domain.Environment, id string, r *domain.Resource) []string {
	if s.cache.reg == nil || r.Kind != domain.KindService && r.Kind != domain.KindDatabase {
		return nil
	}
	ctx = registry.InProject(ctx, e.ProjectID)
	if ref := imageOfSpec(r); ref != "" {
		out, err := s.cache.reg.ImagePorts(ctx, ref)
		if err != nil {
			s.log.Debug("reading what an image exposes", "resource", id, "err", err)
		}
		return out
	}
	serving, err := s.st.ServingDeployments(ctx, e.ID)
	if err != nil || serving[id] == nil || deploy.ReadSnapshot(serving[id]).Repo == "" { // an image somebody typed is not theirs to read from Kild's registry
		return nil
	}
	ref := serving[id].ImageDigest
	out, err := s.cache.reg.BuiltPorts(ref)
	if err != nil && ref != "" { // deploy.build.image_repository is somewhere else
		out, err = s.cache.reg.ImagePorts(ctx, ref)
	}
	if err != nil {
		s.log.Debug("reading what a built image exposes", "resource", id, "err", err)
	}
	return out
}

func protoOf(kind string) string {
	if kind == "udp" {
		return "udp"
	}
	return "tcp"
}

// portList is the suggestions by port and protocol.
type portList map[portKey]*SuggestedPort

func (l portList) at(k portKey) *SuggestedPort {
	if l[k] == nil {
		l[k] = &SuggestedPort{Port: k.port, Protocol: k.proto, From: []string{}, Published: []string{}}
	}
	return l[k]
}

// readPort reads "80", "80/tcp" and "53/udp"; ok is false for anything else.
func readPort(s string) (k portKey, ok bool) {
	n, proto, _ := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "/")
	p, err := strconv.Atoi(n)
	k = portKey{cmp.Or(proto, "tcp"), p}
	return k, err == nil && p > 0 && p < 65536 && (k.proto == "tcp" || k.proto == "udp")
}

func (l portList) add(port, from string) {
	if k, ok := readPort(port); ok {
		if x := l.at(k); !slices.Contains(x.From, from) {
			x.From = append(x.From, from)
		}
	}
}

// listen adds what listens. Called after the others: a port somebody named
// counts also when it is a random one or ignored.
func (l portList) listen(ports []*containerv1.ListeningPort, high int, ignore []string) {
	no := map[portKey]bool{}
	for _, s := range ignore {
		if k, ok := readPort(s); ok {
			no[k] = true
		}
	}
	for _, p := range ports {
		k := portKey{"tcp", int(p.Port)}
		if p.Protocol == containerv1.Protocol_PROTOCOL_UDP {
			k.proto = "udp"
		}
		if l[k] == nil && (k.port >= high || no[k]) {
			continue
		}
		x := l.at(k)
		if len(x.From) > 0 && x.From[0] == portListening { // another replica: one that can be reached is enough
			x.Loopback = x.Loopback && p.Loopback
			continue
		}
		x.From, x.Loopback = slices.Insert(x.From, 0, portListening), p.Loopback
	}
}

// publish marks what the service's domains lead to. web is where one without a port goes.
func (l portList) publish(r *domain.Resource, web int) {
	list, _ := specOf(r).Config["domains"].([]any)
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		k, as := portKey{"tcp", cmp.Or(int(cfgNum(m, "targetPort")), web)}, "web"
		if isPort(m) {
			as, _ = m["kind"].(string)
			k = portKey{as, int(cfgNum(m, "port"))}
		}
		if x := l[k]; x != nil && !slices.Contains(x.Published, as) {
			x.Published = append(x.Published, as)
		}
	}
}

// sorted: what listens and can be reached, then what is only said, then what
// listens on 127.0.0.1 alone; the service's own port first in each.
func (l portList) sorted(web int) []SuggestedPort {
	rank := func(p SuggestedPort) int {
		switch {
		case p.Loopback:
			return 2
		case p.From[0] == portListening:
			return 0
		}
		return 1
	}
	out := make([]SuggestedPort, 0, len(l))
	for _, p := range l {
		out = append(out, *p)
	}
	slices.SortFunc(out, func(a, b SuggestedPort) int {
		first := func(p SuggestedPort) int {
			if p.Port == web && p.Protocol == "tcp" {
				return 0
			}
			return 1
		}
		return cmp.Or(rank(a)-rank(b), first(a)-first(b), a.Port-b.Port, strings.Compare(a.Protocol, b.Protocol))
	})
	return out
}

// pick chooses what to fill in. Only what listens counts once something does:
// an image that exposes 80 and listens on 3000 wants 3000.
func (o *SuggestedPorts) pick(web int, noWeb []string) {
	good := slices.DeleteFunc(slices.Clone(o.Items), func(p SuggestedPort) bool { return p.Loopback })
	if slices.ContainsFunc(good, func(p SuggestedPort) bool { return p.From[0] == portListening }) {
		good = slices.DeleteFunc(good, func(p SuggestedPort) bool { return p.From[0] != portListening })
	}
	only := func(ok func(SuggestedPort) bool) (ports []int) {
		for _, p := range good {
			if ok(p) {
				ports = append(ports, p.Port)
			}
		}
		return ports
	}
	one := func(ports []int) int {
		if len(ports) == 1 {
			return ports[0]
		}
		return 0
	}
	sites := only(func(p SuggestedPort) bool { return p.Protocol == "tcp" && !slices.Contains(noWeb, fmt.Sprint(p.Port)) })
	if o.Web = one(sites); len(sites) == 0 || slices.Contains(sites, web) {
		o.Web = web
	}
	o.TCP = one(only(func(p SuggestedPort) bool { return p.Protocol == "tcp" && !slices.Contains(p.Published, "tcp") }))
	o.UDP = one(only(func(p SuggestedPort) bool { return p.Protocol == "udp" && !slices.Contains(p.Published, "udp") }))
}
