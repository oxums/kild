package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

// kild publish kild (D138): serve Kild's own dashboard and API through a
// Cloudflare Tunnel (n/cf) or this host's Tailscale (n/ts), with the checks,
// dry run and confirmation of Settings › Networking › Publishing › Kild
// itself (GET and PUT /v1/publishing/kild).

type kildServe struct {
	Via         string `json:"via"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Component   string `json:"component"`
	Enabled     bool   `json:"enabled"`
	Host        string `json:"host"`
	URL         string `json:"url"`
	Suggested   string `json:"suggested"`
	Reach       string `json:"reach"`
	State       string `json:"state"`
	Message     string `json:"message"`
	IsPublicURL bool   `json:"isPublicUrl"`
}

type kildServing struct {
	Items     []kildServe `json:"items"`
	PublicURL string      `json:"publicUrl"`
}

// reachText says who reaches the sign-in page through k (web/src/publishing/kild.ts reachOf).
func reachText(k kildServe) (string, bool) {
	switch {
	case k.Kind == "cf":
		return "Anyone on the internet who has this address reaches Kild's sign-in page and API. Accounts, passwords and API tokens are the only lock unless Cloudflare Access is in front " +
			"(recommended: a self-hosted Access application for the name, and Protect with Access on the tunnel's route).", true
	case k.Reach == "internet":
		return "This Tailscale uses Funnel, so anyone on the internet who has this address reaches Kild's sign-in page and API, not only your tailnet.", true
	}
	return "Devices on your tailnet that your Tailscale access rules let reach this machine get Kild's sign-in page and API. Nothing opens to the internet.", false
}

// pickExposure finds --via among the exposures by instance id or name.
func pickExposure(items []kildServe, via string) (kildServe, error) {
	var names []string
	for _, k := range items {
		if strings.EqualFold(k.Via, via) || strings.EqualFold(k.Name, via) {
			return k, nil
		}
		names = append(names, k.Via+" ("+k.Name+")")
	}
	if len(items) == 0 {
		return kildServe{}, &cliError{What: "No tunnel to serve Kild through", Why: "This server has no Cloudflare Tunnel (n/cf) or Tailscale (n/ts) instance.",
			Fix: "Add one in Settings › Networking › Publishing, then:", Cmd: "kild publish kild --via <exposure> --host <name>", Code: "publish_via_missing"}
	}
	return kildServe{}, &cliError{What: fmt.Sprintf("%q is not a tunnel here", via), Why: "--via takes an n/cf or n/ts instance id or name: " + strings.Join(names, ", ") + ".",
		Fix: "Pick one:", Cmd: "kild publish kild --via " + items[0].Via + " --host <name>", Code: "publish_via_missing"}
}

func init() {
	pub := &cobra.Command{Use: "publish", Short: "Publishing through Cloudflare Tunnel or Tailscale"}

	var via, host string
	var links, off bool
	self := &cobra.Command{
		Use:   "kild",
		Short: "Show or set where Kild itself is served through a tunnel (admins)",
		Long: `Serve Kild's own dashboard and API at a name through a Cloudflare Tunnel (n/cf)
or this host's Tailscale (n/ts), besides the address it listens on.

With no flags it lists every tunnel with the name Kild is served at through it
and the state of that route. With --via and --host it checks the name first
(a dry run, the same checks as Settings › Networking › Publishing), says who
can then reach the sign-in page and asks to confirm (--yes skips the prompt).
Sessions belong to one address: you sign in again at the new name.`,
		Example: `  kild publish kild
  kild publish kild --via cloudflare --host kild.apps.example.com
  kild publish kild --via tailscale --host my-server.tail1234.ts.net --use-in-links
  kild publish kild --via cloudflare --off`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var cur kildServing
			if err := c.do(ctx, http.MethodGet, "/v1/publishing/kild", nil, nil, &cur); err != nil {
				return err
			}
			if via == "" {
				if host != "" || off || links {
					return &cliError{What: "Which tunnel?", Why: "--host, --off and --use-in-links change the name Kild is served at through one tunnel.",
						Fix: "Name it with --via (list them with kild publish kild):", Cmd: "kild publish kild --via <exposure> --host <name>", Code: "usage"}
				}
				return printKildServing(cur)
			}
			k, err := pickExposure(cur.Items, via)
			if err != nil {
				return err
			}
			out, err := setKildServe(ctx, c, k, host, off, links)
			if err != nil || out == nil {
				return err
			}
			return printKildServing(*out)
		},
	}
	self.Flags().StringVar(&via, "via", "", "the n/cf or n/ts instance (id or name)")
	self.Flags().StringVar(&host, "host", "", "the name to serve Kild at through it, like kild.apps.example.com")
	self.Flags().BoolVar(&links, "use-in-links", false, "also set server.public_url to https://<host> (notification links, SSO callbacks)")
	self.Flags().BoolVar(&off, "off", false, "stop serving Kild through it")
	self.MarkFlagsMutuallyExclusive("host", "off")
	self.MarkFlagsMutuallyExclusive("use-in-links", "off")
	pub.AddCommand(cli(clientFlags(self)))
	root.AddCommand(pub)
}

// setKildServe checks, confirms and applies a change of Kild's name through
// k; nil when nothing was asked or the change was declined.
func setKildServe(ctx context.Context, c *apiClient, k kildServe, host string, off, links bool) (*kildServing, error) {
	if off {
		if k.Host == "" {
			stdout.step("kild", gInfo, "Kild is not served through "+k.Name+"; nothing to turn off")
			return nil, nil
		}
		msg := "Stop serving Kild at " + k.URL + "? The name stops answering within a few seconds; Kild's own address keeps working."
		if strings.EqualFold(c.base.Hostname(), k.Host) {
			msg += " You are using this address right now: this CLI loses the server. Use Kild's own address afterwards."
		}
		if k.IsPublicURL {
			msg += " server.public_url points at it and is reset."
		}
		if ok, err := mustConfirm("stop", msg, "kild publish kild --via "+k.Via+" --off"); err != nil || !ok {
			return nil, err
		}
		return putKildServe(ctx, c, map[string]any{"via": k.Via, "host": ""})
	}
	if host == "" {
		if !links || k.Host == "" {
			hint := k.Suggested
			if hint == "" {
				hint = "<name>"
			}
			return nil, &cliError{What: "Which name?", Why: "--host is the name to serve Kild at through " + k.Name + ".",
				Fix: "Pass one:", Cmd: "kild publish kild --via " + k.Via + " --host " + hint, Code: "usage"}
		}
		host = k.Host // --use-in-links alone: the current name
	}
	// The dry run: every check the server runs, nothing changed (409 with what, why and the fix when refused).
	if _, err := putKildServe(ctx, c, map[string]any{"via": k.Via, "host": host, "dryRun": true}); err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if name != k.Host {
		who, _ := reachText(k)
		msg := "Serve Kild at https://" + name + " through " + k.Name + "? " + who
		if k.Host != "" {
			msg += " " + k.Host + " stops answering."
		}
		msg += " You sign in again at the new address (a session belongs to one address)."
		if ok, err := mustConfirm("serve", msg, "kild publish kild --via "+k.Via+" --host "+name); err != nil || !ok {
			return nil, err
		}
	} else if !links {
		stdout.step("kild", gInfo, "Kild is already served at "+k.URL+" through "+k.Name)
		return nil, nil
	}
	if links {
		if ok, err := mustConfirm("links", "Use https://"+name+" in links? server.public_url is set to it: notification links and sign-in (SSO) callbacks use it. Register the new callback address with your identity provider first.",
			"kild publish kild --via "+k.Via+" --host "+name+" --use-in-links"); err != nil || !ok {
			return nil, err
		}
	}
	return putKildServe(ctx, c, map[string]any{"via": k.Via, "host": name, "confirm": true, "setPublicUrl": links})
}

func putKildServe(ctx context.Context, c *apiClient, body map[string]any) (*kildServing, error) {
	var out struct {
		Serving         kildServing `json:"serving"`
		PublicURLChange string      `json:"publicUrlChange"`
	}
	if err := c.do(ctx, http.MethodPut, "/v1/publishing/kild", nil, body, &out); err != nil {
		return nil, err
	}
	if dry, _ := body["dryRun"].(bool); dry {
		stdout.step("check", gOK, fmt.Sprintf("%v can be served through %v", body["host"], body["via"]))
		return &out.Serving, nil
	}
	switch out.PublicURLChange {
	case "set":
		stdout.step("links", gDone, "server.public_url now points at the new address")
	case "reset":
		stdout.step("links", gDone, "server.public_url was reset: links use the address a request came to")
	case "locked":
		stdout.step("links", gWarn, "server.public_url is set outside Kild (instance.yaml or the environment), so it was not changed")
	}
	return &out.Serving, nil
}

func printKildServing(v kildServing) error {
	if flagJSON {
		return printJSON(v)
	}
	if len(v.Items) == 0 {
		stdout.step("kild", gInfo, "No Cloudflare Tunnel or Tailscale here. Add one in Settings › Networking › Publishing.")
		return nil
	}
	for _, k := range v.Items {
		label := k.Via
		if k.Host == "" {
			facts := []string{k.Component, "off"}
			if k.Suggested != "" {
				facts = append(facts, "e.g. --host "+k.Suggested)
			}
			stdout.step(label, gNone, k.Name+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
			continue
		}
		g := map[string]glyph{"ready": gOK, "error": gFail, "pending": gActive}[k.State]
		if _, ok := map[string]bool{"ready": true, "error": true, "pending": true}[k.State]; !ok {
			g = gWarn
		}
		facts := []string{k.Component, k.State}
		if k.IsPublicURL {
			facts = append(facts, "used in links")
		}
		stdout.step(label, g, k.Name+" → "+k.URL+stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot())))
		if k.Message != "" && k.State != "ready" {
			stdout.step("", gNone, k.Message)
		}
		if who, public := reachText(k); public && k.State == "ready" {
			stdout.step("", gWarn, stdout.paint(rDim, who))
		}
	}
	return nil
}
