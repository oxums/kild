package main

// kild cache: build cache usage, clearing and pruning, the registry's
// pull-through cache; kild updates: image auto-update of a service
// (core/api/ops_cache.go).

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type cacheSvcView struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Bytes       int64   `json:"bytes"`
	Entries     int64   `json:"entries"`
	Builds      int     `json:"builds"`
	HitRate     float64 `json:"hitRate"`
	AvgBuildMs  int64   `json:"avgBuildMs"`
	LastBuildAt string  `json:"lastBuildAt"`
}

type cacheUsageView struct {
	Instances []struct {
		ID, Component, Name, Error string
		Bytes, Entries             int64
	} `json:"instances"`
	Projects []struct {
		ID       string         `json:"id"`
		Name     string         `json:"name"`
		Bytes    int64          `json:"bytes"`
		HitRate  float64        `json:"hitRate"`
		MaxBytes int64          `json:"maxBytes"`
		Services []cacheSvcView `json:"services"`
	} `json:"projects"`
}

type freedView struct {
	FreedBytes     int64    `json:"freedBytes"`
	RemovedEntries int64    `json:"removedEntries"`
	Errors         []string `json:"errors"`
}

func init() {
	cache := &cobra.Command{
		Use:   "cache",
		Short: "Build cache usage, clear a service's cache, and the registry's pull-through cache",
		Long: `Build caches keep layers between builds, per service and branch. The registry's
pull-through cache keeps images from Docker Hub, GHCR and others, so pulls stop
hitting their rate limits.`,
		Example: `  kild cache                       # usage of the linked project
  kild cache clear web             # clear one service's build cache (asks first)
  kild cache prune --max-bytes 5GiB
  kild cache mirrors               # what the pull-through cache holds
  kild cache mirrors hosts         # containerd/BuildKit config to pull through it`,
		Args: cobra.NoArgs,
	}
	var project string
	usage := &cobra.Command{Use: "usage", Short: "Build cache size and hit rate per service", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runCacheUsage(cmd, project) }}
	usage.Flags().StringVar(&project, "project", "", "project id (default: the linked project; --all-projects for every one)")
	cache.RunE = usage.RunE
	cache.Flags().AddFlagSet(usage.Flags())

	clear := &cobra.Command{Use: "clear [service]", Short: "Clear a service's build cache; the next build is cold (asks first; --yes for scripts)",
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error { return runCacheClear(cmd, firstArg(args)) }}

	var maxBytes, maxAge string
	prune := &cobra.Command{Use: "prune", Short: "Prune the linked project's build caches to a size and age", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runCachePrune(cmd, project, maxBytes, maxAge) }}
	prune.Flags().StringVar(&maxBytes, "max-bytes", "", "keep at most this much (5GiB, 500MB); default: the server's cache.prune.max_bytes")
	prune.Flags().StringVar(&maxAge, "max-age", "", "remove scopes unused for longer (7d, 12h); default: cache.prune.max_age")
	prune.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")

	mirrors := &cobra.Command{Use: "mirrors", Short: "The registry's pull-through cache per upstream", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runMirrors(cmd) }}
	hosts := &cobra.Command{Use: "hosts", Short: "Print containerd hosts.toml and buildkitd.toml snippets to pull through the cache", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runMirrorHosts(cmd) }}
	purge := &cobra.Command{Use: "purge <upstream>", Short: "Remove everything cached from one upstream (asks first; --yes for scripts)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runMirrorPurge(cmd, args[0]) }}
	mirrors.AddCommand(cli(clientFlags(hosts)), cli(clientFlags(purge)))

	for _, c := range []*cobra.Command{usage, clear, prune, mirrors} {
		cache.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(cache)))

	updates := &cobra.Command{
		Use:   "updates [service]",
		Short: "Image auto-update of a service deployed from an image: state, check, apply, skip",
		Long: `A service deployed from an image can follow its tag (Settings → Updates): Kild
checks which digest the tag points to and notifies, stages (pre-pulls) or deploys
new versions, rolling back ones that crash during the soak time.`,
		Example: `  kild updates web
  kild updates check web
  kild updates apply web
  kild updates skip web`,
		Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
		RunE: func(cmd *cobra.Command, args []string) error { return runUpdates(cmd, "", firstArg(args)) },
	}
	for _, a := range []struct{ name, short string }{
		{"check", "Check the followed tag now (auto mode deploys what it finds)"},
		{"apply", "Deploy the newest digest now"},
		{"skip", "Never apply the newest digest automatically"},
	} {
		updates.AddCommand(cli(clientFlags(&cobra.Command{Use: a.name + " [service]", Short: a.short, Args: cobra.MaximumNArgs(1), ValidArgsFunction: completeServices,
			RunE: func(cmd *cobra.Command, args []string) error { return runUpdates(cmd, a.name, firstArg(args)) }})))
	}
	root.AddCommand(cli(clientFlags(updates)))
}

