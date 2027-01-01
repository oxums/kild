package main

// kild cache tools, kild cache env <tool>, kild cache run <tool>, kild cacheprog: caches
// for build tools (D206, D470, core/api/ops_toolcache.go, core/toolcache).

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/toolcache"
	"github.com/lu2000luk/kild/core/toolcache/cacheprog"
	"github.com/lu2000luk/kild/core/toolcache/folders"
)

type toolCacheView struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Group         string   `json:"group"`
	Keeps         string   `json:"keeps"`
	Remote        bool     `json:"remote"`
	Folders       []string `json:"folders"`
	Enabled       bool     `json:"enabled"`
	InBuilds      bool     `json:"inBuilds"`
	SavesTime     bool     `json:"savesTime"`
	Bytes         int64    `json:"bytes"`
	Entries       int64    `json:"entries"`
	SharedBytes   int64    `json:"sharedBytes"`
	SharedEntries int64    `json:"sharedEntries"`
	LastUsedMs    int64    `json:"lastUsedMs"`
	Hits          int64    `json:"hits"`
	Misses        int64    `json:"misses"`
	HitRate       float64  `json:"hitRate"`
	SavedMs       int64    `json:"savedMs"`
	QuotaHitAt    int64    `json:"quotaHitAt"`
	URL           string   `json:"url"`
}

type toolCachesView struct {
	Enabled          bool            `json:"enabled"`
	Available        bool            `json:"available"`
	Reason           string          `json:"reason"`
	Component        string          `json:"component"`
	Bytes            int64           `json:"bytes"`
	QuotaBytes       int64           `json:"quotaBytes"`
	Sharing          bool            `json:"sharing"`
	SharingOff       string          `json:"sharingOff,omitempty"`
	SharedBytes      int64           `json:"sharedBytes"`
	SharedQuotaBytes int64           `json:"sharedQuotaBytes"`
	Tools            []toolCacheView `json:"tools"`
}

type toolSetup struct {
	Tool  string            `json:"tool"`
	Name  string            `json:"name"`
	URL   string            `json:"url"`
	Vars  map[string]string `json:"vars"`
	Files []struct {
		ID, Path, Content string
	} `json:"files"`
	Notes      []string `json:"notes"`
	Dockerfile string   `json:"dockerfile,omitempty"`
	Command    string   `json:"command,omitempty"`
}

type toolTokenView struct {
	Token     string      `json:"token"`
	ExpiresAt time.Time   `json:"expiresAt"`
	Read      []string    `json:"read"`
	Write     string      `json:"write"`
	Setups    []toolSetup `json:"setups"`
	Folders   struct {
		MaxBytes, MaxFiles, RefreshMs, FillTimeoutMs, KeepTimeoutMs int64
	} `json:"folders"`
}

