package main

// `kild config` reads and changes the server's settings through the
// settings API (GET /v1/config, PUT/DELETE /v1/config/{scope}/{key}): the
// same values and checks as Settings in the dashboard. The CLI's own flag
// settings stay in cli.json ("settings"; kild default and kild instances show the file).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/initsys"
)

type apiSettingDef struct {
	Key         string   `json:"key"`
	Kind        string   `json:"kind"`
	Default     any      `json:"default"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Scopes      []string `json:"scopes"`
	Options     []string `json:"options"`
	Secret      bool     `json:"secret"`
	Restart     bool     `json:"restart"`
	Dangerous   bool     `json:"dangerous"`
}

type apiResolved struct {
	Key    string `json:"key"`
	Value  any    `json:"value"`
	Source string `json:"source"`
	Ref    *struct {
		Scope string `json:"scope"`
		ID    string `json:"id"`
	} `json:"ref"`
	Locked  string `json:"locked"`
	IsSet   bool   `json:"isSet"`
	Warning string `json:"warning"`
}

type apiSettings struct {
	Defs   []apiSettingDef `json:"defs"`
	Values []apiResolved   `json:"values"`
}

var settingScopes = []string{"instance", "workspace", "project", "environment", "user"}

// settingValue turns the typed argument into the setting's JSON: strings stay strings, everything else is JSON.
func settingValue(d apiSettingDef, arg string) json.RawMessage {
	switch d.Kind {
	case "string", "enum", "color", "duration":
		if d.Kind == "duration" && strings.Trim(arg, "0123456789") == "" && arg != "" {
			return json.RawMessage(arg) // plain milliseconds
		}
		b, _ := json.Marshal(arg)
		return b
	}
	if json.Valid([]byte(arg)) {
		return json.RawMessage(arg)
	}
	b, _ := json.Marshal(arg) // let the server say why it doesn't fit
	return b
}

// shownValue prints a resolved value; secrets only say whether they are set.
func shownValue(d apiSettingDef, r apiResolved) string {
	if d.Secret {
		if r.IsSet {
			return "(set)"
		}
		return "(not set)"
	}
	v := r.Value
	if r.Source == "default" || v == nil {
		v = d.Default
	}
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func shownSource(r apiResolved) string {
	switch {
	case r.Locked != "":
		return "set by " + r.Locked
	case r.Ref != nil && r.Ref.ID != "":
		return r.Ref.Scope + " " + r.Ref.ID
	case r.Ref != nil:
		return r.Ref.Scope
	}
	return r.Source
}

func fetchSettings(cmd *cobra.Command, c *apiClient) (*apiSettings, error) {
	var s apiSettings
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/config", nil, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func findSetting(s *apiSettings, key string) (apiSettingDef, apiResolved, error) {
	for _, d := range s.Defs {
		if d.Key == key {
			for _, r := range s.Values {
				if r.Key == key {
					return d, r, nil
				}
			}
			return d, apiResolved{Key: key, Source: "default"}, nil
		}
	}
	return apiSettingDef{}, apiResolved{}, &cliError{What: "No setting " + key, Why: "The server has no setting by that name, or only admins may see it.",
		Fix: "List the settings, optionally under a prefix:", Cmd: "kild config list " + strings.SplitN(key, ".", 2)[0], Code: "setting_unknown"}
}

// settingScope is where a change lands: --scope, else yours when the setting allows it, else the instance's (as in the dashboard).
func settingScope(d apiSettingDef, scope string) (string, error) {
	if scope == "" {
		if slices.Contains(d.Scopes, "user") {
			return "user", nil
		}
		return "instance", nil
	}
	if scope != "instance" && !slices.Contains(d.Scopes, scope) {
		allowed := append([]string{"instance"}, d.Scopes...)
		return "", &cliError{What: d.Key + " cannot be set per " + scope, Why: "It may only be set at: " + strings.Join(allowed, ", ") + ".",
			Fix: "Set it at one of those:", Cmd: "kild config set " + d.Key + " <value> --scope " + allowed[len(allowed)-1], Code: "scope_not_allowed"}
	}
	return scope, nil
}

func scopeQuery(scope, id string) (url.Values, error) {
	switch scope {
	case "workspace", "project", "environment":
		if id == "" {
			return nil, &cliError{What: "--id is needed for --scope " + scope, Why: "A " + scope + " override belongs to one " + scope + ".", Fix: "Give its id:", Cmd: "kild config set <key> <value> --scope " + scope + " --id <" + scope + "-id>", Code: "scope_id_missing"}
		}
		return url.Values{"id": {id}}, nil
	}
	return url.Values{}, nil
}

func init() {
	var scope, id string
	var all bool
	cfgCmd := &cobra.Command{
		Use:   "config",
		Short: "Read and change the server's settings (the same as Settings in the dashboard)",
		Long: "Settings resolve from their default, instance.yaml, KILD_* variables, then overrides at the instance, a workspace, project or environment, and you. " +
			"set and reset change yours when the setting allows it, else the instance's (admins only); --scope picks another level.",
		Example: `  kild config get update.channel
  kild config set update.channel nightly
  kild config set build.webhook_url https://hooks.example.com
  kild config list ui.feedback
  kild config reset update.channel`,
	}
	cfgCmd.PersistentFlags().StringVar(&scope, "scope", "", "where to change it: "+strings.Join(settingScopes, ", ")+" (default: yours if allowed, else the instance)")
	cfgCmd.PersistentFlags().StringVar(&id, "id", "", "the workspace, project or environment id, with --scope workspace|project|environment")
	_ = cfgCmd.RegisterFlagCompletionFunc("scope", cobra.FixedCompletions(settingScopes, cobra.ShellCompDirectiveNoFileComp))

	list := &cobra.Command{
		Use:   "list [prefix]",
		Short: "Settings and their values, with where each value comes from",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			s, err := fetchSettings(cmd, c)
			if err != nil {
				return err
			}
			byKey := map[string]apiResolved{}
			for _, r := range s.Values {
				byKey[r.Key] = r
			}
			prefix := first(args)
			type row struct{ Key, Value, Source string }
			var rows []row
			for _, d := range s.Defs {
				if !all && prefix == "" && strings.HasPrefix(d.Key, "ui.") || prefix != "" && !strings.HasPrefix(d.Key, prefix) {
					continue
				}
				r, ok := byKey[d.Key]
				if !ok {
					r = apiResolved{Key: d.Key, Source: "default"}
				}
				rows = append(rows, row{d.Key, shownValue(d, r), shownSource(r)})
			}
			sort.Slice(rows, func(i, j int) bool { return rows[i].Key < rows[j].Key })
			if flagJSON {
				return printJSON(rows)
			}
			if len(rows) == 0 {
				return &cliError{What: "No settings under " + prefix, Fix: "List them all:", Cmd: "kild config list --all", Code: "setting_unknown"}
			}
			for _, r := range rows {
				stdout.printf("%s  %s  %s\n", r.Key, r.Value, stdout.paint(rDim, r.Source))
			}
			return nil
		},
	}
	list.Flags().BoolVar(&all, "all", false, "include the dashboard's ui.* settings when no prefix is given")

	get := &cobra.Command{
		Use:   "get <key>",
		Short: "A setting's value, where it comes from, and what it does",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			s, err := fetchSettings(cmd, c)
			if err != nil {
				return err
			}
			d, r, err := findSetting(s, args[0])
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]any{"def": d, "value": r})
			}
			stdout.printf("%s\n", shownValue(d, r))
			stderr.note("from", shownSource(r))
			if d.Title != "" {
				stderr.note("what", d.Title+". "+d.Description)
			}
			if len(d.Options) > 0 {
				stderr.note("options", strings.Join(d.Options, ", "))
			}
			return nil
		},
	}

	set := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Change a setting (validated by the server)",
		Long:  "Strings are taken as typed; numbers, booleans, lists and objects as JSON. Durations take 5s, 2m or milliseconds. Settings marked dangerous ask first (--yes skips the question).",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			s, err := fetchSettings(cmd, c)
			if err != nil {
				return err
			}
			d, r, err := findSetting(s, args[0])
			if err != nil {
				return err
			}
			at, err := settingScope(d, scope)
			if err != nil {
				return err
			}
			q, err := scopeQuery(at, id)
			if err != nil {
				return err
			}
			if at == "instance" && r.Locked != "" {
				return &cliError{What: d.Key + " is set by " + r.Locked, Why: "A value from instance.yaml or a KILD_* variable can't be changed through the API.", Fix: "Change it in " + r.Locked + ", then restart Kild:", Cmd: initsys.Host().Restart("kild"), Code: "setting_locked"}
			}
			body := map[string]any{"value": settingValue(d, args[1])}
			if d.Dangerous {
				ok, err := confirm("config", fmt.Sprintf("%s is marked dangerous (%s). Change it to %s?", d.Key, d.Title, args[1]), false)
				if err != nil {
					return err
				}
				if !ok {
					return &cliError{What: "Not changed", Why: d.Key + " is marked dangerous and the change wasn't confirmed.", Fix: "Confirm it with --yes:", Cmd: "kild config set " + d.Key + " " + args[1] + " --yes", Code: "confirmation_required"}
				}
				body["confirm"] = true
			}
			var out apiResolved
			if err := confirmDeletes(rerunLine(), func(yes bool) error {
				if yes {
					body["confirm"] = true
				}
				return c.do(cmd.Context(), http.MethodPut, "/v1/config/"+at+"/"+url.PathEscape(d.Key), q, body, &out)
			}); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stderr.step("config", gOK, fmt.Sprintf("%s = %s (%s)", d.Key, shownValue(d, out), at))
			if out.Warning != "" {
				stderr.step("note", gWarn, out.Warning)
			}
			if d.Restart {
				stderr.note("restart", "Takes effect after Kild restarts: "+initsys.Host().Restart("kild"))
			}
			return nil
		},
	}

	reset := &cobra.Command{
		Use:   "reset <key>",
		Short: "Remove an override; the value from the next level applies again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			s, err := fetchSettings(cmd, c)
			if err != nil {
				return err
			}
			d, _, err := findSetting(s, args[0])
			if err != nil {
				return err
			}
			at, err := settingScope(d, scope)
			if err != nil {
				return err
			}
			q, err := scopeQuery(at, id)
			if err != nil {
				return err
			}
			var out apiResolved
			if err := confirmDeletes(rerunLine(), func(yes bool) error {
				if yes {
					q.Set("confirm", "true")
				}
				return c.do(cmd.Context(), http.MethodDelete, "/v1/config/"+at+"/"+url.PathEscape(d.Key), q, nil, &out)
			}); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			stderr.step("config", gOK, fmt.Sprintf("%s = %s (from %s)", d.Key, shownValue(d, out), shownSource(out)))
			if out.Warning != "" {
				stderr.step("note", gWarn, out.Warning)
			}
			return nil
		},
	}

	cfgCmd.AddCommand(list, get, set, reset)
	root.AddCommand(cfgCmd)
}

// asked are the refusals that say what a change costs, by their titles
// (core/api/keep_less.go): what is asked then, and what was kept by a no.
var asked = map[string]struct{ question, no string }{
	"This deletes what is kept today": {"Save it and delete that?", "It would have deleted what is kept today."},
	"This cuts nodes off":             {"Save it and cut them off?", "It would have cut nodes off."},
}

// confirmDeletes sends a change and, when the server says that it deletes
// something or cuts nodes off, shows what and asks before sending it again
// confirmed. --yes says yes, and what goes is printed all the same.
func confirmDeletes(again string, send func(yes bool) error) error {
	err := send(false)
	var ce *cliError
	if !errors.As(err, &ce) || asked[ce.What].question == "" {
		return err
	}
	ask := asked[ce.What]
	why, _, _ := strings.Cut(ce.Why, " Repeat the request with")
	if !flagYes && !interactive() {
		return &cliError{What: ce.What, Why: why + " There is no terminal to ask in.", Fix: "Run it again with --yes if that is what you want:", Cmd: again + " --yes", Code: "confirmation_required"}
	}
	stderr.step("keep", gWarn, why)
	ok, err := confirm("keep", ask.question, false)
	if err != nil {
		return err
	}
	if !ok {
		return &cliError{What: "Nothing changed", Why: ask.no, Code: "cancelled"}
	}
	return send(true)
}
