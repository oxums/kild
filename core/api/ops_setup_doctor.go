package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/danielgtaylor/huma/v2"

	"github.com/lu2000luk/kild/core/agent"
	"github.com/lu2000luk/kild/core/auth"
	"github.com/lu2000luk/kild/core/authz"
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/doctor"
	"github.com/lu2000luk/kild/core/gates"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

// doctorProbe inspects the host; tests replace it with a fake.
var doctorProbe = doctor.Default

var setBundleLogLines = config.NewInt("doctor.bundle.log_lines", 50,
	config.Desc("Bundle log lines", "How many recent log lines per component the diagnostic bundle includes."),
	config.Range(0, 10_000), config.GroupOf("doctor"), config.IsAdvanced())

// instanceAdmin returns the caller if they are an instance owner or admin and
// their token, if it is one, may do act to the instance.
func (s *Server) instanceAdmin(ctx context.Context, act authz.Action) (*auth.Principal, error) {
	p, err := me(ctx)
	if err != nil {
		return nil, err
	}
	if !p.IsAdmin() {
		return nil, problem(http.StatusForbidden, "admin_only", "Only instance admins can do this",
			"It is about the whole server and not one project. Ask an owner or admin to do it, or to make you an admin in Settings › Users.")
	}
	return p, tokenMay(p, act)
}

// tokenMay refuses a token that may not do act to the instance, though its owner may.
func tokenMay(p *auth.Principal, act authz.Action) error {
	if authz.Admin(p, act) {
		return nil
	}
	return problem(http.StatusForbidden, "token_limited", "This token may not do this",
		"It belongs to an instance admin, but it is limited to a project or to some scopes. Use a personal token that has no scopes, or one with the scope instance:"+string(act)+".")
}

// doctorReport runs the selected check groups.
func (s *Server) doctorReport(ctx context.Context, groups []string, domain string) doctor.Report {
	var probeGroups []string
	for _, g := range groups {
		if g != doctor.GroupComponents {
			probeGroups = append(probeGroups, g)
		}
	}
	r := doctor.Report{At: time.Now().UTC(), Checks: []doctor.Check{}}
	if len(probeGroups) > 0 {
		r = doctorProbe().Run(ctx, doctor.Options{DataDir: s.dataDir, Groups: probeGroups, Domain: domain, Limits: doctor.LimitsFrom(s.cfg), AgentStateDir: agent.StateDir(s.cfg)})
	} else {
		r.Host = doctorProbe().Host(s.dataDir)
	}
	if slices.Contains(groups, doctor.GroupComponents) && s.host != nil {
		r.Checks = append(r.Checks, doctor.ComponentChecks(s.host.List())...)
		names := map[string]string{}
		for _, snap := range s.host.List() {
			names[snap.ID] = snap.Name
		}
		used, err := s.gates.GitHubApprovalsAnywhere(ctx)
		if err != nil {
			used = true // cannot tell: warn rather than hide a broken feature
		}
		r.Checks = append(r.Checks, accessChecks(s.gates.AllAccess(ctx, false), names, used)...)
		r.Checks = append(r.Checks, s.selfTestChecks(ctx)...)
		r.Checks = append(r.Checks, s.nodeDoctor(ctx)...)
		r.Checks = append(r.Checks, s.gpuDoctor(ctx)...)
	}
	return r
}

var setSelfTestTimeout = config.NewDuration("doctor.selftest.timeout", 60*time.Second,
	config.Desc("Component self-test timeout", "How long the doctor waits for all container backends to answer with their own check of the host (c/gvisor boots throwaway sandboxes; it reuses a passing result for its bootCheckCacheSeconds)."),
	config.UnitOf("ms"), config.Range(100, 600_000), config.GroupOf("doctor"), config.IsAdvanced())

