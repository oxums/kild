package main

// kild cache layers, steps, clean, keep and rules: what BuildKit keeps between
// builds and how long (core/api/ops_layers.go).

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func init() {
	cache, _, err := root.Find([]string{"cache"})
	if err != nil { // cli_cache.go comes first by name
		panic(err)
	}
	var project, kind, unused, search string
	var limit int
	layers := &cobra.Command{Use: "layers", Short: "The layers builds keep: what they are, whose they are, and when they go", Args: cobra.NoArgs,
		Example: `  kild cache layers                         # the largest you can see
  kild cache layers --project prj_1 --kind deps
  kild cache layers --unused 30d`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			h, err := hoursFlag("unused", unused)
			if err != nil {
				return err
			}
			q := url.Values{"limit": {strconv.Itoa(limit)}, "unusedHours": {strconv.FormatInt(max(h, 0), 10)}}
			for k, v := range map[string]string{"projectId": project, "kind": kind, "q": search} {
				if v != "" {
					q.Set(k, v)
				}
			}
			return runLayers(cmd.Context(), c, q)
		}}
	layers.Flags().StringVar(&project, "project", "", "only this project's (id); default: every one you can see")
	layers.Flags().StringVar(&kind, "kind", "", "base, system, deps, folder, app or source")
	layers.Flags().StringVar(&unused, "unused", "", "only layers nothing used for this long (30d, 12h)")
	layers.Flags().StringVar(&search, "search", "", "text in the command")
	layers.Flags().IntVar(&limit, "limit", 30, "how many, at most 500")

	steps := &cobra.Command{Use: "steps [service]", Short: "The steps of a service's build, and which its last builds reused", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			if s.link == nil {
				return errNotLinked
			}
			return runCacheSteps(cmd.Context(), s.c, s.link.ProjectID, s.id)
		}}

	var clean cleanFlags
	cleanCmd := &cobra.Command{Use: "clean", Short: "Delete layers nothing used for a while (shows what goes, then asks)", Args: cobra.NoArgs,
		Example: `  kild cache clean --unused 30d --dry-run
  kild cache clean --unused 30d --kind folder=keep --kind app=7d
  kild cache clean --unused 0 --confirm "delete everything" --yes`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			return runCacheClean(cmd.Context(), c, clean)
		}}
	cleanCmd.Flags().StringVar(&clean.unused, "unused", "", "layers nothing used for this long (30d, 12h; 0: all)")
	cleanCmd.Flags().StringArrayVar(&clean.kinds, "kind", nil, "another time for one kind: deps=60d, folder=keep")
	cleanCmd.Flags().StringVar(&clean.project, "project", "", "only layers of this project (id)")
	cleanCmd.Flags().StringVar(&clean.service, "service", "", "only layers of this service (id)")
	cleanCmd.Flags().BoolVar(&clean.dry, "dry-run", false, "only show what would go")
	cleanCmd.Flags().StringVar(&clean.confirm, "confirm", "", `for scripts, when every layer goes: "delete everything"`)

	var keepFor string
	var always, byRules bool
	keep := &cobra.Command{Use: "keep <service> <step>", Short: "Pin a step of a service, or keep it for a time", Args: cobra.ExactArgs(2), ValidArgsFunction: completeServices,
		Example: `  kild cache steps web                       # the steps, as they are called here
  kild cache keep web "npm ci" --always
  kild cache keep web "npm ci" --for 90d
  kild cache keep web "npm ci" --by-rules    # take its own rule away`,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, args[0])
			if err != nil {
				return err
			}
			if s.link == nil {
				return errNotLinked
			}
			h, err := hoursFlag("for", keepFor)
			if err != nil {
				return err
			}
			if keepFor != "" && h == 0 {
				return &cliError{What: "Can't keep a step for no time", Why: "--for is how long it stays after its last use.", Fix: "Use days or hours, such as 30d, or --by-rules to take the step's own rule away.", Code: "bad_flag"}
			}
			body := map[string]any{"projectId": s.link.ProjectID, "serviceId": s.id, "step": args[1], "keep": "default"}
			switch {
			case always:
				body["keep"] = "always"
			case h > 0:
				body["keep"], body["hours"] = "hours", h
			}
			if err := s.c.do(cmd.Context(), http.MethodPut, "/v1/cache/keep", nil, body, nil); err != nil {
				return err
			}
			stderr.step("cache", gOK, map[string]string{"always": "Pinned ", "hours": "Kept for " + keepFor + ": ", "default": "Back to the rules: "}[body["keep"].(string)]+args[1])
			return nil
		}}
	keep.Flags().StringVar(&keepFor, "for", "", "keep it this long after its last use (90d)")
	keep.Flags().BoolVar(&always, "always", false, "never delete its newest layer")
	keep.Flags().BoolVar(&byRules, "by-rules", false, "take the step's own rule away")
	keep.MarkFlagsOneRequired("for", "always", "by-rules")
	keep.MarkFlagsMutuallyExclusive("for", "always", "by-rules")

	var set string
	rules := &cobra.Command{Use: "rules", Short: "The rules for how long layers are kept", Args: cobra.NoArgs,
		Example: `  kild cache rules --json > rules.json
  kild cache rules --set rules.json         # shows what they delete, then asks`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if set != "" {
				return setCacheRules(cmd.Context(), c, project, set, clean.confirm)
			}
			return runCacheRules(cmd.Context(), c, project)
		}}
	rules.Flags().StringVar(&project, "project", "", "the rules of this project (id); default: the server's")
	rules.Flags().StringVar(&set, "set", "", "a JSON file with rules, limits, maxAgeMs, maxBytes and imagesMaxBytes; - reads it from stdin")
	rules.Flags().StringVar(&clean.confirm, "confirm", "", `for scripts, when the rules delete every layer: "delete everything"`)

	for _, c := range []*cobra.Command{layers, steps, cleanCmd, keep, rules} {
		cache.AddCommand(cli(clientFlags(c)))
	}
}

