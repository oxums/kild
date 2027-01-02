package api

// Memory policy (P2b, runops; docs/17 "Memory pressure policy", "OOM kill
// threshold"): the host's memory state and the order services would sleep in
// under pressure (admins), and the notifications of pressure actions and of
// services held over their soft limit. The policy itself is core/deploy
// (memory*.go); the service settings are memoryPriority, memoryKillThreshold,
// memoryKillAt, memorySizeRuntimes and memorySwap (schemas_memory.go).

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/hostmem"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/nodes/link"
	"github.com/lu2000luk/kild/core/notify"
	"github.com/lu2000luk/kild/core/store"
	"github.com/lu2000luk/kild/core/telemetry"
	agentv1 "github.com/lu2000luk/kild/gen/kild/agent/v1"
)

func init() {
	for _, e := range []notify.EventType{
		{Name: "memory.pressure", Group: "Memory", Title: "Service stopped to protect the host", Description: "The host ran short of memory and Kild put a lower-priority service to sleep before the kernel started killing processes. When none would help, admins hear what uses the memory.", Severity: notify.Warning},
		{Name: "memory.over_limit", Group: "Memory", Title: "Service held over its memory limit", Description: "A service with an OOM kill threshold stayed above its memory limit (slowed down, not killed) for memory.over_limit.warn_after.", Severity: notify.Warning},
	} {
		notify.RegisterEvent(e)
	}
}

func (s *Server) memoryNotify(ctx context.Context, event, projectID, envID, resID, title, body string) {
	if s.p2.notify == nil {
		return
	}
	link := "/p/" + projectID + "/e/" + envID + "?service=" + resID
	if projectID == "" { // about the machine, for the admins
		link = "/settings/nodes"
	}
	if err := s.p2.notify.Send(context.WithoutCancel(ctx), notify.Notification{Event: event, Severity: notify.Warning, Title: title, Body: body, Link: link,
		ProjectID: projectID, EnvironmentID: envID, ResourceID: resID, DedupKey: event + ":" + resID + ":" + title}); err != nil {
		s.log.Warn("memory notification not sent", "event", event, "err", err)
	}
}

// HostMemoryView is a machine's memory and the pressure policy's view of it.
type HostMemoryView struct {
	Host      deploy.HostMemory `json:"host"`
	Pressured string            `json:"pressured,omitempty" doc:"Why the host counts as short of memory now; empty when it does not. The same as reason while state is short."`
	deploy.MemoryState
	Error    string                  `json:"error,omitempty" doc:"Why the memory cannot be read: not Linux, no /proc, a node that is away or runs an older Kild."`
	Order    []deploy.PressureVictim `json:"order" doc:"The services that would be put to sleep, first first."`
	Swap     *deploy.SwapState       `json:"swap,omitempty" doc:"Missing while the memory cannot be read."`
	SwapFile *SwapFileView           `json:"swapFile,omitempty" doc:"The swap file that Kild made there, or could make (add-swap-file). Missing while the machine does not say."`
}

// memoryView is how a machine is off for memory now; node: "" for the server's own.
func (s *Server) memoryView(ctx context.Context, node string) (*HostMemoryView, error) {
	out := &HostMemoryView{MemoryState: deploy.MemoryState{State: string(hostmem.Fine), Steps: []deploy.MemoryStep{}}}
	ask := agent.LookAtMemory
	if node != "" {
		cctx, cancel := context.WithTimeout(ctx, link.SetCallTimeout.Get(s.cfg, config.Instance))
		defer cancel()
		ask = func(q hostmem.Ask) (hostmem.Answer, error) { return s.nodes.ReadMemory(cctx, node, q) }
	}
	var file *agentv1.SwapFile
	var ferr error
	var wg sync.WaitGroup
	wg.Go(func() { file, ferr = s.swapFile(ctx, node) })
	a, err := ask(hostmem.Ask{Swap: true})
	wg.Wait()
	if err != nil {
		out.Error = connectMsg(err)
	} else {
		out.SwapFile = s.swapFileView(ctx, node, file, ferr, a)
		out.Host, out.MemoryState = a.HostMemory, s.deploy.MemoryState(node, a.HostMemory)
		if out.State == string(hostmem.Short) {
			out.Pressured = out.Reason
		}
		if out.Swap, err = s.deploy.SwapState(ctx, node, a); err != nil {
			return nil, err
		}
	}
	out.Order, err = s.deploy.PressureOrder(ctx, node)
	return out, err
}

type resourceSwap struct {
	Machines []deploy.SwapHere `json:"machines" nullable:"false"`
}