// linkedProject is --project, else the linked directory's project.
func linkedProject(project string) (string, error) {
	if project != "" {
		return project, nil
	}
	l, err := findLink(".")
	if err != nil {
		return "", err
	}
	if l == nil {
		return "", &cliError{What: "No project given", Why: "This directory is not linked, so there is no project to default to.",
			Fix: "Link it, or pass the project id:", Cmd: "kild link\nkild cache --project prj_…", Code: "not_linked"}
	}
	return l.ProjectID, nil
}

func pct(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

func runCacheUsage(cmd *cobra.Command, project string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	q := url.Values{}
	if project != "all" {
		id, err := linkedProject(project)
		if err != nil {
			return err
		}
		q.Set("projectId", id)
	}
	var u cacheUsageView
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/cache/usage", q, nil, &u); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(u)
	}
	t := stdout
	if len(u.Instances) == 0 {
		t.step("cache", gWarn, "No build cache component is running, so every build is cold.")
		t.step("", gNone, "Add one in Settings → Components (bc/local on one node, bc/registry or bc/s3 for several).")
		return nil
	}
	for _, in := range u.Instances {
		g, text := gOK, fmt.Sprintf("%s %s%s%d scopes", in.Name, t.paint(rDim, in.Component), t.dot(), in.Entries)
		if in.Error != "" {
			g, text = gWarn, text+t.dot()+in.Error
		}
		t.step(humanBytes(in.Bytes), g, text)
	}
	for _, p := range u.Projects {
		limit := ""
		if p.MaxBytes > 0 {
			limit = " of " + humanBytes(p.MaxBytes)
		}
		t.printf("\n")
		t.step("", gActive, fmt.Sprintf("%s %s", t.paint(rBold, p.Name), t.paint(rDim, humanBytes(p.Bytes)+limit+t.dot()+pct(p.HitRate)+" hit rate")))
		for _, s := range p.Services {
			facts := []string{pct(s.HitRate) + " cached"}
			if s.Builds > 0 {
				facts = append(facts, fmt.Sprintf("%d builds, avg %s", s.Builds, (time.Duration(s.AvgBuildMs)*time.Millisecond).Round(time.Second)))
			}
			t.step(humanBytes(s.Bytes), gNone, s.Name+t.paint(rDim, t.dot()+strings.Join(facts, t.dot())))
		}
	}
	return nil
}

func runCacheClear(cmd *cobra.Command, arg string) error {
	s, err := resolveService(cmd, arg)
	if err != nil {
		return err
	}
	if s.link == nil {
		return errNotLinked
	}
	if !flagYes {
		if !interactive() {
			return &cliError{What: "Clearing a cache needs confirmation", Why: "The next build of " + s.name + " starts cold, and there is no terminal to ask in.",
				Fix: "Confirm with --yes:", Cmd: "kild cache clear " + s.name + " --yes", Code: "confirmation_required"}
		}
		ok, err := confirm("clear", fmt.Sprintf("Clear the build cache of %s (every branch)? Its next build starts cold.", s.name), false)
		if err != nil {
			return err
		}
		if !ok {
			stderr.step("", gCancel, "Kept the cache")
			return nil
		}
	}
	var out freedView
	body := map[string]string{"projectId": s.link.ProjectID, "serviceId": s.id, "confirm": s.name}
	if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/cache/purge", nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("cache", gOK, fmt.Sprintf("Cleared %s of %s's build cache", humanBytes(out.FreedBytes), s.name))
	for _, e := range out.Errors {
		stderr.step("", gWarn, e)
	}
	return nil
}

