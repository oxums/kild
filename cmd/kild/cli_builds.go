package main

// kild builds (D493): which machines build, in which order, and where the next
// build would run. Maps onto /v1/build-lists. kild nodes role says whether a
// machine builds at all.

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/spf13/cobra"
)

type apiBuildList struct {
	ID        string   `json:"id"`
	Scope     string   `json:"scope"`
	ScopeID   string   `json:"scopeId,omitempty"`
	Name      string   `json:"name"`
	Everyone  bool     `json:"everyMachine"`
	Pool      []string `json:"pool"`
	Strategy  string   `json:"strategy"`
	Fallbacks []string `json:"fallbacks"`
	Cache     string   `json:"cache"`
	Revision  int      `json:"revision"`
	Place     string   `json:"place,omitempty"`
	Default   bool     `json:"default"`
	Warning   string   `json:"warning,omitempty"`
	Uses      []any    `json:"uses,omitempty"`
	Hidden    int      `json:"hidden,omitempty"`
}

type apiBuildLists struct {
	Offered     bool           `json:"offered"`
	InheritedID string         `json:"inheritedId"`
	Items       []apiBuildList `json:"items"`
	Machines    []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Builds bool   `json:"builds"`
	} `json:"machines"`
}

func (l *apiBuildLists) name(id string) string {
	for _, m := range l.Machines {
		if m.ID == id {
			return m.Name
		}
	}
	return id
}

func (l *apiBuildLists) names(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = l.name(id)
	}
	return strings.Join(out, ", ")
}

// buildsPlace is where --env, --project or --workspace point; without them, the whole Kild.
func buildsPlace(cmd *cobra.Command) (*registryScope, error) {
	if flagStr(cmd, "env") == "" {
		return registryPlace(cmd)
	}
	s, err := newScope(cmd)
	if err != nil {
		return nil, err
	}
	p, e, err := s.env("")
	return &registryScope{s, "environment", e.ID, p.Name + "/" + e.Name, " --project " + quoteArg(p.Name) + " --env " + quoteArg(e.Name)}, err
}

// buildLists are the lists that can be used in a place. Without one: those of
// every workspace too, as everybody who looks for a list wants to find it. uses
// has the server look through everything for who uses them.
func buildLists(r *registryScope, uses bool) (*apiBuildLists, json.RawMessage, error) {
	get := func(kind, id string) (*apiBuildLists, json.RawMessage, error) {
		q := url.Values{"uses": {strconv.FormatBool(uses)}}
		if kind != "instance" {
			q.Set(kind+"Id", id)
		}
		var raw json.RawMessage
		if err := r.c.do(r.cmd.Context(), http.MethodGet, "/v1/build-lists", q, nil, &raw); err != nil {
			return nil, nil, err
		}
		l := &apiBuildLists{}
		return l, raw, json.Unmarshal(raw, l)
	}
	out, raw, err := get(r.kind, r.id)
	if err != nil || r.kind != "instance" {
		return out, raw, err
	}
	var ws struct {
		Items []struct{ ID, Name string } `json:"items"`
	}
	if err := r.c.do(r.cmd.Context(), http.MethodGet, "/v1/workspaces", url.Values{"limit": {"500"}}, nil, &ws); err != nil {
		return nil, nil, err
	}
	for _, w := range ws.Items {
		l, _, err := get("workspace", w.ID)
		if err != nil {
			return nil, nil, err
		}
		for _, it := range l.Items {
			if it.Scope == "workspace" {
				it.Default = false // there, and not for the whole Kild
				out.Items = append(out.Items, it)
			}
		}
	}
	return out, nil, nil
}

func findBuildList(r *registryScope, ref string) (*apiBuildList, *apiBuildLists, error) {
	all, _, err := buildLists(r, false)
	if err != nil {
		return nil, nil, err
	}
	l, err := pickFrom("build list", "workspace", ref, all.Items, func(l apiBuildList) string { return l.ID }, func(l apiBuildList) string { return l.Name },
		func(l apiBuildList) string { return l.Name }, func(l apiBuildList) string { return l.Place })
	return &l, all, err
}

// machineList reads "forge, ampere-1". "none" and "" are no machine.
func machineList(v string) []string {
	out := []string{}
	for _, m := range strings.Split(v, ",") {
		if m = strings.TrimSpace(m); m != "" && m != "none" {
			out = append(out, m)
		}
	}
	return out
}

func init() { root.AddCommand(buildsCommand()) }

