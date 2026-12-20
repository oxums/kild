package main

// kild cache tools, kild cache env <tool>, kild cacheprog: remote caches for
// build tools (D206, core/api/ops_toolcache.go, core/toolcache).

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/toolcache/cacheprog"
)

type toolCacheView struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Enabled    bool    `json:"enabled"`
	InBuilds   bool    `json:"inBuilds"`
	SavesTime  bool    `json:"savesTime"`
	Bytes      int64   `json:"bytes"`
	Entries    int64   `json:"entries"`
	LastUsedMs int64   `json:"lastUsedMs"`
	Hits       int64   `json:"hits"`
	Misses     int64   `json:"misses"`
	HitRate    float64 `json:"hitRate"`
	SavedMs    int64   `json:"savedMs"`
	QuotaHitAt int64   `json:"quotaHitAt"`
	URL        string  `json:"url"`
}

type toolCachesView struct {
	Enabled    bool            `json:"enabled"`
	Available  bool            `json:"available"`
	Reason     string          `json:"reason"`
	Component  string          `json:"component"`
	Bytes      int64           `json:"bytes"`
	QuotaBytes int64           `json:"quotaBytes"`
	Tools      []toolCacheView `json:"tools"`
}

type toolSetup struct {
	Tool  string            `json:"tool"`
	Name  string            `json:"name"`
	URL   string            `json:"url"`
	Vars  map[string]string `json:"vars"`
	Files []struct {
		ID, Path, Content string
	} `json:"files"`
	Notes []string `json:"notes"`
}

type toolTokenView struct {
	Token     string      `json:"token"`
	ExpiresAt time.Time   `json:"expiresAt"`
	Read      []string    `json:"read"`
	Write     string      `json:"write"`
	Setups    []toolSetup `json:"setups"`
}

var toolIDs = []string{"turbo", "nx", "bazel", "gradle", "maven", "ccache", "sccache", "go"}