func (s *Server) registerMemory() {
	deploy.PressureNotify = func(ctx context.Context, projectID, envID, resID, title, body string) {
		s.memoryNotify(ctx, "memory.pressure", projectID, envID, resID, title, body)
	}
	s.registerSwapFile()
	type hostMemoryIn struct {
		Node string `query:"node" doc:"A node's id or name. Without it, or with server: the server's own machine."`
	}
	huma.Register(s.api, huma.Operation{OperationID: "get-host-memory", Method: http.MethodGet, Path: "/v1/instance/memory", Tags: []string{"Memory"},
		Summary: "A machine's memory and swap, and the pressure policy", Description: "Admins: a machine's memory, swap and memory pressure (PSI), what Kild makes of it (fine, tight or short, and why), what was done to make room, and the order services would be put to sleep in (memory.pressure.order). " +
			"swap says who manages it and which services have how much there. That is changed with update-node-settings. swapFile is for add-swap-file and remove-swap-file."},
		func(ctx context.Context, in *hostMemoryIn) (*struct{ Body HostMemoryView }, error) {
			_, err := s.instanceAdmin(ctx, authz.Read)
			node := ""
			if err == nil && in.Node != "" && in.Node != nodes.ServerID {
				var n *nodes.Node
				if n, err = s.nodes.Get(ctx, in.Node); err == nil {
					node = n.ID
				}
			}
			if err != nil {
				return nil, s.fail(err)
			}
			out, err := s.memoryView(ctx, node)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body HostMemoryView }{*out}, nil
		})
	huma.Register(s.api, huma.Operation{OperationID: "get-resource-swap", Method: http.MethodGet, Path: "/v1/resources/{id}/swap", Tags: []string{"Memory"},
		Summary: "How much swap a service may use", Description: "For each machine the service runs on now, or is paused on while it sleeps: how much of its memory a replica may move to swap there when memorySwap is auto, and how much it has there. Empty while it does neither."},
		func(ctx context.Context, in *resourceIn) (*struct{ Body resourceSwap }, error) {
			p, err := me(ctx)
			if err == nil {
				_, _, _, _, err = s.resource(ctx, p, authz.Read, in.ID)
			}
			if err != nil {
				return nil, s.fail(err)
			}
			on, err := s.deploy.SwapOf(ctx, in.ID)
			if err != nil {
				return nil, s.fail(err)
			}
			return &struct{ Body resourceSwap }{resourceSwap{on}}, nil
		})
}

var setOverLimitAfter = config.NewDuration("memory.over_limit.warn_after", 10*time.Minute, config.In(config.ScopeInstance, config.ScopeProject), config.GroupOf("Memory"),
	config.Desc("Warn after over the limit", "A service with an OOM kill threshold that stays above its memory limit (slowed down) this long gets a warning on its card and a notification."),
	config.UnitOf("ms"), config.Range(10_000, 7*86_400_000))

// overLimit tracks how long each replica has been above its soft limit and
// warns once per stretch (memory.over_limit), with a live
// resource.memory event for the card.
func (s *Server) overLimit(lb map[string]string, st telemetry.Stats) {
	if s.runops == nil || st.MemoryHighBytes == 0 {
		return
	}
	res, rep := lb[telemetry.LabelResource], lb[telemetry.LabelReplica]
	key := res + "/" + rep
	over := st.MemoryBytes > st.MemoryHighBytes
	o := &s.runops.over
	o.mu.Lock()
	if o.since == nil {
		o.since, o.warned = map[string]time.Time{}, map[string]bool{}
	}
	since, was := o.since[key]
	var warn, changed bool
	switch {
	case over && !was:
		o.since[key], changed = st.Time, true
	case !over && was:
		delete(o.since, key)
		delete(o.warned, key)
		changed = true
	case over && !o.warned[key] && st.Time.Sub(since) >= setOverLimitAfter.Get(s.cfg, config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: lb[telemetry.LabelProject]}}):
		o.warned[key], warn = true, true
	}
	o.mu.Unlock()
	envID, projectID := lb[telemetry.LabelEnvironment], lb[telemetry.LabelProject]
	ctx := context.Background()
	if changed || warn {
		ev := MemoryStateView{ResourceID: res, Replica: rep, OverLimit: over, LimitBytes: st.MemoryHighBytes, MemoryBytes: st.MemoryBytes, Warned: warn}
		if over {
			t := o.sinceOf(key)
			ev.Since = &t
		}
		if err := s.bus.Publish(ctx, store.NewEvent(ctx, domain.TopicEnv(envID), "resource.memory", res, ev)); err != nil {
			s.log.Debug("resource.memory event", "err", err)
		}
	}
	if warn {
		name := res
		if doc, _, err := s.index.state(ctx, envID); err == nil && doc.Resources[res] != nil {
			name = doc.Resources[res].Name
		}
		limit := humanSize(st.MemoryHighBytes)
		after := setOverLimitAfter.Get(s.cfg, config.Instance).Round(time.Minute)
		s.memoryNotify(ctx, "memory.over_limit", projectID, envID, res,
			fmt.Sprintf("%s has been over its %s memory limit for %s", name, limit, after),
			fmt.Sprintf("%s (replica %s) uses %s, above its %s limit, so the kernel is slowing it down and reclaiming its cache instead of killing it. "+
				"Raise memoryLimit in Settings → Resources, or check for a leak.", name, rep, humanSize(st.MemoryBytes), limit))
	}
}

// MemoryStateView is the resource.memory event: a replica went over or back under its soft limit.
type MemoryStateView struct {
	ResourceID  string     `json:"resourceId"`
	Replica     string     `json:"replica"`
	OverLimit   bool       `json:"overLimit"`
	Since       *time.Time `json:"since,omitempty"`
	LimitBytes  uint64     `json:"limitBytes"`
	MemoryBytes uint64     `json:"memoryBytes"`
	Warned      bool       `json:"warned" doc:"Over for memory.over_limit.warn_after: the card shows a warning and people were notified."`
}

type overState struct {
	mu     sync.Mutex
	since  map[string]time.Time
	warned map[string]bool
}

func (o *overState) sinceOf(key string) time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.since[key]
}

func humanSize(b uint64) string {
	switch {
	case b >= 1<<30:
		return strconv.FormatFloat(float64(b)/(1<<30), 'f', 2, 64) + " GiB"
	case b >= 1<<20:
		return strconv.FormatUint(b>>20, 10) + " MiB"
	}
	return strconv.FormatUint(b, 10) + " bytes"
}
