package gvisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// The addresses runsc takes away (D143). With --network=sandbox, every `runsc
// start` and `runsc restore` reads the addresses and routes of the interfaces
// in the workload's network namespace, hands them to its own network stack and
// deletes them from the host's interface (runsc/sandbox/network.go
// removeLinkAddresses), for good: nothing puts them back when the sandbox
// exits. An interface without an address is then skipped ("No usable IP
// addresses found for interface"), so a second start in the same namespace (a
// retry, a resume from a pause, a restore) comes up with loopback only. Docker
// makes a new namespace per start; Kild's network component makes one per
// attachment and it outlives the task. So c/gvisor remembers what a namespace
// held the first time it sees it addressed, and puts that back before any
// later start finds it stripped.

// nsAddr is one address of an interface, as `ip addr replace` takes it.
type nsAddr struct {
	Dev   string `json:"dev"`
	Local string `json:"local"` // with its prefix length: 10.89.0.2/24
	Scope string `json:"scope"` // global | link | host
}

// nsRoute is one route that does not come back with its address (not the kernel's own).
type nsRoute struct {
	Dst string `json:"dst"` // "default" or a prefix
	Via string `json:"via,omitempty"`
	Dev string `json:"dev"`
	V6  bool   `json:"v6,omitempty"`
}

// nsState is what a network namespace's non-loopback interfaces hold.
type nsState struct {
	Path   string    `json:"path"`
	Addrs  []nsAddr  `json:"addrs"`
	Routes []nsRoute `json:"routes"`
}

// parseNetns reads `ip -j addr show`, `ip -j -4 route show` and `ip -j -6 route show`.
func parseNetns(addrs, routes4, routes6 []byte) (nsState, error) {
	var st nsState
	var ifs []struct {
		Name  string   `json:"ifname"`
		Flags []string `json:"flags"`
		Addr  []struct {
			Local  string `json:"local"`
			Prefix int    `json:"prefixlen"`
			Scope  string `json:"scope"`
		} `json:"addr_info"`
	}
	if err := json.Unmarshal(addrs, &ifs); err != nil {
		return st, fmt.Errorf("read `ip -j addr show`: %w", err)
	}
	loop := map[string]bool{}
	for _, i := range ifs {
		if slices.Contains(i.Flags, "LOOPBACK") {
			loop[i.Name] = true
			continue
		}
		for _, a := range i.Addr {
			if a.Local != "" {
				st.Addrs = append(st.Addrs, nsAddr{Dev: i.Name, Local: fmt.Sprintf("%s/%d", a.Local, a.Prefix), Scope: a.Scope})
			}
		}
	}
	for n, raw := range [][]byte{routes4, routes6} {
		var rs []struct {
			Dst      string `json:"dst"`
			Gateway  string `json:"gateway"`
			Dev      string `json:"dev"`
			Protocol string `json:"protocol"`
		}
		if err := json.Unmarshal(raw, &rs); err != nil {
			return st, fmt.Errorf("read `ip -j route show`: %w", err)
		}
		for _, r := range rs {
			// The kernel's own routes (an address's subnet, router advertisements) return with the address.
			if r.Dev == "" || loop[r.Dev] || r.Dst == "" || r.Protocol == "kernel" || r.Protocol == "ra" {
				continue
			}
			st.Routes = append(st.Routes, nsRoute{Dst: r.Dst, Via: r.Gateway, Dev: r.Dev, V6: n == 1})
		}
	}
	return st, nil
}

// addressed: some interface still has an address workloads are reached at.
// After runsc took them, none has any address at all.
func (s nsState) addressed() bool {
	return slices.ContainsFunc(s.Addrs, func(a nsAddr) bool { return a.Scope == "global" })
}

// restore is the `ip` commands that put the addresses and routes back.
func (s nsState) restore() [][]string {
	var out [][]string
	for _, a := range s.Addrs {
		c := []string{"addr", "replace", a.Local, "dev", a.Dev}
		if a.Scope == "link" || a.Scope == "host" {
			c = append(c, "scope", a.Scope)
		}
		if strings.Contains(a.Local, ":") {
			c = append(append([]string{"-6"}, c...), "nodad")
		}
		out = append(out, c)
	}
	for _, r := range s.Routes {
		c := []string{"route", "replace", r.Dst}
		if r.Via != "" {
			c = append(c, "via", r.Via)
		}
		c = append(c, "dev", r.Dev)
		if r.V6 {
			c = append([]string{"-6"}, c...)
		}
		out = append(out, c)
	}
	return out
}