func buildsCommand() *cobra.Command {
	builds := &cobra.Command{
		Use: "builds", Short: "Where builds run: lists of machines, how the next one is picked, and fallbacks",
		Long: `A build list says which machines share the builds, how the next one is picked, and who builds when none
of them can. The whole Kild, a workspace, a project or an environment goes by one (kild builds use), and a
service can have its own (kild service set web buildList=Fast). The list Default is always there: every machine
that may build, with the server last. Which machines may build at all: kild nodes role.`,
	}
	places := func(c *cobra.Command, env bool) *cobra.Command {
		c.Flags().String("project", "", "for this project (default: for the whole Kild)")
		c.Flags().String("workspace", "", "for this workspace")
		if env {
			c.Flags().String("env", "", "for this environment")
		}
		return verb(c)
	}

	builds.AddCommand(places(&cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "The build lists, and which one is used", Args: cobra.NoArgs,
		Example: "  kild builds ls\n  kild builds ls --project shop --env production",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := buildsPlace(cmd)
			if err != nil {
				return err
			}
			all, raw, err := buildLists(r, true)
			if err != nil {
				return err
			}
			if flagJSON {
				if raw != nil {
					return printJSON(raw)
				}
				return printJSON(all)
			}
			var cells [][]string
			for _, l := range all.Items {
				pool := "every machine"
				if !l.Everyone {
					pool = all.names(l.Pool)
				}
				used := ""
				if l.Default {
					used = "used here"
				}
				g := gOK
				if l.Warning != "" {
					g = gWarn
				}
				cells = append(cells, []string{stdout.glyph(g) + " " + l.Name, l.ID, pool, strings.ReplaceAll(l.Strategy, "_", " "), l.Cache, cmp.Or(all.names(l.Fallbacks), "none"), l.Place, strconv.Itoa(len(l.Uses) + l.Hidden), used})
			}
			table(stdout, []string{"  LIST", "ID", "MACHINES", "PICKED BY", "CACHE", "FALLBACKS", "FOR", "CHOSEN BY", ""}, cells)
			for _, l := range all.Items {
				if l.Warning != "" {
					stdout.step(l.Name, gWarn, l.Warning)
				}
			}
			if !all.Offered {
				stdout.note("", "Every build runs on the server: no other machine builds. Let one: kild nodes role <node> both")
			}
			return nil
		}}, true))

	var name, pool, strategy, cache, fallback, more string
	var every bool
	shape := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&pool, "pool", "", "the machines that share the builds, with commas: forge,ampere-1 (server is the server itself)")
		c.Flags().BoolVar(&every, "every-machine", false, "every machine that may build, also those that join later")
		c.Flags().StringVar(&strategy, "strategy", "auto", "how the next one is picked: auto, resources, round_robin or spare_server")
		c.Flags().StringVar(&cache, "cache", "", "the build cache: keep (each machine has its own), share (the others get it too) or clear (deleted after each build). Left out for a new list: share with two machines or more")
		c.Flags().StringVar(&fallback, "fallback", "", "who builds when none of them can, in this order, with commas; none: nobody")
		c.MarkFlagsMutuallyExclusive("pool", "every-machine")
		return c
	}
	save := func(r *registryScope, method, path string, q url.Values, body map[string]any, done string) error {
		var raw json.RawMessage
		if err := r.c.do(r.cmd.Context(), method, path, q, body, &raw); err != nil {
			return err
		}
		if flagJSON {
			return printJSON(raw)
		}
		var l apiBuildList
		if err := json.Unmarshal(raw, &l); err != nil {
			return err
		}
		stdout.step(done, gOK, l.Name+stdout.dot()+l.ID)
		if done == "made" {
			stdout.note("", "Nothing uses it yet: kild builds use "+quoteArg(l.Name)+r.flags+", or for one service: kild service set <service> buildList="+l.ID)
		}
		return nil
	}

	builds.AddCommand(places(shape(&cobra.Command{Use: "create <name>", Aliases: []string{"add"}, Short: "Make a build list", Args: cobra.ExactArgs(1),
		Example: `  kild builds create Fast --pool forge,ampere-1 --fallback server
  kild builds create Turns --every-machine --strategy round_robin --workspace acme`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := buildsPlace(cmd)
			if err != nil {
				return err
			}
			if r.kind == "project" {
				return &cliError{What: "A project has no build lists of its own", Why: "A list belongs to the whole Kild or to a workspace, and a project uses one of those.", Fix: "Make it there, then use it for the project:", Cmd: "kild builds create " + quoteArg(args[0]) + " …\nkild builds use " + quoteArg(args[0]) + r.flags, Code: "usage"}
			}
			if pool == "" && !every {
				return &cliError{What: "Which machines?", Why: "A build list needs at least one.", Fix: "Name them, or take every one that may build:", Cmd: "kild builds create " + quoteArg(args[0]) + " --pool server\nkild builds create " + quoteArg(args[0]) + " --every-machine", Code: "usage"}
			}
			l := map[string]any{"scope": r.kind, "scopeId": r.id, "name": args[0], "everyMachine": every, "pool": machineList(pool), "strategy": strategy, "fallbacks": machineList(fallback)}
			if cache != "" { // else the server decides
				l["cache"] = cache
			}
			return save(r, http.MethodPost, "/v1/build-lists", nil, l, "made")
		}}), false))

	edit := shape(&cobra.Command{Use: "edit <list>", Short: "Change a build list: only what you name", Args: cobra.ExactArgs(1),
		Example: `  kild builds edit Fast --add-fallback server
  kild builds edit default --strategy round_robin
  kild builds edit Fast --cache share`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := buildsPlace(cmd)
			if err != nil {
				return err
			}
			l, _, err := findBuildList(r, args[0])
			if err != nil {
				return err
			}
			set := cmd.Flags().Changed
			if !slices.ContainsFunc([]string{"name", "pool", "every-machine", "strategy", "cache", "fallback", "add-fallback"}, set) {
				return &cliError{What: "Nothing to change", Why: "No flag says what should be different.", Fix: "For example:", Cmd: "kild builds edit " + quoteArg(args[0]) + " --add-fallback server", Code: "usage"}
			}
			if set("name") {
				l.Name = name
			}
			if set("pool") {
				l.Everyone, l.Pool = false, machineList(pool)
			}
			if set("every-machine") {
				l.Everyone = every
			}
			if set("strategy") {
				l.Strategy = strategy
			}
			if set("cache") {
				l.Cache = cache
			}
			if set("fallback") {
				l.Fallbacks = machineList(fallback)
			}
			l.Fallbacks = append(l.Fallbacks, machineList(more)...)
			return save(r, http.MethodPut, "/v1/build-lists/"+url.PathEscape(l.ID), url.Values{"revision": {strconv.Itoa(l.Revision)}},
				map[string]any{"name": l.Name, "everyMachine": l.Everyone, "pool": l.Pool, "strategy": l.Strategy, "cache": l.Cache, "fallbacks": l.Fallbacks}, "changed")
		}})
	edit.Flags().StringVar(&name, "name", "", "another name")
	edit.Flags().StringVar(&more, "add-fallback", "", "a machine that builds when nobody before it can")
	builds.AddCommand(places(edit, false))

	var inherit bool
	use := &cobra.Command{Use: "use [list]", Short: "Let the whole Kild, a workspace, a project or an environment build by a list", Args: cobra.MaximumNArgs(1),
		Example: `  kild builds use Fast
  kild builds use Fast --project shop --env production
  kild builds use --inherit --project shop     # as its workspace again`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := buildsPlace(cmd)
			if err != nil {
				return err
			}
			if (len(args) == 0) != inherit {
				return &cliError{What: "Which list?", Why: "Name one, or say --inherit to take the choice back.", Fix: "See which there are:", Cmd: "kild builds ls" + r.flags, Code: "usage"}
			}
			q, path := url.Values{}, "/v1/config/"+r.kind+"/build.list"
			if r.id != "" {
				q.Set("id", r.id)
			}
			var raw json.RawMessage
			say := "the list it inherits"
			if inherit {
				err = r.c.do(cmd.Context(), http.MethodDelete, path, q, nil, &raw)
			} else {
				l, _, ferr := findBuildList(r, args[0])
				if ferr != nil {
					return ferr
				}
				say = l.Name
				err = r.c.do(cmd.Context(), http.MethodPut, path, q, map[string]any{"value": l.ID}, &raw)
			}
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			stdout.step("used", gOK, say+stdout.dot()+"for "+r.name)
			stdout.note("", "Builds that wait go by it. A service with its own list keeps that one.")
			return nil
		}}
	use.Flags().BoolVar(&inherit, "inherit", false, "take the choice back: what is above decides again")
	builds.AddCommand(places(use, true))

	builds.AddCommand(places(&cobra.Command{Use: "rm <list>", Aliases: []string{"remove", "delete"}, Short: "Delete a build list (Default: back to what it was at first)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := buildsPlace(cmd)
			if err != nil {
				return err
			}
			l, _, err := findBuildList(r, args[0])
			if err != nil {
				return err
			}
			path := "/v1/build-lists/" + url.PathEscape(l.ID)
			done, err := nodeConfirm(cmd.Context(), r.c, http.MethodDelete, path, nil, nil, "Delete the build list "+l.Name+"?", "Delete it", "kild builds rm "+quoteArg(args[0])+r.flags)
			if err != nil {
				return err
			}
			if !done {
				if err := r.c.do(cmd.Context(), http.MethodDelete, path, url.Values{"confirm": {"true"}}, nil, nil); err != nil {
					return err
				}
			}
			if flagJSON {
				return printJSON(map[string]string{"deleted": l.ID})
			}
			stdout.step("deleted", gOK, l.Name)
			return nil
		}}, false))

	builds.AddCommand(verb(&cobra.Command{Use: "where [service]", Aliases: []string{"why"}, Short: "Where the next build of a service runs, and why there", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(s.id)+"/build-machine", nil, nil, &raw); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			var w struct {
				NoBuild, ListName, SetBy, Node, Line, Reason string
				Waits                                        bool
				Looked                                       []struct {
					Node, Name, Reason string
					OK                 bool
				}
				Times []struct {
					NodeName string
					Emulated bool
					Ms       int64
				}
			}
			if err := json.Unmarshal(raw, &w); err != nil {
				return err
			}
			if w.NoBuild != "" {
				stdout.step("", gInfo, w.NoBuild)
				return nil
			}
			g := gOK
			if w.Node == "" && !w.Waits {
				g = gFail
			}
			stdout.step("next", g, w.Line)
			stdout.note("", w.Reason)
			stdout.note("", "By the build list "+w.ListName+" ("+map[string]string{"service": "the service's own choice", "default": "the default"}[w.SetBy]+map[bool]string{true: "set for the " + w.SetBy}[w.SetBy != "service" && w.SetBy != "default"]+").")
			for _, l := range w.Looked {
				g := gInfo
				switch {
				case l.Node == w.Node:
					g = gOK
				case !l.OK:
					g = gFail
				}
				stdout.step(l.Name, g, l.Reason)
			}
			for _, t := range w.Times {
				note := "The last build on " + t.NodeName + " took " + (time.Duration(t.Ms) * time.Millisecond).Round(time.Second).String()
				if t.Emulated {
					note += ", emulated"
				}
				stdout.note("", note+".")
			}
			return nil
		}}))

	builds.AddCommand(verb(&cobra.Command{Use: "machines [service]", Short: "Machines that one build of a service could be sent to, and what each has free", Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		Example: "  kild builds machines api\n  kild redeploy api --build-on forge",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := resolveService(cmd, firstArg(args))
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(s.id)+"/build-machines", nil, nil, &raw); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			var v struct {
				NoBuild, ListName, Node string
				Machines                []struct {
					ID, Name, Architecture, Reason  string
					Usable, Waits, Emulated, Asks   bool
					MemoryFree, MemoryTotal, LastMs int64
					CPUFree, CPUCores               float64
				}
			}
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			if v.NoBuild != "" {
				stdout.step("", gInfo, v.NoBuild)
				return nil
			}
			for _, m := range v.Machines {
				g, say := gOK, []string{m.Architecture}
				switch {
				case !m.Usable:
					g = gFail
				case m.Waits || m.Asks:
					g = gWarn
				}
				if m.Emulated && m.Usable {
					say = append(say, "emulated, several times slower")
				}
				if m.MemoryFree >= 0 {
					say = append(say, humanize.IBytes(uint64(m.MemoryFree))+" of "+humanize.IBytes(uint64(m.MemoryTotal))+" memory free", fmt.Sprintf("%.1f of %.0f processors free", m.CPUFree, m.CPUCores)) //nolint:gosec // checked above, and a total is never less
				}
				if m.LastMs > 0 {
					say = append(say, "last build "+(time.Duration(m.LastMs)*time.Millisecond).Round(time.Second).String())
				}
				if m.ID == v.Node {
					say = append(say, "next by the build list "+v.ListName)
				}
				stdout.step(m.Name, g, strings.Join(say, ", "))
				if m.Reason != "" {
					stdout.note("", m.Reason)
				} else if m.Asks {
					stdout.note("", "It is for services only, so you are asked first.")
				}
			}
			return nil
		}}))
	return builds
}
