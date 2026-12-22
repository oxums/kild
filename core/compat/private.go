package compat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// The private side (D316): in every environment with a connection string,
// Kild listens on the network's gateway address, which only that network's
// workloads reach, and the network answers kv-<hostname>.internal and
// kild-queue.internal with it. A listener belongs to one environment, so a key of
// another environment is refused whatever name was used.

// NodeService is a name of the environment's network that leads to Kild.
type NodeService struct {
	Aliases    []string
	Port       int // the port clients use
	TargetPort int // the port Kild listens on
}

// The ports clients use.
const (
	RedisPort = 6379
	SQSPort   = 80
)

type private struct {
	addrs     map[domain.ResourceKind]string // kind → address listened on
	listeners map[domain.ResourceKind]net.Listener
	exposed   bool
}

// QueueAlias is the private name of the SQS endpoint. QueueShort is a second
// one, for people who type it, as long as no service has it.
const (
	QueueAlias = "kild-queue"
	QueueShort = "queue"
)

// Alias is a store's private name. A long hostname is cut to fit one DNS label
// (63 bytes), with a hash of the whole so two stores never share a name.
func Alias(host string) string {
	const pre, most = "kv-", 63
	if len(pre)+len(host) <= most {
		return pre + host
	}
	sum := sha256.Sum256([]byte(host))
	end := "-" + hex.EncodeToString(sum[:4])
	return pre + strings.TrimRight(host[:most-len(pre)-len(end)], "-") + end
}

// Clash is a service of a document that has a private name a connection
// string needs ("" when none): the two would answer for each other.
func Clash(doc *domain.Document) (service, host, resource string) {
	hosts := domain.EffectiveHostnames(doc)
	owner := map[string]string{} // private name → store or queue
	for id, r := range doc.Resources {
		if r == nil || !ConfigOf(r).Enabled {
			continue
		}
		switch r.Kind {
		case domain.KindKV:
			owner[Alias(hosts[id])] = r.Name
		case domain.KindQueue:
			owner[QueueAlias] = r.Name
		}
	}
	for id, r := range doc.Resources {
		if r != nil && r.Kind == domain.KindService && owner[hosts[id]] != "" {
			return r.Name, hosts[id], owner[hosts[id]]
		}
	}
	return "", "", ""
}

// shortFree reports whether the name queue belongs to no service (a queue
// resource called queue has it too, but no address on the network).
func shortFree(doc *domain.Document, hosts map[string]string) bool {
	for id, h := range hosts {
		if h == QueueShort && doc.Resources[id].Kind == domain.KindService {
			return false
		}
	}
	return true
}

// services are the names an environment's document needs.
func (s *Service) services(doc *domain.Document, ch config.Chain) []NodeService {
	hosts := domain.EffectiveHostnames(doc)
	var kv []string
	queue := false
	for id, r := range doc.Resources {
		if r == nil || !ConfigOf(r).Enabled || s.Forbidden(r.Kind, ch) != "" {
			continue
		}
		switch r.Kind {
		case domain.KindKV:
			kv = append(kv, Alias(hosts[id]))
		case domain.KindQueue:
			queue = true
		}
	}
	slices.Sort(kv)
	var out []NodeService
	if len(kv) > 0 {
		out = append(out, NodeService{Aliases: kv, Port: RedisPort, TargetPort: SetKVPort.Get(s.cfg, config.Instance)})
	}
	if queue {
		names := []string{QueueAlias}
		if shortFree(doc, hosts) {
			names = append(names, QueueShort)
		}
		out = append(out, NodeService{Aliases: names, Port: SQSPort, TargetPort: SetQueuePort.Get(s.cfg, config.Instance)})
	}
	return out
}

// reconcile makes an environment's first keys, names and listeners match its head document.
func (s *Service) reconcile(ctx context.Context, envID string) {
	err := s.reconcileEnv(ctx, envID)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.mu.Lock()
	fresh := s.warned[envID] != msg
	if msg == "" {
		delete(s.warned, envID)
	} else {
		s.warned[envID] = msg
	}
	s.mu.Unlock()
	if err != nil && fresh && ctx.Err() == nil {
		s.log.Warn("connection strings", "environment", envID, "err", err)
	}
}

// Problem is why an environment's private names do not work ("" when they do).
func (s *Service) Problem(envID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.warned[envID]
}

func (s *Service) reconcileEnv(ctx context.Context, envID string) error {
	pid := ""
	doc, err := s.o.Head(ctx, envID)
	if err == nil {
		pid, err = s.o.Project(ctx, envID)
	}
	if errors.Is(err, store.ErrNotFound) {
		doc = domain.NewDocument() // gone: close what it had
	} else if err != nil {
		return err // not known now: what is open stays open
	}
	ch := (&Resource{Project: pid, Env: envID}).Chain()
	var errs []error
	for id, r := range doc.Resources {
		if r == nil || r.Kind != domain.KindKV && r.Kind != domain.KindQueue || !ConfigOf(r).Enabled {
			continue
		}
		if err := s.ensure(ctx, &Resource{ID: id, Env: envID, Project: pid, Name: r.Name, Kind: r.Kind}); err != nil {
			errs = append(errs, fmt.Errorf("the first key of %s: %w", r.Name, err))
		}
	}
	want := s.services(doc, ch)
	s.mu.Lock()
	p := s.priv[envID]
	s.mu.Unlock()
	if p == nil {
		if len(want) == 0 {
			return errors.Join(errs...)
		}
		p = &private{addrs: map[domain.ResourceKind]string{}, listeners: map[domain.ResourceKind]net.Listener{}}
		s.mu.Lock()
		s.priv[envID] = p
		s.mu.Unlock()
	}
	gw := ""
	if s.o.Expose != nil && (len(want) > 0 || p.exposed) {
		ectx, cancel := context.WithTimeout(ctx, SetNetworkTimeout.Get(s.cfg, config.Instance))
		gw, err = s.o.Expose(ectx, envID, want)
		cancel()
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("the private names of this environment's connection strings are not set up: %w", err))...)
		}
		p.exposed = len(want) > 0
	}
	open := map[domain.ResourceKind]string{}
	for _, w := range want {
		kind := domain.KindKV
		if w.Port == SQSPort {
			kind = domain.KindQueue
		}
		if gw != "" {
			open[kind] = net.JoinHostPort(gw, strconv.Itoa(w.TargetPort))
		}
	}
	for kind, ln := range p.listeners {
		if open[kind] != p.addrs[kind] {
			_ = ln.Close()
			delete(p.listeners, kind)
			delete(p.addrs, kind)
		}
	}
	for kind, addr := range open {
		if p.listeners[kind] != nil || s.o.Serve[kind] == nil {
			continue
		}
		ln, err := s.o.Listen(addr)
		if err != nil {
			set := SetKVPort.Key
			if kind == domain.KindQueue {
				set = SetQueuePort.Key
			}
			errs = append(errs, fmt.Errorf("cannot listen on %s for this environment's connection strings: %w. If another program uses the port, set %s to a free one and restart Kild", addr, err, set))
			continue
		}
		p.listeners[kind], p.addrs[kind] = ln, addr
		go s.o.Serve[kind](ln, envID)
	}
	if len(want) == 0 {
		s.mu.Lock()
		delete(s.priv, envID)
		s.mu.Unlock()
	}
	return errors.Join(errs...)
}

func (s *Service) closePrivate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.priv {
		for _, ln := range p.listeners {
			_ = ln.Close()
		}
	}
}