func runCachePrune(cmd *cobra.Command, project, maxBytes, maxAge string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	id, err := linkedProject(project)
	if err != nil {
		return err
	}
	body := map[string]any{"projectId": id}
	if maxBytes != "" {
		n, err := parseSize(maxBytes)
		if err != nil {
			return &cliError{What: "Can't read --max-bytes " + maxBytes, Why: err.Error(), Fix: "Use a size such as 5GiB, 500MB or 0 (no limit).", Code: "bad_flag"}
		}
		body["maxBytes"] = n
	}
	if maxAge != "" {
		d, err := parseDays(maxAge)
		if err != nil {
			return &cliError{What: "Can't read --max-age " + maxAge, Why: err.Error(), Fix: "Use a duration such as 7d or 12h.", Code: "bad_flag"}
		}
		body["maxAgeMs"] = d.Milliseconds()
	}
	var out freedView
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/cache/prune", nil, body, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("cache", gOK, fmt.Sprintf("Pruned %d scopes, freed %s", out.RemovedEntries, humanBytes(out.FreedBytes)))
	for _, e := range out.Errors {
		stderr.step("", gWarn, e)
	}
	return nil
}

// parseSize reads 5GiB, 500MB, 1024 (bytes).
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := int64(1)
	for _, u := range []struct {
		suffix string
		n      int64
	}{{"TIB", 1 << 40}, {"GIB", 1 << 30}, {"MIB", 1 << 20}, {"KIB", 1 << 10}, {"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}, {"B", 1}} {
		if strings.HasSuffix(s, u.suffix) {
			s, mult = strings.TrimSpace(strings.TrimSuffix(s, u.suffix)), u.n
			break
		}
	}
	var f float64
	if _, err := fmt.Sscanf(s, "%g", &f); err != nil || f < 0 {
		return 0, fmt.Errorf("%q is not a size", s)
	}
	return int64(f * float64(mult)), nil
}