func init() {
	var cache *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "cache" {
			cache = c
		}
	}
	if cache == nil {
		return
	}
	var project string
	tools := &cobra.Command{Use: "tools", Short: "Tool caches (Turborepo, Nx, Bazel, Gradle, Maven, ccache, sccache, Go): size and hit rate per tool", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runToolCaches(cmd, project) }}
	tools.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")

	var shell, ttl string
	var writeShared, readOnly bool
	env := &cobra.Command{Use: "env <tool>", Short: "Print the settings that point a build tool at Kild's cache, for CI or your machine",
		Long: `Prints the environment variables (or the settings file) that make a build tool use
this project's tool cache, with a fresh token. By default the token reads your own
scope, then the shared one builds write, and writes only your own, so nothing you
build locally changes what Kild's builds read. --write-shared (deploy rights) makes a
token for a trusted CI runner of the default branch.`,
		Example: `  eval "$(kild cache env turbo)"            # bash, zsh
  kild cache env go --shell powershell | iex # PowerShell
  kild cache env bazel >> .bazelrc
  kild cache env gradle > ~/.gradle/init.d/kild-cache.gradle`,
		Args: cobra.ExactArgs(1), ValidArgs: toolIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runToolEnv(cmd, project, args[0], shell, ttl, writeShared, readOnly)
		}}
	env.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	env.Flags().StringVar(&shell, "shell", "", "sh, fish, powershell or cmd (default: from the environment)")
	env.Flags().StringVar(&ttl, "ttl", "", "token lifetime, e.g. 12h or 7d (default: the server's toolcache.token.lifetime)")
	env.Flags().BoolVar(&writeShared, "write-shared", false, "write the shared cache builds read (a trusted CI runner; needs deploy rights)")
	env.Flags().BoolVar(&readOnly, "read-only", false, "read only, upload nothing")

	clearCmd := &cobra.Command{Use: "clear-tool <tool>", Short: "Clear one tool's cache in the project (asks first; --yes for scripts)", Args: cobra.ExactArgs(1), ValidArgs: toolIDs,
		RunE: func(cmd *cobra.Command, args []string) error { return runToolClear(cmd, project, args[0]) }}
	clearCmd.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")

	for _, c := range []*cobra.Command{tools, env, clearCmd} {
		cache.AddCommand(cli(clientFlags(c)))
	}

	var dir string
	prog := &cobra.Command{Use: "cacheprog", Short: "GOCACHEPROG helper: Go's build cache on Kild's tool cache (set by `kild cache env go`)",
		Long: `Run by the go command (Go 1.24+) when GOCACHEPROG="kild cacheprog". It keeps the Go
build cache in a local directory and shares it through Kild's tool cache, using
KILD_CACHE_URL and KILD_CACHE_TOKEN (from kild cache env go). Without them, or when
Kild cannot be reached, it is a plain local cache.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if dir == "" {
				dir = os.Getenv("KILD_CACHEPROG_DIR")
			}
			if dir == "" {
				base, err := os.UserCacheDir()
				if err != nil {
					return &cliError{What: "No cache directory", Why: err.Error(), Fix: "Set KILD_CACHEPROG_DIR to a writable directory.", Code: "no_cache_dir"}
				}
				dir = filepath.Join(base, "kild", "gocache")
			}
			p := &cacheprog.Prog{Dir: dir, URL: os.Getenv("KILD_CACHE_URL"), Token: os.Getenv("KILD_CACHE_TOKEN"), Log: os.Stderr}
			return p.Run(cmd.Context(), os.Stdin, os.Stdout)
		}}
	prog.Flags().StringVar(&dir, "dir", "", "local cache directory (default: KILD_CACHEPROG_DIR, else the user cache directory's kild/gocache)")
	root.AddCommand(prog)
}

func runToolCaches(cmd *cobra.Command, project string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	id, err := linkedProject(project)
	if err != nil {
		return err
	}
	var v toolCachesView
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/projects/"+url.PathEscape(id)+"/tool-caches", nil, nil, &v); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(v)
	}
	t := stdout
	switch {
	case !v.Enabled:
		t.step("tools", gWarn, "Tool caches are off for this project (toolcache.enabled).")
		return nil
	case !v.Available:
		t.step("tools", gWarn, "Tool caches are unavailable: "+v.Reason)
		return nil
	}
	quota := ""
	if v.QuotaBytes > 0 {
		quota = " of " + humanBytes(v.QuotaBytes)
	}
	t.step(humanBytes(v.Bytes), gOK, "Tool caches in "+v.Component+t.paint(rDim, quota))
	rows := [][]string{}
	for _, x := range v.Tools {
		state := "on"
		if !x.Enabled {
			state = "off"
		}
		hits := "-"
		if x.Hits+x.Misses > 0 {
			hits = fmt.Sprintf("%s of %d", pct(x.HitRate), x.Hits+x.Misses)
		}
		saved := ""
		if x.SavedMs > 0 {
			saved = (time.Duration(x.SavedMs) * time.Millisecond).Round(time.Second).String()
		}
		last := ""
		if x.LastUsedMs > 0 {
			last = time.UnixMilli(x.LastUsedMs).Format("2006-01-02 15:04")
		}
		rows = append(rows, []string{x.Name, state, humanBytes(x.Bytes), fmt.Sprint(x.Entries), hits, saved, last})
	}
	table(t, []string{"TOOL", "STATE", "SIZE", "ENTRIES", "HITS", "SAVED", "LAST USE"}, rows)
	return nil
}

func shellLine(shell, k, v string) string {
	switch shell {
	case "powershell":
		return fmt.Sprintf("$env:%s = '%s'", k, strings.ReplaceAll(v, "'", "''"))
	case "fish":
		return fmt.Sprintf("set -gx %s '%s'", k, strings.ReplaceAll(v, "'", `\'`))
	case "cmd":
		return fmt.Sprintf("set \"%s=%s\"", k, v)
	}
	return fmt.Sprintf("export %s='%s'", k, strings.ReplaceAll(v, "'", `'\''`))
}

