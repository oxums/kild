package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// kild connection-string: Redis clients on key-value stores, SQS clients on
// queues (P3c; the API is core/api/ops_compat.go).

type cliCompatKey struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Permission string     `json:"permission"`
	Primary    bool       `json:"primary"`
	LastUsedAt *time.Time `json:"lastUsedAt"`
}

type cliCompat struct {
	Kind      string `json:"kind"`
	Enabled   bool   `json:"enabled"`
	Public    bool   `json:"public"`
	Blocked   string `json:"blocked,omitempty"`
	Problem   string `json:"problem,omitempty"`
	Variables []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"variables"`
	Keys []cliCompatKey `json:"keys"`
}

type cliCompatSecret struct {
	Key    cliCompatKey      `json:"key"`
	Values map[string]string `json:"values"`
}

type cliCompatRotation struct {
	Key        cliCompatKey `json:"key"`
	Old        string       `json:"old,omitempty"`
	Connected  []string     `json:"connected"`
	Redeployed []string     `json:"redeployed"`
}

// compatTarget picks a store or queue of the linked environment.
func compatTarget(cmd *cobra.Command, arg string) (*envResource, string, error) {
	r, err := resolveEnvResource(cmd, "kv", arg)
	if err != nil {
		q, qerr := resolveEnvResource(cmd, "queue", arg)
		if qerr != nil {
			return nil, "", err
		}
		r = q
	}
	return r, "/v1/compat/" + url.PathEscape(r.id), nil
}

// printEnv prints values as a .env file, the same names services get.
func printEnv(values map[string]string) {
	for _, k := range slices.Sorted(maps.Keys(values)) {
		fmt.Println(k + "=" + values[k])
	}
}

func keyLine(k cliCompatKey) string {
	facts := []string{k.Permission}
	if k.Primary {
		facts = append(facts, "in the variables")
	}
	if k.LastUsedAt != nil {
		facts = append(facts, "used "+k.LastUsedAt.Local().Format("Jan 2 15:04"))
	}
	return k.Name + stdout.paint(rDim, stdout.dot()+strings.Join(facts, stdout.dot()))
}

// compatChange is the staged config change of on and off.
func compatChange(id string, compat map[string]any) map[string]any {
	return map[string]any{"op": "update", "resourceId": id, "patch": map[string]any{"config": map[string]any{"compat": compat}}}
}

// newlyChanged are the resources a staged change touched, with the resource
// itself: turning a string off also takes its variables out of the services
// that read it. A service with other changes already waiting is left out, so
// they are not applied along with it.
func newlyChanged(before, after apiChangeset, id string) (apply, waiting []string) {
	apply = []string{id}
	seen := map[string]bool{id: true}
	for _, c := range after.Changes {
		if seen[c.ResourceID] {
			continue
		}
		seen[c.ResourceID] = true
		switch had := len(before.of(c.ResourceID)); {
		case had == 0:
			apply = append(apply, c.ResourceID)
		case len(after.of(c.ResourceID)) > had:
			waiting = append(waiting, c.ResourceID)
		}
	}
	return apply, waiting
}

func init() {
	var show bool
	c := &cobra.Command{Use: "connection-string <store or queue>", Aliases: []string{"connstr"}, Short: "Redis and SQS connection strings of key-value stores and queues", Args: cobra.ExactArgs(1),
		Long: "A key-value store can speak the Redis protocol and a queue the SQS API, so apps keep the client library they have.\n" +
			"Shows the variables services get, with the key masked, and the keys. --show prints them as a .env file with the key (needs manage rights; it is audited).",
		Example: "  kild connection-string on sessions\n  kild connection-string sessions --show",
		RunE: func(cmd *cobra.Command, args []string) error {
			r, path, err := compatTarget(cmd, args[0])
			if err != nil {
				return err
			}
			if show {
				var s cliCompatSecret
				if err := r.c.do(cmd.Context(), http.MethodPost, path+"/reveal", nil, map[string]any{}, &s); err != nil {
					return err
				}
				if flagJSON {
					return printJSON(s)
				}
				printEnv(s.Values)
				return nil
			}
			var v cliCompat
			if err := r.c.do(cmd.Context(), http.MethodGet, path, nil, nil, &v); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(v)
			}
			switch {
			case v.Blocked != "":
				stdout.step("off", gInfo, r.name+": "+v.Blocked)
			case !v.Enabled:
				stdout.step("off", gInfo, "The connection string of "+r.name+" is off")
				stdout.note("", "Turn it on: kild connection-string on "+args[0])
				return nil
			case v.Public:
				stdout.step("on", gOK, r.name+": inside the environment and from outside")
			default:
				stdout.step("on", gOK, r.name+": inside the environment")
			}
			if v.Problem != "" {
				stdout.step("", gInfo, v.Problem)
			}
			for _, x := range v.Variables {
				fmt.Println(x.Name + "=" + x.Value)
			}
			for _, k := range v.Keys {
				stdout.step(k.ID, gNone, keyLine(k))
			}
			return nil
		}}
	c.Flags().BoolVar(&show, "show", false, "print the variables with the real key, as a .env file")

	// set stages the compat config and applies it, with the services it changes.
	set := func(cmd *cobra.Command, arg string, compat map[string]any, o editOpts, done func(name string) string) error {
		r, _, err := compatTarget(cmd, arg)
		if err != nil {
			return err
		}
		s, e := &scope{cmd: cmd, c: r.c}, apiEnv{ID: r.env}
		before, err := s.changeset(e)
		if err != nil {
			return err
		}
		var after apiChangeset
		if err := s.c.do(cmd.Context(), http.MethodPost, envPath(e.ID, "/changeset/changes"), nil, compatChange(r.id, compat), &after); err != nil {
			return err
		}
		ids, waiting := newlyChanged(before, after, r.id)
		res := &applyResult{Staged: true}
		switch {
		case len(after.of(r.id)) == 0:
			res = &applyResult{Instant: true}
		case !o.stage:
			if res, err = s.apply(e, ids, false, o); err != nil {
				return err
			}
		}
		if err := printEdit(done(r.name), res, "kild service apply", "kild logs"); err != nil {
			return err
		}
		if len(waiting) > 0 && !flagJSON {
			stdout.note("", fmt.Sprintf("%d service(s) with other staged changes still have variables that read it, removed in your draft: review and apply them.", len(waiting)))
		}
		return nil
	}

	var onOpts, offOpts editOpts
	var public, fifo bool
	var addresses []string
	on := &cobra.Command{Use: "on <store or queue>", Short: "Turn it on, or change how it can be reached", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg := map[string]any{"enabled": true}
			f := cmd.Flags()
			if f.Changed("public") {
				cfg["public"] = public
			}
			if public && !onOpts.stage {
				who := "Anyone"
				if len(addresses) > 0 {
					who = "Clients at " + strings.Join(addresses, ", ")
				}
				if ok, err := mustConfirm("open", "Open "+args[0]+" to the internet? "+who+" holding one of its keys can then use it, over TLS.", "kild connection-string on "+args[0]+" --public"); !ok {
					return err
				}
			}
			if f.Changed("allow") {
				cfg["addresses"] = addresses
			}
			if f.Changed("fifo") {
				cfg["fifo"] = fifo
			}
			return set(cmd, args[0], cfg, onOpts, func(n string) string { return "Turned on the connection string of " + n })
		}}
	on.Flags().BoolVar(&public, "public", false, "also reachable from outside, over TLS and with a key (--public=false: inside only)")
	on.Flags().StringSliceVar(&addresses, "allow", nil, "the only addresses let in from outside, like 203.0.113.0/24 (repeatable)")
	on.Flags().BoolVar(&fifo, "fifo", false, "queues: answer as an SQS FIFO queue")
	addEditFlags(on, &onOpts)

	// Off closes the outside too, so turning it on again does not reopen that unseen.
	off := &cobra.Command{Use: "off <store or queue>", Short: "Turn it off: clients are disconnected, no data is touched (asks first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !offOpts.stage {
				if ok, err := mustConfirm("off", "Turn off the connection string of "+args[0]+"? Its clients are disconnected, and services lose the variables that read it.", "kild connection-string off "+args[0]); !ok {
					return err
				}
			}
			return set(cmd, args[0], map[string]any{"enabled": false, "public": false}, offOpts, func(n string) string { return "Turned off the connection string of " + n })
		}}
	addEditFlags(off, &offOpts)

	var name string
	var readOnly bool
	create := &cobra.Command{Use: "new-key <store or queue>", Short: "Make another key and print its variables", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, path, err := compatTarget(cmd, args[0])
			if err != nil {
				return err
			}
			body := map[string]any{"name": name}
			if readOnly {
				body["permission"] = "read"
			}
			var s cliCompatSecret
			if err := r.c.do(cmd.Context(), http.MethodPost, path+"/keys", nil, body, &s); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(s)
			}
			stderr.step("key", gOK, "Made "+s.Key.ID+" ("+s.Key.Name+")")
			printEnv(s.Values)
			return nil
		}}
	create.Flags().StringVar(&name, "name", "", "who or what uses it")
	create.Flags().BoolVar(&readOnly, "read-only", false, "stores only: the key can read, not write")

	report := func(out cliCompatRotation, done string) error {
		if flagJSON {
			return printJSON(out)
		}
		stdout.step("key", gOK, done)
		if len(out.Redeployed) > 0 {
			stdout.note("", "Redeploying "+strings.Join(out.Redeployed, ", "))
		} else if len(out.Connected) > 0 {
			stdout.note("", "Redeploy these to use the new key: "+strings.Join(out.Connected, ", "))
		}
		return nil
	}
	var redeploy bool
	rotate := &cobra.Command{Use: "rotate <store or queue>", Short: "Make a new key for the variables; the old one works until you revoke it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, path, err := compatTarget(cmd, args[0])
			if err != nil {
				return err
			}
			var out cliCompatRotation
			if err := r.c.do(cmd.Context(), http.MethodPost, path+"/rotate", nil, map[string]any{"redeploy": redeploy}, &out); err != nil {
				return err
			}
			if err := report(out, "The key of "+r.name+" is now "+out.Key.ID); err != nil || flagJSON || out.Old == "" {
				return err
			}
			stdout.note("", "Then revoke the old one: kild connection-string revoke "+args[0]+" "+out.Old)
			return nil
		}}
	rotate.Flags().BoolVar(&redeploy, "redeploy", false, "redeploy the services that use it")

	var redeployRevoked bool
	revoke := &cobra.Command{Use: "revoke <store or queue> <key id>", Short: "Revoke a key: its clients are disconnected at once (asks first)", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, path, err := compatTarget(cmd, args[0])
			if err != nil {
				return err
			}
			if ok, err := mustConfirm("revoke", fmt.Sprintf("Revoke %s of %s? Clients using it are disconnected at once.", args[1], r.name), "kild connection-string revoke "+args[0]+" "+args[1]); !ok {
				return err
			}
			q := url.Values{"confirm": {"true"}}
			if redeployRevoked {
				q.Set("redeploy", "true")
			}
			var out cliCompatRotation
			if err := r.c.do(cmd.Context(), http.MethodDelete, path+"/keys/"+url.PathEscape(args[1]), q, nil, &out); err != nil {
				return err
			}
			return report(out, "Revoked "+args[1])
		}}
	revoke.Flags().BoolVar(&redeployRevoked, "redeploy", false, "when it is the key in the variables: redeploy the services that use it")

	c.AddCommand(on, off, create, rotate, revoke)
	root.AddCommand(cli(clientFlags(c)))
}