type mirrorUpstreamView struct {
	Name    string `json:"name"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
	Path    string `json:"path"`
	Images  int    `json:"images"`
	Bytes   int64  `json:"bytes"`
	Stats   struct {
		Hits, Misses, Revalidations, Stale, Errors uint64
		BytesServed, BytesFetched                  int64
		LastError                                  string
	} `json:"stats"`
}

func runMirrors(cmd *cobra.Command) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var v struct {
		Enabled   bool                 `json:"enabled"`
		Registry  string               `json:"registry"`
		Upstreams []mirrorUpstreamView `json:"upstreams"`
		Problems  []string             `json:"problems"`
	}
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/cache/mirrors", nil, nil, &v); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(v)
	}
	t := stdout
	if !v.Enabled {
		t.step("mirror", gWarn, "The pull-through cache is off: set registry.mirror.enabled=true")
	}
	for _, u := range v.Upstreams {
		g := gOK
		if !u.Enabled {
			g = gDone
		}
		hit := 0.0
		if n := u.Stats.Hits + u.Stats.Misses; n > 0 {
			hit = float64(u.Stats.Hits) / float64(n)
		}
		t.step(humanBytes(u.Bytes), g, fmt.Sprintf("%s %s", t.paint(rBold, u.Name), t.paint(rDim, fmt.Sprintf("%d images%s%s hits%s%s served from cache%s%s/%s",
			u.Images, t.dot(), pct(hit), t.dot(), humanBytes(u.Stats.BytesServed), t.dot(), v.Registry, u.Path))))
		if u.Stats.LastError != "" {
			t.step("", gNone, t.paint(rYellow, u.Stats.LastError))
		}
	}
	for _, p := range v.Problems {
		t.step("", gWarn, p)
	}
	return nil
}

func runMirrorHosts(cmd *cobra.Command) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var hs []struct {
		Upstream     string `json:"upstream"`
		HostsToml    string `json:"hostsToml"`
		BuildkitToml string `json:"buildkitToml"`
	}
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/cache/mirrors/hosts", nil, nil, &hs); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(hs)
	}
	for _, h := range hs {
		stdout.printf("# /etc/containerd/certs.d/%s/hosts.toml\n%s\n", h.Upstream, h.HostsToml)
	}
	stdout.printf("# buildkitd.toml\n")
	for _, h := range hs {
		stdout.printf("%s\n", h.BuildkitToml)
	}
	return nil
}

func runMirrorPurge(cmd *cobra.Command, upstream string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	if !flagYes {
		if !interactive() {
			return &cliError{What: "Emptying a cache needs confirmation", Why: "Pulls of " + upstream + " images then go upstream again and count against its rate limit.",
				Fix: "Confirm with --yes:", Cmd: "kild cache mirrors purge " + upstream + " --yes", Code: "confirmation_required"}
		}
		ok, err := confirm("purge", "Remove every image cached from "+upstream+"?", false)
		if err != nil || !ok {
			if err == nil {
				stderr.step("", gCancel, "Kept the cache")
			}
			return err
		}
	}
	var out struct {
		Removed    int   `json:"removed"`
		FreedBytes int64 `json:"freedBytes"`
	}
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/cache/mirrors/"+url.PathEscape(upstream)+"/purge", nil, map[string]string{"confirm": upstream}, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("mirror", gOK, fmt.Sprintf("Removed %d images of %s, freed %s", out.Removed, upstream, humanBytes(out.FreedBytes)))
	return nil
}

type updateStateView struct {
	Image        string    `json:"image"`
	Mode         string    `json:"mode"`
	Status       string    `json:"status"`
	Current      string    `json:"current"`
	Latest       string    `json:"latest"`
	DeploymentID string    `json:"deploymentId"`
	CheckedAt    time.Time `json:"checkedAt"`
	NextCheck    time.Time `json:"nextCheck"`
	Error        string    `json:"error"`
	History      []struct {
		At      time.Time `json:"at"`
		Action  string    `json:"action"`
		Message string    `json:"message"`
	} `json:"history"`
}

func shortDigest(d string) string {
	if _, h, ok := strings.Cut(d, ":"); ok && len(h) > 12 {
		return h[:12]
	}
	return d
}

func runUpdates(cmd *cobra.Command, action, arg string) error {
	s, err := resolveService(cmd, arg)
	if err != nil {
		return err
	}
	method, path := http.MethodGet, "/v1/resources/"+url.PathEscape(s.id)+"/image-update"
	if action != "" {
		method, path = http.MethodPost, path+"/"+action
	}
	var st *updateStateView
	if err := s.c.do(cmd.Context(), method, path, nil, nil, &st); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(st)
	}
	t := stdout
	if st == nil {
		t.step("updates", gInfo, s.name+" has not been checked yet. Turn on Settings → Updates, or run: kild updates check "+s.name)
		return nil
	}
	g := map[string]glyph{"up-to-date": gOK, "available": gActive, "staged": gActive, "deploying": gActive, "soaking": gActive, "failed": gFail, "rolled-back": gWarn, "error": gWarn}[st.Status]
	t.step(st.Status, g, fmt.Sprintf("%s %s", t.paint(rBold, st.Image), t.paint(rDim, "mode "+st.Mode+t.dot()+"running "+shortDigest(st.Current)+ifStr(st.Latest != st.Current, t.dot()+"newest "+shortDigest(st.Latest), ""))))
	if st.Error != "" {
		t.step("", gNone, t.paint(rYellow, st.Error))
	}
	if !st.CheckedAt.IsZero() {
		t.step("", gNone, t.paint(rDim, "checked "+ago(st.CheckedAt)+ifStr(!st.NextCheck.IsZero(), t.dot()+"next "+until(st.NextCheck, time.Now()), "")))
	}
	for i, h := range st.History {
		if i == 5 {
			break
		}
		t.step(ago(h.At), gDone, h.Message)
	}
	return nil
}
