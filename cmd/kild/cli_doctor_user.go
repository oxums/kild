package main

// kild doctor in user mode (plan section 1, D185): checks this CLI, not a
// host. The CLI and its mode, the config file, each linked instance in
// parallel (reachable and TLS through the transport error catalogue, signed
// in, token expiry, version skew, clock skew from the Date header), and
// another kild earlier or later on PATH.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/doctor"
	upd "github.com/lu2000luk/kild/core/update"
)

// userDoctor builds the user-mode report.
func userDoctor(ctx context.Context) doctor.Report {
	var checks []doctor.Check
	add := func(c doctor.Check) { checks = append(checks, c) }
	mode, _ := detectMode()
	add(doctor.Check{ID: "cli.version", Group: doctor.GroupHost, Title: "kild CLI", Status: doctor.OK,
		Value: versionString() + ", " + runtime.GOOS + "/" + runtime.GOARCH + ", " + mode.Mode + " mode (" + mode.Why + ")"})

	cfg, err := loadConfig()
	if err != nil {
		var ce *cliError
		errors.As(err, &ce)
		c := doctor.Check{ID: "cli.config", Group: doctor.GroupHost, Title: "CLI config", Status: doctor.Fail, Value: cliConfigPath(), Detail: err.Error()}
		if ce != nil {
			c.Fix, c.Command = ce.Fix, ce.Cmd
		}
		return doctor.Report{Checks: append(checks, c)}
	}
	cc := doctor.Check{ID: "cli.config", Group: doctor.GroupHost, Title: "CLI config", Status: doctor.OK, Value: cfg.path}
	if fi, err := os.Stat(cfg.path); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		cc.Status, cc.Detail = doctor.Warn, "Other users on this machine can read it ("+fi.Mode().Perm().String()+"), and it holds your tokens."
		cc.Fix, cc.Command, cc.Offer = "Make it private:", "chmod 600 "+cfg.path, doctor.OfferYes
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		cc.Value += " (WSL: the Windows kild.exe keeps its own config and instances)"
	}
	add(cc)
	add(pathCheck())

	ids := cfg.ids()
	if len(ids) == 0 {
		add(doctor.Check{ID: "cli.instances", Group: doctor.GroupNetwork, Title: "Linked instances", Status: doctor.Warn, Value: "none",
			Detail: "Commands need an instance to talk to.", Fix: "Link one (a browser sign-in):", Command: "kild link https://your-kild-server"})
		return doctor.Report{Checks: checks}
	}
	probe, err := time.ParseDuration(cliSetting("cli.instances.probe_timeout", "3s"))
	if err != nil || probe <= 0 {
		probe = 3 * time.Second
	}
	per := make([][]doctor.Check, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() { per[i] = instanceChecks(ctx, cfg, id, probe) })
	}
	wg.Wait()
	for _, cs := range per {
		checks = append(checks, cs...)
	}
	return doctor.Report{Checks: checks}
}

// pathCheck warns when several kild binaries are on PATH: the first one wins,
// which may not be the one kild update replaces.
func pathCheck() doctor.Check {
	c := doctor.Check{ID: "cli.path", Group: doctor.GroupHost, Title: "kild on PATH", Status: doctor.OK}
	self, _ := os.Executable()
	self, _ = filepath.EvalSymlinks(self)
	name := "kild"
	if runtime.GOOS == "windows" {
		name = "kild.exe"
	}
	var found []string
	seen := map[string]bool{}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err != nil || fi.IsDir() {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			real = p
		}
		if !seen[strings.ToLower(real)] {
			seen[strings.ToLower(real)] = true
			found = append(found, p)
		}
	}
	switch {
	case len(found) == 0:
		c.Status, c.Value = doctor.Warn, "not found"
		c.Detail = "This kild (" + self + ") is not in a directory on PATH, so new terminals won't find it."
		c.Fix = "Add its directory to PATH (install.sh --cli and install.ps1 print the line)."
	case len(found) == 1:
		c.Value = found[0]
	default:
		c.Status, c.Value = doctor.Warn, fmt.Sprintf("%d copies", len(found))
		c.Detail = "Several kild binaries are on PATH: " + strings.Join(found, ", ") + ". The first one runs, which may not be the one kild update replaces."
		c.Fix = "Remove the ones you don't use, or check which one runs:"
		c.Command = "which -a kild"
		if runtime.GOOS == "windows" {
			c.Command = "where.exe kild"
		}
	}
	return c
}

