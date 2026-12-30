package doctor

import (
	"context"
	"errors"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/tailscale"
)

// Tailscale is optional: n/ts and e/ts use the host's own tailscaled (D109).
// These checks say whether it is there, connected, lets Kild change its
// settings (the operator) and offers HTTPS certificates and Funnel.

var (
	SetTailscaleCLI = config.NewString("doctor.tailscale.cli", "tailscale",
		config.Desc("tailscale program", "The tailscale CLI the doctor, the setup wizard and nodes over Tailscale ask about this host's Tailscale: a name on PATH or a full path. n/ts and e/ts have their own setting."),
		config.GroupOf("doctor"), config.IsAdvanced())
	SetTailscaleSocket = config.NewString("doctor.tailscale.socket", "",
		config.Desc("tailscaled socket", "tailscaled's socket for that. Empty: the CLI's default (/var/run/tailscale/tailscaled.sock)."),
		config.GroupOf("doctor"), config.IsAdvanced())
	SetTailscaleTimeout = config.NewDuration("doctor.tailscale.timeout", 5*time.Second,
		config.Desc("Tailscale check timeout", "How long each tailscale command of those may take."),
		config.UnitOf("ms"), config.Range(100, 120_000), config.GroupOf("doctor"), config.IsAdvanced())
)

// TailscaleClient is the client the doctor, the setup wizard, nodes and their agents use.
func TailscaleClient(r *config.Resolver) tailscale.Client {
	if r == nil {
		r = config.NewResolver(nil, nil)
	}
	c := config.Instance
	return tailscale.Client{CLI: SetTailscaleCLI.Get(r, c), Socket: SetTailscaleSocket.Get(r, c), Timeout: SetTailscaleTimeout.Get(r, c)}
}

// TailscaleStatus reads the host's Tailscale; a missing CLI is found with
// LookPath first, so nothing runs that isn't there.
func (p *Probe) TailscaleStatus(ctx context.Context, c tailscale.Client) (*tailscale.Status, error) {
	c, err := p.tailscale(c)
	if err != nil {
		return nil, err
	}
	return c.Status(ctx)
}

// tailscale resolves the CLI through the probe's LookPath.
func (p *Probe) tailscale(c tailscale.Client) (tailscale.Client, error) {
	if p.LookPath != nil {
		path, err := p.LookPath(c.CLI)
		if err != nil {
			return c, tailscale.Missing(c.CLI, err)
		}
		c.CLI = path
	}
	return c, nil
}

func (p *Probe) tailscaleChecks(ctx context.Context, c tailscale.Client) []Check {
	const id = "network.tailscale"
	check := func(suffix, title string, err error) Check {
		ch := Check{ID: id + suffix, Group: GroupNetwork, Title: title, Status: Warn}
		var pr *tailscale.Problem
		if errors.As(err, &pr) {
			ch.Value, ch.Detail, ch.Fix, ch.Command = pr.What, pr.Why+".", pr.Fix+".", pr.Command
		} else {
			ch.Value, ch.Detail, ch.Fix = "error", err.Error(), "Run tailscale status to see more."
		}
		return ch
	}
	c, err := p.tailscale(c)
	var st *tailscale.Status
	if err == nil {
		st, err = c.Status(ctx)
	}
	if err == nil {
		err = st.Up()
	}
	if err != nil {
		ch := check("", "Tailscale", err)
		if tailscale.Code(err) == "missing" {
			ch.Status, ch.Value = Skip, "not installed (optional)"
			ch.Detail = "Optional. With Tailscale on this host, Kild can publish apps on your tailnet (n/ts, Funnel for the internet) and send projects' traffic through an exit node (e/ts)."
			ch.Fix = "Install it with Kild's installer, which also lets Kild's user manage it."
		}
		return []Check{ch}
	}
	out := []Check{{ID: id, Group: GroupNetwork, Title: "Tailscale", Status: OK, Value: st.FQDN(),
		Detail: "Connected to the tailnet " + st.Suffix() + ". n/ts publishes apps on it; e/ts sends traffic through it."}}

	u := tailscale.User()
	if op, err := c.Operator(ctx); err == nil && u != "root" {
		if op == u {
			out = append(out, Check{ID: id + ".operator", Group: GroupNetwork, Title: "Tailscale operator", Status: OK, Value: u})
		} else {
			out = append(out, Check{ID: id + ".operator", Group: GroupNetwork, Title: "Tailscale operator", Status: Warn, Value: "not " + u,
				Detail:  "tailscaled lets only root and its operator change settings. Kild runs as " + u + ", so n/ts can't publish anything until it is the operator.",
				Fix:     "Make " + u + " the operator once; it survives restarts.",
				Command: "sudo tailscale set --operator=" + u, Offer: OfferYes})
		}
	}
	if err := st.HTTPS(); err != nil {
		out = append(out, check(".https", "Tailscale HTTPS", err))
	} else {
		out = append(out, Check{ID: id + ".https", Group: GroupNetwork, Title: "Tailscale HTTPS", Status: OK, Value: "on"})
	}
	if err := st.Funnel(); err != nil {
		ch := check(".funnel", "Tailscale Funnel", err)
		ch.Status, ch.Value = Skip, "off (optional)"
		out = append(out, ch)
	} else {
		out = append(out, Check{ID: id + ".funnel", Group: GroupNetwork, Title: "Tailscale Funnel", Status: OK, Value: "allowed"})
	}
	return out
}
