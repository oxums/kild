package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

// ---- destinations ----

type apiDest struct {
	ID        string         `json:"id"`
	Name      string         `json:"name"`
	Kind      string         `json:"kind"`
	Config    map[string]any `json:"config"`
	IsDefault bool           `json:"isDefault"`
	Usage     struct {
		Bytes int64 `json:"bytes"`
		Count int64 `json:"count"`
	} `json:"usage"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

type apiDestTest struct {
	OK     bool `json:"ok"`
	Checks []struct {
		Name       string  `json:"name"`
		OK         bool    `json:"ok"`
		DurationMs int64   `json:"durationMs"`
		Error      *apiErr `json:"error"`
	} `json:"checks"`
}

func destPath(id string) string { return "/v1/backup-destinations/" + url.PathEscape(id) }

func (d *apiDest) cfg(k string) string {
	if v, ok := d.Config[k]; ok && v != nil {
		return fmt.Sprint(v)
	}
	return ""
}

// where says in a few words where a destination keeps its objects.
func (d *apiDest) where() string {
	join := func(parts ...string) string {
		var out []string
		for _, p := range parts {
			if p = strings.Trim(p, "/"); p != "" {
				out = append(out, p)
			}
		}
		return strings.Join(out, "/")
	}
	switch d.Kind {
	case "local":
		return firstNonEmpty(d.cfg("path"), "the server's data directory")
	case "s3":
		w := "s3://" + join(d.cfg("bucket"), d.cfg("prefix"))
		if e := d.cfg("endpoint"); e != "" {
			w += " at " + e
		}
		return w
	case "bucket":
		return "bucket " + join(d.cfg("bucket"), d.cfg("prefix")) + " on " + d.cfg("instanceId")
	}
	return ""
}

func listDests(ctx context.Context, c *apiClient) ([]apiDest, json.RawMessage, error) {
	var page struct {
		Items []apiDest `json:"items"`
	}
	raw, err := bdo(ctx, c, http.MethodGet, "/v1/backup-destinations", nil, nil, &page)
	return page.Items, raw, err
}

func findDest(ctx context.Context, c *apiClient, want string) (apiDest, error) {
	ds, _, err := listDests(ctx, c)
	if err != nil {
		return apiDest{}, err
	}
	return match("destination", want, ds, func(d apiDest) string { return d.ID }, func(d apiDest) string { return d.Name })
}

func completeDests(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	c := completionClient(cmd)
	if c == nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	ds, _, err := listDests(cmd.Context(), c)
	if err != nil {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	out := make([]string, 0, len(ds))
	for _, d := range ds {
		out = append(out, d.Name+"\t"+d.Kind+" · "+d.where())
	}
	return out, cobra.ShellCompDirectiveNoFileComp
}

// testDest runs a destination's checks, prints each, and fails when one fails.
func testDest(ctx context.Context, c *apiClient, d apiDest) (json.RawMessage, error) {
	var res apiDestTest
	sp := stderr.spin("test", "Testing "+d.Name+"…")
	raw, err := bdo(ctx, c, http.MethodPost, destPath(d.ID)+"/test", nil, nil, &res)
	sp.end(gNone, "")
	if err != nil {
		return nil, err
	}
	var first *apiErr
	for _, ch := range res.Checks {
		if ch.OK {
			if !flagJSON {
				stderr.step("check", gOK, ch.Name+stderr.paint(rDim, stderr.dot()+dur(max(ch.DurationMs, 1))))
			}
			continue
		}
		e := ch.Error
		if e == nil {
			e = &apiErr{What: "failed"}
		}
		if first == nil {
			first = e
		}
		if !flagJSON {
			ce := e.cli("failed", "", "")
			ce.What = ch.Name + ": " + ce.What
			stderr.problem("check", ce)
		}
	}
	if res.OK {
		return raw, nil
	}
	ce := first.cli("A check failed", "", "")
	ce.What = d.Name + " failed its test: " + ce.What
	ce.Fix = strings.TrimSpace(ce.Fix + " Then test it again, or remove it:")
	ce.Cmd = "kild backup destinations test " + d.Name + "\nkild backup destinations remove " + d.Name
	ce.Code = firstNonEmpty(ce.Code, "destination_test_failed")
	return raw, ce
}

func destinationsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "destinations",
		Aliases: []string{"destination", "dest"},
		Short:   "Where backups are stored: a local directory, S3, or a Kild bucket",
	}

	list := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List backup destinations and what they hold",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ds, raw, err := listDests(cmd.Context(), c)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			if len(ds) == 0 {
				stdout.step("dest", gInfo, "No backup destinations yet.")
				stdout.note("", "Add one: kild backup destinations add --kind local --name local")
				return nil
			}
			rows := make([][]string, len(ds))
			gl := make([]glyph, len(ds))
			for i := range ds {
				d := &ds[i]
				def := ""
				gl[i] = gNone
				if d.IsDefault {
					def, gl[i] = "default", gOK
				}
				rows[i] = []string{d.Name, d.Kind, def, d.where(), firstNonEmpty(hbytes(d.Usage.Bytes), "0 B"), plural(int(d.Usage.Count), "backup")}
			}
			btable(stdout, []string{"NAME", "KIND", "", "WHERE", "USED", ""}, rows, gl, 2)
			return nil
		},
	}

	var a struct {
		kind, name, path, endpoint, region, bucket, prefix, accessKey, secretKey, instance string
		pathStyle, isDefault                                                               bool
	}
	add := &cobra.Command{
		Use:   "add --kind local|s3|bucket --name <name> [kind flags]",
		Short: "Add a destination, then test it",
		Long: `Adds a backup destination and runs its checks (reach, write, read, delete).

  local   a directory on the server (--path; default: inside the data directory)
  s3      any S3-compatible bucket (--bucket, --endpoint for non-AWS, --region, --prefix,
          --access-key-id, --secret-access-key or env AWS_SECRET_ACCESS_KEY, --path-style)
  bucket  a bucket of a Kild storage component (--instance, --bucket, --prefix)

The secret key is sealed on the server and never shown again. Prefer the env var or
the prompt to --secret-access-key, which stays in your shell history.`,
		Example: `  kild backup destinations add --kind local --name nas --path /mnt/nas/kild
  kild backup destinations add --kind s3 --name r2 --endpoint https://<acct>.r2.cloudflarestorage.com \
      --bucket backups --access-key-id AKIA… --default
  kild backup destinations add --kind bucket --name internal --instance ins_01j… --bucket backups`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := map[string]any{}
			put := func(k, v string) {
				if v != "" {
					cfg[k] = v
				}
			}
			switch a.kind {
			case "local":
				put("path", a.path)
			case "s3":
				put("endpoint", a.endpoint)
				put("region", a.region)
				put("bucket", a.bucket)
				put("prefix", a.prefix)
				put("accessKeyId", firstNonEmpty(a.accessKey, os.Getenv("AWS_ACCESS_KEY_ID")))
				secret := firstNonEmpty(a.secretKey, os.Getenv("AWS_SECRET_ACCESS_KEY"))
				if secret == "" {
					if !interactive() {
						return needInput("The S3 secret access key", "--secret-access-key …   (or env AWS_SECRET_ACCESS_KEY)")
					}
					if err := ask("s3", "Secret access key", "", &secret, true, nil); err != nil {
						return err
					}
				}
				put("secretAccessKey", secret)
				if cmd.Flags().Changed("path-style") {
					cfg["pathStyle"] = a.pathStyle
				}
			case "bucket":
				put("instanceId", a.instance)
				put("bucket", a.bucket)
				put("prefix", a.prefix)
			default:
				return &cliError{What: "Which kind of destination?", Why: fmt.Sprintf("--kind is %q; it must be local, s3 or bucket.", a.kind), Fix: "For example:", Cmd: "kild backup destinations add --kind local --name nas --path /mnt/nas/kild", Code: "usage"}
			}
			if a.name == "" {
				if !interactive() {
					return needInput("A name", "--name <name>")
				}
				if err := ask("dest", "Name", a.kind, &a.name, false, nil); err != nil {
					return err
				}
			}
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var d apiDest
			raw, err := bdo(ctx, c, http.MethodPost, "/v1/backup-destinations", nil, map[string]any{"name": a.name, "kind": a.kind, "config": cfg, "isDefault": a.isDefault}, &d)
			if err != nil {
				return err
			}
			if !flagJSON {
				stderr.step("dest", gOK, "Added "+d.Name+stderr.paint(rDim, stderr.dot()+d.Kind+stderr.dot()+d.where()+map[bool]string{true: stderr.dot() + "default"}[d.IsDefault]))
			}
			traw, terr := testDest(ctx, c, d)
			if flagJSON {
				out, _ := json.Marshal(map[string]json.RawMessage{"destination": raw, "test": traw})
				_ = printRaw(out)
			}
			return terr
		},
	}
	af := add.Flags()
	af.StringVar(&a.kind, "kind", "", "local, s3 or bucket")
	af.StringVar(&a.name, "name", "", "a name to refer to it by")
	af.StringVar(&a.path, "path", "", "local: directory on the server")
	af.StringVar(&a.endpoint, "endpoint", "", "s3: endpoint URL (leave empty for AWS)")
	af.StringVar(&a.region, "region", "", "s3: region, e.g. eu-central-1")
	af.StringVar(&a.bucket, "bucket", "", "s3, bucket: bucket name")
	af.StringVar(&a.prefix, "prefix", "", "s3, bucket: key prefix inside the bucket")
	af.StringVar(&a.accessKey, "access-key-id", "", "s3: access key id (default: env AWS_ACCESS_KEY_ID)")
	af.StringVar(&a.secretKey, "secret-access-key", "", "s3: secret key (default: env AWS_SECRET_ACCESS_KEY, else a prompt)")
	af.BoolVar(&a.pathStyle, "path-style", false, "s3: path-style URLs (MinIO and most self-hosted servers)")
	af.StringVar(&a.instance, "instance", "", "bucket: storage component instance id (ins_…)")
	af.BoolVar(&a.isDefault, "default", false, "make it the default destination")
	_ = add.RegisterFlagCompletionFunc("kind", cobra.FixedCompletions([]string{"local", "s3", "bucket"}, cobra.ShellCompDirectiveNoFileComp))

	test := &cobra.Command{
		Use:               "test <name>",
		Short:             "Check a destination: reach it, write, read and delete a probe object",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeDests,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			d, err := findDest(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			raw, err := testDest(cmd.Context(), c, d)
			if flagJSON && raw != nil {
				_ = printRaw(raw)
			}
			if err == nil && !flagJSON {
				stderr.step("test", gOK, d.Name+" works")
			}
			return err
		},
	}

	remove := &cobra.Command{
		Use:               "remove <name>",
		Aliases:           []string{"rm"},
		Short:             "Remove a destination (asks first)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeDests,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			d, err := findDest(ctx, c, args[0])
			if err != nil {
				return err
			}
			title := fmt.Sprintf("Remove destination %s (%s, %s)?", d.Name, plural(int(d.Usage.Count), "backup"), firstNonEmpty(hbytes(d.Usage.Bytes), "empty"))
			if ok, err := dangerConfirm("remove", title, "kild backup destinations remove "+d.Name); err != nil || !ok {
				return err
			}
			if _, err := bdo(ctx, c, http.MethodDelete, destPath(d.ID), nil, map[string]string{"confirm": d.Name}, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"removed": d.ID})
			}
			stderr.step("remove", gOK, "Removed "+d.Name+stderr.paint(rDim, stderr.dot()+d.ID))
			return nil
		},
	}

	for _, c := range []*cobra.Command{list, add, test, remove} {
		cmd.AddCommand(cli(clientFlags(c)))
	}
	return cmd
}

// ---- policies ----

type apiPolicy struct {
	Enabled   bool   `json:"enabled"`
	Inherited bool   `json:"inherited"`
	Schedule  string `json:"schedule"`
	Timezone  string `json:"timezone"`
	Retention struct {
		KeepLast int `json:"keepLast"`
		Hourly   int `json:"hourly"`
		Daily    int `json:"daily"`
		Weekly   int `json:"weekly"`
		Monthly  int `json:"monthly"`
	} `json:"retention"`
	DestinationID string `json:"destinationId"`
	Method        string `json:"method"`
	RestoreTest   struct {
		Enabled  bool   `json:"enabled"`
		Schedule string `json:"schedule"`
	} `json:"restoreTest"`
	NextRunAt *time.Time `json:"nextRunAt"`
	Detected  struct {
		Engine string `json:"engine"`
		Method string `json:"method"`
		Reason string `json:"reason"`
	} `json:"detected"`
}

func policyPath(envID, resID string) string {
	return "/v1/environments/" + url.PathEscape(envID) + "/resources/" + url.PathEscape(resID) + "/backup-policy"
}

func (p *apiPolicy) keep() string {
	r := p.Retention
	var out []string
	for _, k := range []struct {
		n int
		w string
	}{{r.KeepLast, "last"}, {r.Hourly, "hourly"}, {r.Daily, "daily"}, {r.Weekly, "weekly"}, {r.Monthly, "monthly"}} {
		if k.n > 0 {
			if k.w == "last" {
				out = append(out, "last "+strconv.Itoa(k.n))
			} else {
				out = append(out, strconv.Itoa(k.n)+" "+k.w)
			}
		}
	}
	if len(out) == 0 {
		return "everything (no retention)"
	}
	return strings.Join(out, ", ")
}

func printPolicy(t *tw, name string, p *apiPolicy, dests map[string]string) {
	g, state := gOK, "enabled"
	if !p.Enabled {
		g, state = gInfo, "disabled"
	}
	origin := "custom"
	if p.Inherited {
		origin = "inherited defaults"
	}
	t.step("policy", g, t.paint(rBold, name)+t.paint(rDim, t.dot()+state+t.dot()+origin))
	sched := firstNonEmpty(p.Schedule, "no schedule") + t.paint(rDim, " ("+firstNonEmpty(p.Timezone, "UTC")+")")
	if p.NextRunAt != nil && p.Enabled {
		sched += t.paint(rDim, t.dot()+"next "+humanize.Time(*p.NextRunAt))
	}
	t.step("sched", gNone, sched)
	t.step("keep", gNone, p.keep())
	dest := "the default destination"
	if p.DestinationID != "" {
		dest = firstNonEmpty(dests[p.DestinationID], p.DestinationID)
	}
	t.step("dest", gNone, dest)
	method := firstNonEmpty(p.Method, "auto")
	if method == "auto" && p.Detected.Method != "" {
		method += " → " + p.Detected.Method
	}
	if p.Detected.Engine != "" {
		method += t.paint(rDim, t.dot()+p.Detected.Engine)
	}
	t.step("method", gNone, method)
	if p.Detected.Reason != "" {
		t.note("", p.Detected.Reason)
	}
	if p.RestoreTest.Enabled {
		t.step("test", gOK, "restore test "+firstNonEmpty(p.RestoreTest.Schedule, "after each backup"))
	} else {
		t.step("test", gInfo, t.paint(rDim, "no restore test"))
	}
}

func destNames(ctx context.Context, c *apiClient) map[string]string {
	m := map[string]string{}
	if ds, _, err := listDests(ctx, c); err == nil {
		for _, d := range ds {
			m[d.ID] = d.Name
		}
	}
	return m
}

func policyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "policy",
		Short: "When a resource is backed up, how, where and for how long",
	}

	var env, res string
	scopeFlags := func(c *cobra.Command) {
		c.Flags().StringVar(&env, "env", "", "environment name or id (default: the linked one); env KILD_ENV")
		c.Flags().StringVar(&res, "resource", "", "resource name or id (default: the linked service)")
		_ = c.RegisterFlagCompletionFunc("env", completeEnvs)
		_ = c.RegisterFlagCompletionFunc("resource", completeServices)
	}

	show := &cobra.Command{
		Use:               "show [resource]",
		Short:             "Show a resource's backup policy (or every resource's, when none is linked)",
		Example:           "  kild backup policy show\n  kild backup policy show db --env staging",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := backupScope(cmd, env, firstNonEmpty(firstArg(args), res), true, false)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if s.resID == "" {
				var page struct {
					Items []struct {
						ResourceID   string    `json:"resourceId"`
						ResourceName string    `json:"resourceName"`
						Policy       apiPolicy `json:"policy"`
					} `json:"items"`
				}
				raw, err := bdo(ctx, s.c, http.MethodGet, "/v1/environments/"+url.PathEscape(s.env.ID)+"/backup-policies", nil, nil, &page)
				if err != nil {
					return err
				}
				if flagJSON {
					return printRaw(raw)
				}
				if len(page.Items) == 0 {
					stdout.step("policy", gInfo, "Nothing in "+s.env.Name+" can be backed up yet.")
					return nil
				}
				rows := make([][]string, len(page.Items))
				gl := make([]glyph, len(page.Items))
				for i, it := range page.Items {
					p := &it.Policy
					state, next := "disabled", ""
					gl[i] = gInfo
					if p.Enabled {
						state, gl[i] = "enabled", gOK
						if p.NextRunAt != nil {
							next = humanize.Time(*p.NextRunAt)
						}
					}
					origin := "custom"
					if p.Inherited {
						origin = "defaults"
					}
					rows[i] = []string{firstNonEmpty(it.ResourceName, it.ResourceID), state, p.Schedule, p.keep(), next, origin}
				}
				btable(stdout, []string{"RESOURCE", "STATE", "SCHEDULE", "KEEP", "NEXT", ""}, rows, gl, 1)
				return nil
			}
			var p apiPolicy
			raw, err := bdo(ctx, s.c, http.MethodGet, policyPath(s.env.ID, s.resID), nil, nil, &p)
			if err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			printPolicy(stdout, s.resName, &p, destNames(ctx, s.c))
			return nil
		},
	}
	scopeFlags(show)

	var o struct {
		schedule, timezone, dest, method, testSchedule string
		keepLast, hourly, daily, weekly, monthly       int
		enable, disable, test, noTest                  bool
	}
	set := &cobra.Command{
		Use:   "set [resource] [flags]",
		Short: "Change a resource's backup policy (only the settings given)",
		Long: `Reads the current policy, changes only the settings you pass, and saves it. A
resource on inherited defaults gets its own policy from then on; reset goes back.`,
		Example: `  kild backup policy set --schedule "0 3 * * *" --timezone Europe/Rome
  kild backup policy set db --keep-last 7 --daily 14 --weekly 8 --monthly 12
  kild backup policy set db --destination r2 --restore-test --restore-test-schedule "0 5 * * 0"
  kild backup policy set db --disable`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			for _, pair := range [][2]string{{"enable", "disable"}, {"restore-test", "no-restore-test"}} {
				if f.Changed(pair[0]) && f.Changed(pair[1]) {
					return &cliError{What: "Conflicting flags", Why: "--" + pair[0] + " and --" + pair[1] + " were both given.", Fix: "Pass one of them.", Code: "usage"}
				}
			}
			s, err := backupScope(cmd, env, firstNonEmpty(firstArg(args), res), true, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			path := policyPath(s.env.ID, s.resID)
			var m map[string]any
			if _, err := bdo(ctx, s.c, http.MethodGet, path, nil, nil, &m); err != nil {
				return err
			}
			if m == nil {
				m = map[string]any{}
			}
			destID := ""
			if f.Changed("destination") && o.dest != "default" && o.dest != "" {
				d, err := findDest(ctx, s.c, o.dest)
				if err != nil {
					return err
				}
				destID = d.ID
			}
			if n := applyPolicyFlags(cmd, m, o.schedule, o.timezone, destID, o.method, o.testSchedule, o.keepLast, o.hourly, o.daily, o.weekly, o.monthly); n == 0 {
				return &cliError{What: "Nothing to change", Why: "No setting was given.", Fix: "Pass the settings to change, e.g.:", Cmd: `kild backup policy set --schedule "0 3 * * *" --keep-last 7`, Code: "usage"}
			}
			var p apiPolicy
			var raw json.RawMessage
			if err := confirmDeletes(rerunLine(), func(yes bool) (err error) {
				if yes {
					m["confirmDelete"] = true
				}
				raw, err = bdo(ctx, s.c, http.MethodPut, path, nil, m, &p)
				return err
			}); err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			stderr.step("policy", gOK, "Saved "+s.resName+"'s backup policy")
			printPolicy(stdout, s.resName, &p, destNames(ctx, s.c))
			return nil
		},
	}
	scopeFlags(set)
	sf := set.Flags()
	sf.StringVar(&o.schedule, "schedule", "", `cron schedule, e.g. "0 3 * * *" (03:00 every day)`)
	sf.StringVar(&o.timezone, "timezone", "", "IANA time zone for the schedule, e.g. Europe/Rome")
	sf.IntVar(&o.keepLast, "keep-last", 0, "always keep the newest N backups")
	sf.IntVar(&o.hourly, "hourly", 0, "keep one backup per hour for N hours")
	sf.IntVar(&o.daily, "daily", 0, "keep one backup per day for N days")
	sf.IntVar(&o.weekly, "weekly", 0, "keep one backup per week for N weeks")
	sf.IntVar(&o.monthly, "monthly", 0, "keep one backup per month for N months")
	sf.StringVar(&o.dest, "destination", "", `destination name or id ("default" for the default destination)`)
	sf.StringVar(&o.method, "method", "", "auto, dump, archive or snapshot")
	sf.BoolVar(&o.enable, "enable", false, "turn scheduled backups on")
	sf.BoolVar(&o.disable, "disable", false, "turn scheduled backups off")
	sf.BoolVar(&o.test, "restore-test", false, "run restore tests on a schedule")
	sf.BoolVar(&o.noTest, "no-restore-test", false, "stop restore tests")
	sf.StringVar(&o.testSchedule, "restore-test-schedule", "", `cron schedule for restore tests, e.g. "0 5 * * 0"`)
	_ = set.RegisterFlagCompletionFunc("method", cobra.FixedCompletions([]string{"auto", "dump", "archive", "snapshot"}, cobra.ShellCompDirectiveNoFileComp))
	_ = set.RegisterFlagCompletionFunc("destination", completeDests)

	reset := &cobra.Command{
		Use:               "reset [resource]",
		Short:             "Drop a resource's own policy and inherit the defaults again",
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := backupScope(cmd, env, firstNonEmpty(firstArg(args), res), true, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var p apiPolicy
			var raw json.RawMessage
			if err := confirmDeletes(rerunLine(), func(yes bool) (err error) {
				raw, err = bdo(ctx, s.c, http.MethodDelete, policyPath(s.env.ID, s.resID), url.Values{"confirm": {strconv.FormatBool(yes)}}, nil, &p)
				return err
			}); err != nil {
				return err
			}
			if flagJSON {
				return printRaw(raw)
			}
			stderr.step("policy", gOK, s.resName+" inherits the default backup policy again")
			printPolicy(stdout, s.resName, &p, destNames(ctx, s.c))
			return nil
		},
	}
	scopeFlags(reset)

	for _, c := range []*cobra.Command{show, set, reset} {
		cmd.AddCommand(cli(clientFlags(c)))
	}
	return cmd
}

// applyPolicyFlags writes the flags that were given into the policy document m
// (keeping every other field as the server sent it) and returns how many it set.
func applyPolicyFlags(cmd *cobra.Command, m map[string]any, schedule, timezone, destID, method, testSchedule string, keepLast, hourly, daily, weekly, monthly int) int {
	for _, k := range []string{"inherited", "nextRunAt", "detected"} {
		delete(m, k) // read-only
	}
	sub := func(k string) map[string]any {
		if v, ok := m[k].(map[string]any); ok {
			return v
		}
		v := map[string]any{}
		m[k] = v
		return v
	}
	f := cmd.Flags()
	n := 0
	set := func(flag string, apply func()) {
		if f.Changed(flag) {
			apply()
			n++
		}
	}
	set("schedule", func() { m["schedule"] = schedule })
	set("timezone", func() { m["timezone"] = timezone })
	set("destination", func() { m["destinationId"] = destID })
	set("method", func() { m["method"] = method })
	set("enable", func() { m["enabled"] = true })
	set("disable", func() { m["enabled"] = false })
	for flag, kv := range map[string]struct {
		k string
		v int
	}{"keep-last": {"keepLast", keepLast}, "hourly": {"hourly", hourly}, "daily": {"daily", daily}, "weekly": {"weekly", weekly}, "monthly": {"monthly", monthly}} {
		set(flag, func() { sub("retention")[kv.k] = kv.v })
	}
	set("restore-test", func() { sub("restoreTest")["enabled"] = true })
	set("no-restore-test", func() { sub("restoreTest")["enabled"] = false })
	set("restore-test-schedule", func() { sub("restoreTest")["schedule"] = testSchedule })
	return n
}