var toolIDs = toolcache.IDs()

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
	var all bool
	tools := &cobra.Command{Use: "tools", Short: "Tool caches (Turborepo, npm, Cargo, Gradle…): size and hit rate per tool this project uses", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runToolCaches(cmd, project, all) }}
	tools.Flags().BoolVar(&all, "all", false, "also the tools this project has not used")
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

	var in string
	run := &cobra.Command{Use: "run <tool>[,<tool>] -- <command>", Short: "Fill a build tool's cache folders, run the command, and keep them, for CI or your machine",
		Long: `For tools without a remote cache of their own (npm, Cargo, pip, Hex and others). Before
the command their cache folders are filled from this project's tool cache, where they are
empty; after it they are kept under a key of the lockfiles. It exits with the command's
code. When Kild cannot be reached the command runs all the same, without the cache.

The folder is where the tool's own variable says (CARGO_HOME, npm_config_cache and so on),
else where the tool has it by default; --path names another one. With --write-shared all
that the tool has in them on this machine is stored where builds read it, also what came
from other work: use it on a CI runner. Compiled dependencies (Cargo, Mix, rebar3) are
kept for a folder of the same name on a machine with the same system.`,
		Example: `  kild cache run npm -- npm ci
  kild cache run cargo,npm --write-shared -- make build   # a trusted CI runner`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if at := cmd.ArgsLenAtDash(); at != 1 || len(args) < 2 {
				return &cliError{What: "No command to run", Why: "The tools come before --, the command after it.", Fix: "For example:", Cmd: "kild cache run npm -- npm ci", Code: "bad_arg"}
			}
			return runToolRun(cmd, project, strings.Split(args[0], ","), in, args[1:], writeShared, readOnly)
		}}
	run.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")
	run.Flags().StringVar(&in, "path", "", "the tool's cache folder, when it is not where the tool has it by default")
	run.Flags().BoolVar(&writeShared, "write-shared", false, "write the shared cache builds read (a trusted CI runner; needs deploy rights)")
	run.Flags().BoolVar(&readOnly, "read-only", false, "only fill the folders, keep nothing")

	var shared bool
	clearCmd := &cobra.Command{Use: "clear-tool <tool>", Short: "Clear one tool's cache in the project (asks first; --yes for scripts)", Args: cobra.ExactArgs(1), ValidArgs: toolIDs,
		RunE: func(cmd *cobra.Command, args []string) error { return runToolClear(cmd, project, args[0], shared) }}
	clearCmd.Flags().BoolVar(&shared, "shared", false, "clear what the workspace's projects share of the tool instead (needs to manage the workspace)")
	clearCmd.Flags().StringVar(&project, "project", "", "project id (default: the linked project)")

	for _, c := range []*cobra.Command{tools, env, run, clearCmd} {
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

func runToolCaches(cmd *cobra.Command, project string, all bool) error {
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
	switch {
	case !v.Sharing && v.SharingOff != "":
		t.step("shared", gNone, "Nothing: sharing is off for the "+v.SharingOff+" (cache.share_projects).")
	case v.Sharing:
		quota = ""
		if v.SharedQuotaBytes > 0 {
			quota = " of " + humanBytes(v.SharedQuotaBytes)
		}
		t.step("shared", gOK, humanBytes(v.SharedBytes)+t.paint(rDim, quota)+" with the other projects of the workspace")
	}
	rows, unused := [][]string{}, 0
	for _, x := range v.Tools {
		if !all && x.Hits+x.Misses+x.Bytes+x.LastUsedMs == 0 {
			unused++
			continue
		}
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
		rows = append(rows, []string{x.Name, state, humanBytes(x.Bytes), humanBytes(x.SharedBytes), hits, saved, last})
	}
	if len(rows) > 0 {
		table(t, []string{"TOOL", "STATE", "SIZE", "SHARED", "HITS", "SAVED", "LAST USE"}, rows)
	}
	if unused > 0 {
		t.note("", fmt.Sprintf("%s not used yet: kild cache tools --all", plural(unused, "tool")))
	}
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
	if len(st.Vars)+len(st.Files) == 0 {
		return &cliError{What: st.Name + " has no remote cache to point at Kild", Why: "Its cache folder is kept instead.", Fix: "Run the command through Kild:", Cmd: st.Command, Code: "no_remote_cache"}
	}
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

// runToolRun runs args between filling and keeping the folders of tools. No trouble with
// the cache keeps the command from running.
func runToolRun(cmd *cobra.Command, project string, tools []string, at string, args []string, writeShared, readOnly bool) error {
	for _, id := range tools {
		t, ok := folders.Lookup(id)
		if !ok {
			var ids []string
			for _, t := range folders.Tools {
				ids = append(ids, t.ID)
			}
			why, fix, run := "It has a remote cache of its own.", "Point it at Kild instead:", "kild cache env "+id
			if _, ok := toolcache.Lookup(id); !ok {
				why, fix, run = "Kild does not know it.", "Use one of "+strings.Join(ids, ", ")+":", "kild cache run npm -- npm ci"
			}
			return &cliError{What: "No cache folder of " + id, Why: why, Fix: fix, Cmd: run, Code: "bad_arg"}
		}
		if at != "" && (len(tools) > 1 || len(t.Folders) == 0) {
			return &cliError{What: "--path is for one tool", Why: "Each tool has a folder of its own.", Fix: "Name one tool, or leave --path out.", Code: "bad_flag"}
		}
	}
	o, tok, err := openToolRun(cmd, project, tools, writeShared, readOnly)
	if err != nil {
		stderr.step("cache", gWarn, "Running without the cache: "+err.Error())
		return runCommand(args, os.Environ())
	}
	o.At = at
	timed := func(ms int64, do func(context.Context)) {
		ctx, cancel := context.WithTimeout(cmd.Context(), time.Duration(ms)*time.Millisecond)
		defer cancel()
		do(ctx)
	}
	timed(tok.Folders.FillTimeoutMs, o.Fill)
	if err := cmd.Context().Err(); err != nil {
		return err
	}
	if err := runCommand(args, append(os.Environ(), o.Vars()...)); err != nil {
		return err // what a failed command left is not kept
	}
	if tok.Write != "" {
		timed(tok.Folders.KeepTimeoutMs, o.Keep)
	}
	return nil
}

func openToolRun(cmd *cobra.Command, project string, tools []string, writeShared, readOnly bool) (*folders.Outside, *toolTokenView, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, nil, err
	}
	id, err := linkedProject(project)
	if err != nil {
		return nil, nil, err
	}
	var tok toolTokenView
	if err := c.do(cmd.Context(), http.MethodPost, "/v1/cache/token", nil, map[string]any{"projectId": id, "tools": tools, "writeShared": writeShared, "readOnly": readOnly}, &tok); err != nil {
		return nil, nil, err
	}
	if len(tok.Setups) == 0 || tok.Folders.MaxBytes == 0 {
		return nil, nil, &cliError{What: "The server keeps no cache folders", Why: "It is older than this kild.", Fix: "Update the server and the CLI to the same version.", Code: "old_server"}
	}
	dir, err := os.Getwd()
	if err != nil {
		return nil, nil, err
	}
	first := tok.Setups[0]
	return &folders.Outside{Client: folders.Client{Base: strings.TrimSuffix(first.URL, first.Tool), Token: tok.Token}, Tools: tools, Dir: dir,
		Limits:  folders.Limits{Bytes: uint64(tok.Folders.MaxBytes), Files: uint64(tok.Folders.MaxFiles)}, //nolint:gosec // settings, never below 0
		Refresh: time.Duration(tok.Folders.RefreshMs) * time.Millisecond,
		Log: func(text string, bad bool) {
			g := gInfo
			if bad {
				g = gWarn
			}
			stderr.step("cache", g, text)
		}}, &tok, nil
}

func runToolClear(cmd *cobra.Command, project, tool string, shared bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	id, err := linkedProject(project)
	if err != nil {
		return err
	}
	what, again := "of this project (every scope); its next builds are cold", ""
	if shared {
		what, again = "that all projects of the workspace share; their next builds are cold", " --shared"
	}
	if err := confirmDanger("clear the "+tool+" cache "+what, tool, "kild cache clear-tool "+tool+again); err != nil {
		return err
	}
	var out freedView
	q := url.Values{"confirm": {tool}}
	if shared {
		q.Set("shared", "true")
	}
	if err := c.do(cmd.Context(), http.MethodDelete, "/v1/projects/"+url.PathEscape(id)+"/tool-caches/"+url.PathEscape(tool), q, nil, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stderr.step("cache", gOK, fmt.Sprintf("Cleared %s of the %s cache (%d entries)", humanBytes(out.FreedBytes), tool, out.RemovedEntries))
	return nil
}
