package api

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/store"
)

// Public TCP and UDP ports (docs/06 "TCP and UDP ports"): a service's
// domains list may hold {kind: tcp|udp, port, publicPort}. The server owns
// the public port: it is picked from the pool (ui.forms.domains.tcp_port_min
// … tcp_port_max) when the client sends none, kept when the service already
// has it (sticky), and refused when another service of the instance uses it
// in the same protocol, or another program on this host listens on it.

var setPortHostCheck = config.NewBool("net.ports.check_host", true,
	config.Desc("Check public ports on this host", "Before a public TCP or UDP port is given to a service, make sure no other program on this host listens on it. Turn off when routers run on other machines."),
	config.IsAdvanced())

type portKey struct {
	proto string
	port  int
}

// usedPorts lists the public ports every head revision (and this draft) gives out, by owner resource.
func (s *Server) usedPorts(ctx context.Context, tx store.Tx, envID string, draft *domain.Document) (map[portKey]string, error) {
	used := map[portKey]string{}
	add := func(doc *domain.Document) {
		for rid, r := range doc.Resources {
			if r == nil {
				continue
			}
			list, _ := specOf(r).Config["domains"].([]any)
			for _, raw := range list {
				m, _ := raw.(map[string]any)
				kind, _ := m["kind"].(string)
				if pp := int(cfgNum(m, "publicPort")); (kind == "tcp" || kind == "udp") && pp > 0 {
					used[portKey{kind, pp}] = rid
				}
			}
		}
	}
	var projects []string
	for page := (store.Page{Limit: 500}); ; {
		list, err := tx.ListProjects(ctx, store.ProjectFilter{}, page)
		if err != nil {
			return nil, err
		}
		for _, p := range list.Items {
			projects = append(projects, p.ID)
		}
		if list.Next == "" {
			break
		}
		page.After = list.Next
	}
	if len(projects) > 0 {
		envs, err := tx.ListEnvironments(ctx, projects...)
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(envs))
		for _, e := range envs {
			if e.ID != envID {
				ids = append(ids, e.ID)
			}
		}
		heads, err := tx.HeadDocuments(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, h := range heads {
			add(h.Document)
		}
	}
	add(draft)
	return used, nil
}

// hostFree reports whether nothing on this host listens on the port.
func hostFree(proto string, port int) bool {
	addr := net.JoinHostPort("", strconv.Itoa(port))
	if proto == "udp" {
		c, err := net.ListenPacket("udp", addr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// preparePorts fills and checks the public ports of a domains edit in rp.Config.
func (s *Server) preparePorts(ctx context.Context, tx store.Tx, e *domain.Environment, draft *domain.Document, id string, rp *ResourcePatch) error {
	list, ok := rp.Config["domains"].([]any)
	if !ok {
		return nil
	}
	var mine []map[string]any
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok {
			if k, _ := m["kind"].(string); k == "tcp" || k == "udp" {
				mine = append(mine, m)
			}
		}
	}
	if len(mine) == 0 {
		return nil
	}
	used, err := s.usedPorts(ctx, tx, e.ID, draft)
	if err != nil {
		return err
	}
	had := map[portKey]bool{} // this service's ports already: sticky, not re-checked on the host
	for k, rid := range used {
		if rid == id {
			had[k] = true
			delete(used, k)
		}
	}
	chain := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: e.ProjectID}, {Scope: config.ScopeEnvironment, ID: e.ID}}
	lo, hi := config.UIDomainsTCPMin.Get(s.cfg, chain), config.UIDomainsTCPMax.Get(s.cfg, chain)
	hi = max(hi, lo)
	checkHost := setPortHostCheck.Get(s.cfg, config.Instance)
	free := func(k portKey) bool {
		_, taken := used[k]
		return !taken && (had[k] || !checkHost || hostFree(k.proto, k.port))
	}
	prev := map[portKey]int{} // (kind, inner port) → the public port it has now: an edit without publicPort keeps it
	if r := draft.Resources[id]; r != nil {
		list, _ := specOf(r).Config["domains"].([]any)
		for _, raw := range list {
			m, _ := raw.(map[string]any)
			kind, _ := m["kind"].(string)
			if pp := int(cfgNum(m, "publicPort")); pp > 0 {
				prev[portKey{kind, int(cfgNum(m, "port"))}] = pp
			}
		}
	}
	for _, m := range mine {
		kind, _ := m["kind"].(string)
		inner := int(cfgNum(m, "port"))
		if inner < 1 || inner > 65535 {
			return fmt.Errorf("%w: a %s port needs the port inside the service (1–65535)", store.ErrInvalid, kind)
		}
		k := portKey{kind, int(cfgNum(m, "publicPort"))}
		if pp := prev[portKey{kind, inner}]; k.port == 0 && pp > 0 && free(portKey{kind, pp}) {
			k.port = pp
			m["publicPort"] = pp
		}
		if k.port == 0 {
			for try := 0; try < 200; try++ {
				if c := (portKey{kind, lo + rand.IntN(hi-lo+1)}); free(c) { //nolint:gosec // not security sensitive
					k = c
					break
				}
			}
			if k.port == 0 {
				return problem(http.StatusConflict, "ports_exhausted", "No free public port",
					fmt.Sprintf("Every %s port between %d and %d is taken. Widen the range (ui.forms.domains.tcp_port_min/max) or remove unused ports.", kind, lo, hi))
			}
			m["publicPort"] = k.port
		} else if !free(k) {
			if rid, ok := used[k]; ok {
				name := rid
				if r := draft.Resources[rid]; r != nil {
					name = r.Name
				}
				return problem(http.StatusConflict, "port_taken", "Public port taken",
					fmt.Sprintf("%s port %d is already published by “%s”. Leave publicPort empty to get a free one, or pick another.", kind, k.port, name))
			}
			return problem(http.StatusConflict, "port_in_use", "Port in use on this host",
				fmt.Sprintf("Another program on this host listens on %s port %d (find it with `ss -lnp 'sport = :%d'`). Leave publicPort empty to get a free one.", kind, k.port, k.port))
		}
		used[k] = id
	}
	return nil
}