// hoursFlag reads 30d, 12h or 0; -1 for an empty flag.
func hoursFlag(name, v string) (int64, error) {
	if v == "" {
		return -1, nil
	}
	if v == "0" {
		return 0, nil
	}
	d, err := parseDays(v)
	if err != nil || d < time.Hour {
		return 0, &cliError{What: "Can't read --" + name + " " + v, Why: "It is a time of at least one hour.", Fix: "Use days or hours, such as 30d or 12h.", Code: "bad_flag"}
	}
	return int64(d / time.Hour), nil
}

func hoursText(h int64) string {
	if h >= 48 {
		return fmt.Sprintf("%d days", h/24)
	}
	return fmt.Sprintf("%d h", h)
}

// goes says when a layer is deleted if nothing uses it.
func goes(l cacheLayer) string {
	at, err := time.Parse(time.RFC3339, l.GoesAt)
	switch {
	case l.Busy:
		return "in use"
	case l.Never:
		return "never"
	case err != nil:
		return "when space is needed"
	case time.Until(at) <= 0:
		return "next"
	}
	return "in " + hoursText(int64(time.Until(at)/time.Hour))
}

func layerUsers(l cacheLayer) string {
	var names []string
	for _, u := range l.Users {
		if n := u.Project + "/" + u.Service; !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	if l.Others {
		names = append(names, "others")
	}
	if len(names) > 3 {
		names = append(names[:3], fmt.Sprintf("+%d", len(names)-3))
	}
	return cmp.Or(strings.Join(names, ", "), "not known")
}

func layerRows(ls []cacheLayer) [][]string {
	var rows [][]string
	for _, l := range ls {
		at, _ := time.Parse(time.RFC3339, l.UsedAt)
		rows = append(rows, []string{humanBytes(l.Bytes), string(l.Kind), oneLine(l.Label, 48), oneLine(layerUsers(l), 40), ago(at), goes(l)})
	}
	return rows
}

var layerHead = []string{"SIZE", "KIND", "LAYER", "USED BY", "LAST USED", "GOES"}

func runLayers(ctx context.Context, c *apiClient, q url.Values) error {
	var p cacheLayers
	if err := c.do(ctx, http.MethodGet, "/v1/cache/layers", q, nil, &p); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(p)
	}
	if len(p.Items) == 0 {
		var m struct {
			Problem string `json:"problem"`
		}
		why := "No layers fit."
		if err := c.do(ctx, http.MethodGet, "/v1/cache/map", nil, nil, &m); err == nil && m.Problem != "" {
			why = m.Problem
		}
		stdout.step("cache", gWarn, why)
		return nil
	}
	table(stdout, layerHead, layerRows(p.Items))
	stdout.printf("%s\n", stdout.paint(rDim, fmt.Sprintf("%d of %d layers%s%s in all", len(p.Items), p.Total, stdout.dot(), humanBytes(p.Bytes))))
	if p.Hidden > 0 {
		stdout.printf("%s\n", stdout.paint(rDim, fmt.Sprintf("%d more belong to projects you cannot see", p.Hidden)))
	}
	return nil
}