func runToolEnv(cmd *cobra.Command, project, tool, shell, ttl string, writeShared, readOnly bool) error {
	known := false
	for _, t := range toolIDs {
		known = known || t == tool
	}
	if !known {
		return &cliError{What: "Unknown tool " + tool, Why: "Kild's tool caches serve " + strings.Join(toolIDs, ", ") + ".", Fix: "Pick one of them:", Cmd: "kild cache env turbo", Code: "bad_arg"}
	}
	detected := shell == ""
	if detected {
		shell = detectShell() // cli_completion.go
	}
	switch shell {
	case "fish", "powershell", "cmd":
	case "pwsh":
		shell = "powershell"
	case "", "sh", "bash", "zsh":
		shell = "sh"
	default:
		if !detected {
			return &cliError{What: "Unknown shell " + shell, Why: "--shell takes sh, fish, powershell or cmd.", Fix: "Pick one, or leave it out to detect it.", Code: "bad_flag"}
		}
		shell = "sh" // dash, ksh and the like take export lines
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	id, err := linkedProject(project)
	if err != nil {
		return err
	}
	body := map[string]any{"projectId": id, "tools": []string{tool}, "writeShared": writeShared, "readOnly": readOnly}
	if ttl != "" {
		d, err := parseDays(ttl)
		if err != nil {
			return &cliError{What: "Can't read --ttl " + ttl, Why: err.Error(), Fix: "Use a duration such as 12h or 7d.", Code: "bad_flag"}
		}
		body["ttlMs"] = d.Milliseconds()
	}
	var tok toolTokenView
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/cache/token", nil, body, &tok); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(tok)
	}
	if len(tok.Setups) == 0 {
		return &cliError{What: "No settings came back for " + tool, Why: "The server did not return this tool's settings.", Fix: "Update the server and the CLI to the same version.", Code: "no_setup"}
	}
	st := tok.Setups[0]
	comment := "#"
	if shell == "cmd" {
		comment = "REM"
	}
	w := os.Stdout
	_, _ = fmt.Fprintf(w, "%s %s cache of project %s: reads %s, writes %s, until %s\n", comment, st.Name, id, strings.Join(tok.Read, " then "), firstNonEmptyStr(tok.Write, "nothing"), tok.ExpiresAt.Local().Format("2006-01-02 15:04"))
	keys := make([]string, 0, len(st.Vars))
	for k := range st.Vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintln(w, shellLine(shell, k, st.Vars[k]))
	}
	for _, f := range st.Files {
		if len(st.Vars) > 0 || len(st.Files) > 1 {
			_, _ = fmt.Fprintf(w, "%s --- %s ---\n", comment, f.Path)
		} else {
			_, _ = fmt.Fprintf(w, "%s goes in %s\n", comment, f.Path)
		}
		_, _ = fmt.Fprint(w, f.Content)
	}
	for _, n := range st.Notes {
		stderr.step("", gNone, n)
	}
	return nil
}

func firstNonEmptyStr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func runToolClear(cmd *cobra.Command, project, tool string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	id, err := linkedProject(project)
	if err != nil {
		return err
	}
	if err := confirmDanger("clear the "+tool+" cache of this project (every scope); its next builds are cold", tool, "kild cache clear-tool "+tool); err != nil {
		return err
	}
	var out freedView
	q := url.Values{"confirm": {tool}}
	if err := c.do(cmd.Context(), http.MethodDelete, "/v1/projects/"+url.PathEscape(id)+"/tool-caches/"+url.PathEscape(tool), q, nil, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("cache", gOK, fmt.Sprintf("Cleared %s of the %s cache (%d entries)", humanBytes(out.FreedBytes), tool, out.RemovedEntries))
	return nil
}