// instanceChecks checks one linked instance: reachable, signed in, versions and clock.
func instanceChecks(ctx context.Context, cfg *cliConfig, id string, probe time.Duration) []doctor.Check {
	in := cfg.Instances[id]
	title := func(s string) string { return id + ": " + s }
	reach := doctor.Check{ID: "instance." + id + ".reachable", Group: doctor.GroupNetwork, Title: title("reachable"), Status: doctor.OK, Value: in.URL}
	c, err := instanceClient(cfg, id, in)
	var res *http.Response
	if err == nil {
		c.timeout = probe
		var req *http.Request
		rctx, cancel := context.WithTimeout(ctx, probe)
		defer cancel()
		if req, err = c.newRequest(rctx, http.MethodGet, "/v1/health", nil, nil); err == nil {
			if res, err = c.hc.Do(req); err != nil {
				err = c.transportErr(err)
			} else {
				defer func() { _ = res.Body.Close() }()
				if res.StatusCode >= 400 {
					err = c.problemErr(res)
				}
			}
		}
	}
	if err != nil {
		reach.Status = doctor.Fail
		var ce *cliError
		if errors.As(err, &ce) {
			reach.Detail = strings.TrimSpace(ce.What + ". " + ce.Why)
			reach.Fix, reach.Command = ce.Fix, ce.Cmd
		} else {
			reach.Detail = err.Error()
		}
		return []doctor.Check{reach}
	}
	var h apiHealth
	_ = decodeJSON(res.Body, &h)
	reach.Value += ", Kild " + h.Version
	out := []doctor.Check{reach}

	// Version skew: a CLI older than the server's minor version may miss what it added.
	if sv, ok1 := upd.ParseVersion(h.Version); ok1 {
		if cv, ok2 := upd.ParseVersion(currentVersion()); ok2 {
			v := doctor.Check{ID: "instance." + id + ".version", Group: doctor.GroupNetwork, Title: title("versions"), Status: doctor.OK, Value: "CLI " + cv.Raw + ", server " + sv.Raw}
			switch {
			case cv.Major < sv.Major || (cv.Major == sv.Major && cv.Minor < sv.Minor):
				v.Status, v.Detail, v.Fix, v.Command = doctor.Warn, "This CLI is older than the server, so newer commands and fields may be missing.", "Update the CLI:", "kild update"
			case cv.Major > sv.Major || (cv.Major == sv.Major && cv.Minor > sv.Minor):
				v.Status, v.Detail, v.Fix = doctor.Warn, "The server is older than this CLI: some commands answer that it doesn't support them yet.", "Update the server (an admin: kild "+id+" update, or sudo kild update on it)."
			}
			out = append(out, v)
		}
	}
	// Clock: tokens, certificates and logs' times need both clocks right.
	if d, err := http.ParseTime(res.Header.Get("Date")); err == nil {
		skew := time.Since(d).Round(time.Second)
		ck := doctor.Check{ID: "instance." + id + ".clock", Group: doctor.GroupNetwork, Title: title("clock"), Status: doctor.OK, Value: "within a minute"}
		if skew > time.Minute || skew < -time.Minute {
			ck.Status, ck.Value = doctor.Warn, "off by "+strings.TrimPrefix(skew.String(), "-")
			ck.Detail = "This computer's clock and the server's disagree, which breaks token expiry, certificate checks and log times."
			ck.Fix = "Turn on automatic time (Windows: Settings > Time & language > Set time automatically; Linux: timedatectl set-ntp true), on whichever machine is wrong."
		}
		out = append(out, ck)
	}
	// Signed in, and the token's expiry.
	si := doctor.Check{ID: "instance." + id + ".auth", Group: doctor.GroupNetwork, Title: title("signed in"), Status: doctor.OK}
	if in.Token == "" {
		si.Status, si.Value, si.Detail, si.Fix, si.Command = doctor.Warn, "no token", "Commands on "+id+" will ask you to sign in.", "Sign in:", "kild login "+id
		return append(out, si)
	}
	c.token = in.Token
	var me apiUser
	if err := c.do(ctx, http.MethodGet, "/v1/me", nil, nil, &me); err != nil {
		si.Status = doctor.Fail
		var ce *cliError
		if errors.As(err, &ce) {
			si.Detail, si.Fix, si.Command = ce.Why, ce.Fix, ce.Cmd
		} else {
			si.Detail = err.Error()
		}
		return append(out, si)
	}
	si.Value = me.info().String() + ", " + me.Role
	if !in.Expires.IsZero() {
		left := time.Until(in.Expires)
		si.Value += ", token until " + in.Expires.Local().Format("2 Jan 2006")
		if in.TokenID == "" && left < 14*24*time.Hour {
			si.Status, si.Detail, si.Fix, si.Command = doctor.Warn, "A pasted token is not renewed by the CLI and expires soon.", "Sign in through the browser to get one that renews itself:", "kild login "+id
		}
	}
	return append(out, si)
}