func runCacheSteps(ctx context.Context, c *apiClient, project, service string) error {
	var v cacheSteps
	if err := c.do(ctx, http.MethodGet, "/v1/cache/services/"+url.PathEscape(project)+"/"+url.PathEscape(service)+"/steps", nil, nil, &v); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(v)
	}
	if len(v.Steps) == 0 {
		stdout.step("cache", gWarn, v.Service+" has no build whose steps Kild remembers. The next one fills this in.")
		return nil
	}
	var rows [][]string
	for _, r := range v.Steps {
		cells := ""
		for _, x := range r.Cells {
			cells += map[string]string{"reused": "=", "ran": "#"}[x]
			if x == "-" {
				cells += "."
			}
		}
		keep := map[string]string{"always": "always", "hours": hoursText(r.Hours)}[r.Keep]
		size := ""
		if r.Bytes > 0 {
			size = humanBytes(r.Bytes)
		}
		rows = append(rows, []string{oneLine(r.Step, 120), string(r.Kind), size, cells, (time.Duration(r.TookMs) * time.Millisecond).Round(100 * time.Millisecond).String(), cmp.Or(keep, "by the rules")})
	}
	table(stdout, []string{"STEP", "KIND", "SIZE", "BUILDS (= reused, # ran)", "TAKES", "KEPT"}, rows)
	stdout.printf("%s\n", stdout.paint(rDim, fmt.Sprintf("%s reused%s%s saved over %d builds", pct(v.Reused), stdout.dot(), (time.Duration(v.SavedMs)*time.Millisecond).Round(time.Second), len(v.Builds))))
	if b := v.Broke; b != nil && b.Row < len(v.Steps) {
		why := map[string]string{"files": strings.Join(b.Files, ", ") + " changed", "new": "it is new", "gone": "its layer was gone", "unknown": "the reason is not known"}[b.Why]
		stdout.step("", gWarn, fmt.Sprintf("The last build stopped reusing at %q: %s.", oneLine(v.Steps[b.Row].Label, 60), why))
	}
	if v.Tip != "" {
		stdout.step("", gNone, v.Tip)
	}
	return nil
}

type cleanFlags struct {
	unused, project, service, confirm string
	kinds                             []string
	dry                               bool
}

// selection is what the flags ask for.
func (f cleanFlags) selection() (map[string]any, error) {
	body := map[string]any{}
	h, err := hoursFlag("unused", f.unused)
	if err != nil {
		return nil, err
	}
	if h >= 0 {
		body["unusedHours"] = h
	}
	kinds := map[string]int64{}
	for _, k := range f.kinds {
		name, v, ok := strings.Cut(k, "=")
		if !ok || v == "" {
			return nil, &cliError{What: "Can't read --kind " + k, Why: "It is a kind and a time.", Fix: "Write deps=60d, or folder=keep to leave them alone.", Code: "bad_flag"}
		}
		if kinds[name] = -1; v != "keep" {
			if kinds[name], err = hoursFlag("kind "+name+"=", v); err != nil {
				return nil, err
			}
		}
	}
	if len(kinds) > 0 {
		body["kinds"] = kinds
	}
	if len(body) == 0 {
		return nil, &cliError{What: "What to clean up?", Why: "Nothing says which layers.", Fix: "Say how long nothing used them:", Cmd: "kild cache clean --unused 30d", Code: "bad_flag"}
	}
	if f.project != "" {
		body["projectId"] = f.project
	}
	if f.service != "" {
		body["serviceId"] = f.service
	}
	return body, nil
}