// selfTestChecks asks every running container backend for its own check of
// the host (doctor.SelfTestAttr in its fingerprint: c/gvisor's boot check,
// D143). A backend that reports none adds nothing.
func (s *Server) selfTestChecks(ctx context.Context) []doctor.Check {
	limit := setSelfTestTimeout.Get(s.cfg, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var ids [][2]string // id, name
	for _, snap := range s.host.List() {
		if strings.HasPrefix(snap.Component, deploy.KindContainer+"/") && (snap.State == component.StateHealthy || snap.State == component.StateServing) {
			ids = append(ids, [2]string{snap.ID, snap.Name})
		}
	}
	if ac, ok := s.agent.(agentComponents); ok {
		list, _ := ac.Components(ctx) // unreachable: the agent's own checks say so
		for _, ci := range list {
			if strings.HasPrefix(ci.Component, deploy.KindContainer+"/") {
				ids = append(ids, [2]string{deploy.AgentID("", ci.Name), ci.Name})
			}
		}
	}
	comps := &deploy.HostComponents{Host: s.host, Store: s.st, Agent: s.agent, Nodes: s.nodes, Fleet: s.fleet, Logins: s.regLogins()}
	out := []doctor.Check{}
	for _, in := range ids {
		c, err := comps.Container(in[0])
		if err != nil {
			continue
		}
		res, err := c.Fingerprint(ctx, connect.NewRequest(&containerv1.FingerprintRequest{}))
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			out = append(out, doctor.Check{ID: "component." + in[0] + ".selftest", Group: doctor.GroupComponents, Title: in[1] + ": boot check", Status: doctor.Skip, Value: "no answer in time",
				Detail: fmt.Sprintf("%s did not finish its own check of the host within %s (doctor.selftest.timeout).", in[1], limit),
				Fix:    "Run the doctor again (a passing result is reused), or raise doctor.selftest.timeout in Settings."})
			break
		}
		if err != nil {
			continue // not running or older than this server: its component check says so
		}
		if chk, ok := doctor.SelfTest(in[0], in[1], res.Msg.GetAttributes()[doctor.SelfTestAttr]); ok {
			out = append(out, chk)
		}
	}
	return out
}

// accessChecks reports approve-from-GitHub's permission per source provider
// (gates.SourceAccess, cached for gates.github.access_recheck). A missing
// permission warns only when some project turned approve-from-GitHub on
// (used); otherwise it is noted as skipped, so an unused feature does not
// make `kild doctor` exit 2.
func accessChecks(list []*gates.SourceAccess, names map[string]string, used bool) []doctor.Check {
	out := []doctor.Check{}
	for _, a := range list {
		c := doctor.Check{ID: "component." + a.InstanceID + ".approval_checks", Group: doctor.GroupComponents,
			Title: firstNonEmpty(names[a.InstanceID], a.InstanceID) + ": approve from GitHub", Value: a.Permission}
		switch {
		case a.Ready:
			c.Status, c.Value = doctor.OK, a.Permission+" granted"
		case a.Error != "":
			c.Status, c.Value, c.Detail = doctor.Warn, "not checked", "Kild could not ask GitHub whether the App has "+a.Permission+": "+a.Error
			c.Fix = "Fix the cause above, then run `kild sources --check` (or Check again in Settings › GitHub)."
		case a.Pending == gates.PendingApp:
			c.Status, c.Value, c.Detail = doctor.Warn, "App lacks "+a.Permission, a.Help
			c.Fix = "The App's owner adds Checks: Read and write at " + a.AppSettingsURL + ", then each installation accepts it; then run `kild sources --check`."
		default:
			c.Status, c.Value, c.Detail = doctor.Warn, "installations have not accepted "+a.Permission, a.Help
			c.Fix = "An owner of each installation accepts the new permission on its GitHub settings page (links above); then run `kild sources --check`."
		}
		if c.Status == doctor.Warn && !used {
			c.Status = doctor.Skip
			c.Detail = "No project uses approve from GitHub (gates.github.approvals), so this is only a note. " + c.Detail
		}
		out = append(out, c)
	}
	return out
}