func (s nsState) summary() string {
	var parts []string
	for _, a := range s.Addrs {
		if a.Scope == "global" {
			parts = append(parts, a.Local+" on "+a.Dev)
		}
	}
	for _, r := range s.Routes {
		if r.Dst == "default" && r.Via != "" {
			parts = append(parts, "default route via "+r.Via)
		}
	}
	return strings.Join(parts, ", ")
}

// keepNetns decides what a start does with the namespace at path: now is what
// it holds, saved what it held when it was last seen addressed. An addressed
// namespace is remembered (a new attachment wins over what was saved); a
// stripped one gets the commands that put the saved state back.
func keepNetns(path string, now nsState, saved *nsState) (remember *nsState, cmds [][]string) {
	if now.addressed() {
		now.Path = path
		return &now, nil
	}
	if saved != nil && saved.Path == path && saved.addressed() {
		return nil, saved.restore()
	}
	return nil, nil
}

// keepNetwork runs before every start of a workload in netns: it returns the
// lines for the workload's log. It never stops the start.
func (h *hooks) keepNetwork(handle, netns string) []string {
	s := h.s.Load()
	if s == nil || netns == "" || !s.keepNet || s.network != "sandbox" || s.stateDir == "" || runtime.GOOS != "linux" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.netTimeout)
	defer cancel()
	dir := filepath.Join(s.stateDir, "netns")
	file := filepath.Join(dir, handle+".json")
	now, err := readNetns(ctx, netns)
	if err != nil {
		return []string{fmt.Sprintf("could not read the addresses of this workload's network namespace %s before the start (%v). gVisor takes them off its interface every time it starts, so if an earlier start in it failed, "+
			"this one comes up with loopback only. Install iproute2 on this host (apt-get install iproute2), or turn keepNetworkAddresses off in the c/gvisor settings to stop checking", netns, err)}
	}
	var saved *nsState
	if data, err := os.ReadFile(file); err == nil {
		var st nsState
		if json.Unmarshal(data, &st) == nil {
			saved = &st
		}
	}
	remember, cmds := keepNetns(netns, now, saved)
	if remember != nil {
		pruneNetns(dir)
		if data, err := json.Marshal(remember); err == nil && os.MkdirAll(dir, 0o700) == nil {
			_ = os.WriteFile(file, data, 0o600)
		}
		return nil
	}
	if cmds == nil {
		return []string{fmt.Sprintf("this workload's network namespace %s has no address on any interface, and c/gvisor never saw it with one, so it starts with loopback only. "+
			"Detach and attach its network again: redeploy the service, or delete the sandbox and create it again", netns)}
	}
	for _, c := range cmds {
		if _, err := ipIn(ctx, netns, c...); err != nil {
			return []string{fmt.Sprintf("could not put back this workload's network addresses (%s) that an earlier gVisor start took off its interface: `ip %s` in %s failed: %v. "+
				"It starts with loopback only. Detach and attach its network again: redeploy the service, or delete the sandbox and create it again", saved.summary(), strings.Join(c, " "), netns, err)}
		}
	}
	return []string{fmt.Sprintf("put back this workload's network addresses (%s): gVisor takes them off the namespace's interface every time it starts, and this namespace was started in before", saved.summary())}
}

// pruneNetns forgets namespaces that are gone (their attachment was detached).
func pruneNetns(dir string) {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var st nsState
		if json.Unmarshal(data, &st) != nil || st.Path == "" {
			_ = os.Remove(p)
		} else if _, err := os.Stat(st.Path); os.IsNotExist(err) {
			_ = os.Remove(p)
		}
	}
}

// readNetns reads what the namespace's interfaces hold.
func readNetns(ctx context.Context, netns string) (nsState, error) {
	var out [3][]byte
	for i, args := range [][]string{{"-j", "addr", "show"}, {"-j", "-4", "route", "show"}, {"-j", "-6", "route", "show"}} {
		b, err := ipIn(ctx, netns, args...)
		if err != nil {
			return nsState{}, err
		}
		out[i] = b
	}
	return parseNetns(out[0], out[1], out[2])
}