func runCacheClean(ctx context.Context, c *apiClient, f cleanFlags) error {
	body, err := f.selection()
	if err != nil {
		return err
	}
	var p cachePreview
	if err := c.do(ctx, http.MethodPost, "/v1/cache/cleanup/preview", nil, body, &p); err != nil {
		return err
	}
	if flagJSON && (f.dry || p.Layers == 0) {
		return printJSON(p)
	}
	if !flagJSON {
		if len(p.Items) > 0 {
			table(stdout, layerHead, layerRows(p.Items[:min(10, len(p.Items))]))
		}
		stdout.step("cache", gActive, fmt.Sprintf("%d of %d layers go, which frees %s", p.Layers, p.Total, humanBytes(p.Bytes)))
		for _, x := range p.Stays {
			stdout.step("", gNone, fmt.Sprintf("%d stay: %s", x.Layers, stayText[x.Why]))
		}
		for _, x := range p.Slower {
			stdout.step("", gWarn, fmt.Sprintf("The next build of %s takes about %s longer, once", x.Service, (time.Duration(x.Ms)*time.Millisecond).Round(time.Second)))
		}
	}
	if f.dry || p.Layers == 0 {
		return nil
	}
	if p.Confirm != "" && f.confirm != p.Confirm {
		if !interactive() || flagYes {
			return &cliError{What: "This deletes every layer", Why: "The next build of every service starts from nothing.", Fix: fmt.Sprintf("Keep some, or add --confirm %q to this command.", p.Confirm), Code: "confirmation_required"}
		}
		if err := confirmDanger("deleting every layer", p.Confirm, ""); err != nil {
			return err
		}
	} else if !flagYes {
		if !interactive() {
			return &cliError{What: "Deleting layers needs confirmation", Why: "There is no terminal to ask in.", Fix: "Confirm with --yes, or look first with --dry-run.", Code: "confirmation_required"}
		}
		ok, err := confirm("clean", fmt.Sprintf("Delete %d layers (%s)?", p.Layers, humanBytes(p.Bytes)), false)
		if err != nil {
			return err
		}
		if !ok {
			stderr.step("", gCancel, "Kept the layers")
			return nil
		}
	}
	var out cacheFreed
	if err := c.do(ctx, http.MethodPost, "/v1/cache/cleanup", nil, map[string]string{"token": p.Token, "confirm": p.Confirm}, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("cache", gOK, fmt.Sprintf("Deleted %d layers, freed %s", out.Deleted, humanBytes(out.FreedBytes)))
	if out.Kept > 0 && len(out.Errors) == 0 {
		stderr.step("", gNone, fmt.Sprintf("%d did not go: builds used them meanwhile, or you may not delete them any more", out.Kept))
	}
	for _, e := range out.Errors {
		stderr.step("", gWarn, e)
	}
	return nil
}

var stayText = map[string]string{
	"busy":    "a build uses them now",
	"rule":    "a rule or a pin keeps them",
	"below":   "other layers stand on them",
	"shared":  "others use them, or may have",
	"rights":  "builds of projects you may not deploy use them",
	"outside": "this BuildKit is not Kild's, use buildctl prune there",
}

func ruleText(v cacheRules, i int) string {
	r := v.Rules[i]
	what := cmp.Or(string(r.Kind), "all layers")
	for _, x := range [][2]string{{"of ", r.Project}, {"of service ", r.Service}, {"step ", r.Step}, {"on ", r.Machine}} {
		if x[1] != "" {
			what += " " + x[0] + x[1]
		}
	}
	if r.Previews {
		what += " of previews"
	}
	var keep []string
	if r.Hours > 0 {
		keep = append(keep, "for "+hoursText(r.Hours)+" after the last use")
	}
	if r.MaxBytes > 0 {
		keep = append(keep, "up to "+humanBytes(r.MaxBytes))
		if r.PerProject {
			keep[len(keep)-1] += " per project"
		}
	}
	if r.Never {
		keep = []string{"for good"}
	}
	return "keep " + what + " " + strings.Join(keep, ", ")
}

func runCacheRules(ctx context.Context, c *apiClient, project string) error {
	q := url.Values{}
	if project != "" {
		q.Set("projectId", project)
	}
	var v cacheRules
	if err := c.do(ctx, http.MethodGet, "/v1/cache/rules", q, nil, &v); err != nil {
		return err
	}
	if flagJSON { // what --set takes
		out := map[string]any{"rules": v.Rules, "limits": v.Limits}
		if v.MaxAgeOwn { // the server's would become the project's own
			out["maxAgeMs"] = v.MaxAgeMs
		}
		if project == "" {
			out["maxBytes"], out["imagesMaxBytes"] = v.MaxBytes, v.ImagesMax
		}
		return printJSON(out)
	}
	for i := range v.Rules {
		stdout.step(strconv.Itoa(i+1), gNone, ruleText(v, i))
	}
	rest := "keep everything else until the space is needed"
	if v.MaxAgeMs > 0 {
		rest = "keep everything else for " + hoursText(v.MaxAgeMs/3_600_000) + " after the last use"
	}
	stdout.step(strconv.Itoa(len(v.Rules)+1), gNone, rest)
	for _, k := range []string{"base", "system", "deps", "folder", "app", "source"} {
		if n := v.Limits[k]; n > 0 {
			stdout.step(k, gNone, "at most "+humanBytes(n))
		}
	}
	if n := cmp.Or(v.MaxBytes, v.BuilderBytes); n > 0 && project == "" {
		stdout.step("total", gNone, "at most "+humanBytes(n))
	}
	if v.ImagesMax > 0 && project == "" {
		stdout.step("images", gNone, "at most "+humanBytes(v.ImagesMax)+" of pulled images on each machine")
	}
	return nil
}

func setCacheRules(ctx context.Context, c *apiClient, project, file, words string) error {
	in := io.Reader(os.Stdin)
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return &cliError{What: "Can't read " + file, Why: err.Error(), Fix: "Write the rules there now, then change them:", Cmd: "kild cache rules --json > " + file, Code: "bad_flag"}
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	var body cacheRulesChange
	dec := json.NewDecoder(in)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		return &cliError{What: "Can't read the rules", Why: err.Error(), Fix: "Start from the ones there are:", Cmd: "kild cache rules --json", Code: "bad_flag"}
	}
	if body.ProjectID = project; project != "" {
		body.MaxBytes, body.ImagesMax = nil, nil // only the server has them
	}
	var e struct {
		Layers  int    `json:"layers"`
		Bytes   int64  `json:"bytes"`
		Images  int    `json:"images"`
		Pulled  int64  `json:"imageBytes"`
		Confirm string `json:"confirm"`
	}
	if err := c.do(ctx, http.MethodPost, "/v1/cache/rules/preview", nil, body, &e); err != nil {
		return err
	}
	if e.Layers > 0 {
		stderr.step("cache", gWarn, fmt.Sprintf("These rules delete %d layers now (%s)", e.Layers, humanBytes(e.Bytes)))
	}
	if e.Images > 0 {
		stderr.step("images", gWarn, fmt.Sprintf("They remove %d unused pulled images now (%s)", e.Images, humanBytes(e.Pulled)))
	}
	switch {
	case e.Confirm != "" && words == e.Confirm:
	case e.Confirm != "" && (!interactive() || flagYes):
		return &cliError{What: "These rules delete every layer", Why: "The next build of every service starts from nothing.", Fix: fmt.Sprintf("Keep more, or add --confirm %q.", e.Confirm), Code: "confirmation_required"}
	case e.Confirm != "":
		if err := confirmDanger("deleting every layer", e.Confirm, ""); err != nil {
			return err
		}
	case e.Layers+e.Images > 0 && !flagYes:
		if !interactive() {
			return &cliError{What: "Rules that delete something need confirmation", Why: "There is no terminal to ask in.", Fix: "Confirm with --yes.", Code: "confirmation_required"}
		}
		if ok, err := confirm("rules", "Save them?", false); err != nil || !ok {
			if err == nil {
				stderr.step("", gCancel, "Kept the rules as they were")
			}
			return err
		}
	}
	body.Confirm = e.Confirm
	if err := c.do(ctx, http.MethodPut, "/v1/cache/rules", nil, body, nil); err != nil {
		return err
	}
	stderr.step("cache", gOK, "Saved the rules")
	return nil
}