func (s *Server) registerDoctor() {
	tags := []string{"Doctor"}
	type doctorIn struct {
		Group  []string `query:"group" doc:"Check groups (repeat or comma-separate): host, network, components. Default: all three. network makes outbound requests (public address lookup, DNS) and takes up to doctor.network.timeout per check."`
		Domain string   `query:"domain" maxLength:"253" doc:"With network: also check that this domain and *.domain resolve to this host's public address."`
	}
	groupsOf := func(in []string) ([]string, error) {
		gs := splitList(in)
		if len(gs) == 0 {
			return []string{doctor.GroupHost, doctor.GroupNetwork, doctor.GroupComponents}, nil
		}
		for _, g := range gs {
			if g != doctor.GroupHost && g != doctor.GroupNetwork && g != doctor.GroupComponents {
				return nil, problem(http.StatusUnprocessableEntity, "invalid_group", "Unknown check group",
					fmt.Sprintf("%q is not a check group. Use host, network or components.", g))
			}
		}
		return gs, nil
	}

	huma.Register(s.api, huma.Operation{OperationID: "run-doctor", Method: http.MethodGet, Path: "/v1/admin/doctor", Tags: tags,
		Summary: "Check the host and components (admins)",
		Description: "Runs the doctor: host facts (OS, architecture, CPU, memory, disk, cgroup v2, KVM, systemd, firewall), ingress ports, the public address, " +
			"optionally a domain's DNS, and each component's health. Every check that isn't ok carries a `detail` (what and why) and a `fix` (how, as prose); when a shell command fixes it, `command` holds only that command, ready to copy. " +
			"The setup wizard's host and reachability steps use it too. Thresholds: doctor.* settings."},
		func(ctx context.Context, in *doctorIn) (*struct{ Body doctor.Report }, error) {
			p, err := s.instanceAdmin(ctx, authz.Read)
			if err != nil {
				return nil, s.fail(err)
			}
			groups, err := groupsOf(in.Group)
			if err != nil {
				return nil, err
			}
			if ofPeer(p) && (in.Domain != "" || slices.Contains(groups, doctor.GroupNetwork)) { // it looks names up in this network
				return nil, problem(http.StatusForbidden, "peer_token", "Not for another Kild's Instances page", "It may ask for the groups host and components, and for no domain. Run the network checks on this instance itself.")
			}
			return &struct{ Body doctor.Report }{s.doctorReport(ctx, groups, in.Domain)}, nil
		})

	type bundleOut struct {
		ContentType        string `header:"Content-Type"`
		ContentDisposition string `header:"Content-Disposition"`
		Body               []byte
	}
	huma.Register(s.api, huma.Operation{OperationID: "doctor-bundle", Method: http.MethodGet, Path: "/v1/admin/doctor/bundle", Tags: tags,
		Summary: "Download a diagnostic bundle (admins)",
		Description: "One plain-text file for support: every doctor check, host facts, settings that differ from their defaults, component states and their recent logs. " +
			"Secrets, tokens, passwords, keys and recovery codes are redacted; secret settings are left out entirely. Read it before sharing."},
		func(ctx context.Context, in *doctorIn) (*bundleOut, error) {
			if _, err := s.instanceAdmin(ctx, authz.Manage); err != nil {
				return nil, s.fail(err)
			}
			groups, err := groupsOf(in.Group)
			if err != nil {
				return nil, err
			}
			r := s.doctorReport(ctx, groups, in.Domain)
			b := doctor.Bundle(s.version, r, s.bundleSections()...)
			return &bundleOut{ContentType: "text/plain; charset=utf-8",
				ContentDisposition: fmt.Sprintf(`attachment; filename="kild-diagnostics-%s.txt"`, r.At.Format("20060102-150405")), Body: b}, nil
		})
}

// bundleSections: changed settings (never secret ones), components and their logs.
func (s *Server) bundleSections() []doctor.Section {
	var set strings.Builder
	secret := map[string]bool{}
	for _, d := range config.Defs(false) {
		secret[d.Key] = d.Secret
	}
	for _, v := range s.cfg.ResolveAll(config.Instance, false) {
		if v.Source == config.FromDefault || secret[v.Key] {
			continue
		}
		val, _ := json.Marshal(v.Value)
		fmt.Fprintf(&set, "%s = %s  (%s)\n", v.Key, val, v.Source)
	}
	out := []doctor.Section{{Title: "settings (changed from default)", Body: set.String()}}
	if s.host == nil {
		return out
	}
	n := setBundleLogLines.Get(s.cfg, config.Instance)
	for _, snap := range s.host.List() {
		j, _ := json.MarshalIndent(snap, "", "  ")
		var b strings.Builder
		b.Write(j)
		if lines, err := s.host.Logs(snap.ID); err == nil && n > 0 {
			b.WriteString("\n-- recent log --\n")
			for _, l := range lines[max(0, len(lines)-n):] {
				line, _ := json.Marshal(l)
				b.Write(line)
				b.WriteByte('\n')
			}
		}
		out = append(out, doctor.Section{Title: "component " + snap.Name + " (" + snap.ID + ")", Body: b.String()})
	}
	return out
}
