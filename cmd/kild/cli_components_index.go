package main

// kild components browse|install|update|pin|unpin|uninstall|cancel|refresh: the
// component index (D362), and kild components index init|check|build|key-change:
// keeping an index of your own.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/core/component/index"
	"github.com/lu2000luk/kild/core/webhooks/outbound"
	indexrepo "github.com/lu2000luk/kild/index"
)

func init() {
	var comps *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "components" {
			comps = c
		}
	}
	if comps == nil {
		panic("cli_components_index: the components command is missing")
	}

	var from string
	var f struct{ kind, publisher, tier string }
	var installed, updates bool
	browse := &cobra.Command{
		Use:   "browse [words or id]",
		Short: "Find components others publish, in the component index",
		Long: `Lists the component index: what others publish for Kild, checked against this
server. With an id (e/hello) it shows that component: what it asks for, its
versions and what changed. Nothing is downloaded or installed.`,
		Example: "  kild components browse\n  kild components browse proxy --kind egress\n  kild components browse --updates\n  kild components browse e/hello",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && strings.Contains(args[0], "/") {
				return runIndexShow(cmd, args[0], from)
			}
			return runIndexBrowse(cmd, strings.Join(args, " "), func(i index.Item) bool {
				return (f.kind == "" || i.Kind == f.kind || strings.HasPrefix(i.ID, f.kind+"/")) && (f.tier == "" || string(i.Tier) == f.tier) &&
					(f.publisher == "" || strings.EqualFold(i.Publisher, f.publisher)) && (!installed || i.Installed != nil) && (!updates || i.Update) && (from == "" || i.Index == from)
			})
		},
	}
	browse.Flags().StringVar(&f.kind, "kind", "", "only this kind, e.g. egress")
	browse.Flags().StringVar(&f.publisher, "publisher", "", "only this publisher")
	browse.Flags().StringVar(&f.tier, "tier", "", "only official, verified or community")
	browse.Flags().BoolVar(&installed, "installed", false, "only what is installed")
	browse.Flags().BoolVar(&updates, "updates", false, "only what has an update")

	var stale bool
	install := &cobra.Command{
		Use:   "install <id>[@version]",
		Short: "Install a component from the index, after showing what it asks for",
		Long: `Shows the publisher and the permissions, asks, then installs. The package's
checksum and signature are checked before anything of it runs. With a version you
can also go back to an older one; it is then pinned.`,
		Example: "  kild components install e/hello\n  kild components install e/hello@1.2.0\n  kild components install e/hello --index my-index --yes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			id, version, _ := strings.Cut(args[0], "@")
			return runIndexInstall(cmd.Context(), c, id, version, from, stale)
		},
	}
	update := &cobra.Command{
		Use:   "update [id...]",
		Short: "Update components from the index: the named ones, or all that ask for nothing new",
		Long: `Without an id, every component with an update that asks for no new permission is
updated; the others are listed for you to look at. If an updated component does not
start, Kild goes back to the version before.`,
		Example: "  kild components update\n  kild components update e/hello",
		RunE:    func(cmd *cobra.Command, args []string) error { return runIndexUpdate(cmd, args, stale) },
	}
	for _, c := range []*cobra.Command{install, update} {
		c.Flags().BoolVar(&stale, "accept-stale", false, "go on although the index expired and may be frozen")
	}
	for _, c := range []*cobra.Command{browse, install} {
		c.Flags().StringVar(&from, "index", "", "the index to use, when several offer the id")
	}
	refresh := &cobra.Command{Use: "refresh", Short: "Read the component indexes again now", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return runIndexRefresh(cmd) }}
	pin := func(use, short string, on bool) *cobra.Command {
		return &cobra.Command{Use: use + " <id>", Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodPut, indexPath(args[0])+"/pin", nil, map[string]bool{"pinned": on}, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, use+"ned")
			return nil
		}}
	}
	cancel := &cobra.Command{Use: "cancel <id>", Short: "Cancel a download from the index", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			if err := c.do(cmd.Context(), http.MethodDelete, indexPath(args[0])+"/install", nil, nil, nil); err != nil {
				return err
			}
			stdout.step(args[0], gOK, "canceled; nothing was changed")
			return nil
		}}
	uninstall := &cobra.Command{Use: "uninstall <id>", Short: "Remove a component that was installed from the index", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(cmd, true)
			if err != nil {
				return err
			}
			var d index.Detail
			if err := c.do(cmd.Context(), http.MethodGet, indexPath(args[0]), nil, nil, &d); err != nil {
				return err
			}
			if d.Installed == nil {
				return &cliError{What: args[0] + " was not installed from the index", Fix: "See what is:", Cmd: "kild components browse --installed", Code: "not_installed"}
			}
			return runPackageRemove(cmd, d.Installed.File)
		}}
	for _, c := range []*cobra.Command{browse, install, update, refresh, uninstall, cancel,
		pin("pin", "Keep a component on its version: no automatic updates", true), pin("unpin", "Let automatic updates move a component again", false)} {
		comps.AddCommand(cli(clientFlags(c)))
	}
	comps.AddCommand(indexRepoCommand())
}

func indexPath(id string) string { return "/v1/component-index/" + id }

func fetchIndex(cmd *cobra.Command, c *apiClient, method, path string) (index.List, error) {
	var l index.List
	err := c.do(cmd.Context(), method, path, nil, nil, &l)
	return l, err
}

func printSources(l index.List) {
	if l.Error != "" {
		stdout.step("indexes", gFail, l.Error)
	}
	for _, s := range l.Sources {
		name := cmp.Or(s.Name, map[bool]string{true: "official"}[s.Official], s.Location)
		age := ""
		if s.CheckedAt != nil {
			age = stdout.dot() + "checked " + ago(*s.CheckedAt)
		}
		switch {
		case s.State == index.StateNotReady:
			stdout.step(name, gInfo, "Kild's own index is not published yet. Add another one: kild config set component.index.urls \"https://example.com/index.json RW…\"")
		case s.State == index.StateFrozen:
			stdout.step(name, gWarn, fmt.Sprintf("expired on %s and was not renewed, so new versions and warnings may be missing. Check component.index.urls and this server's clock%s", s.Expires.Format("2 Jan 2006"), age))
		case s.State == index.StateEmpty && s.Error == "":
			stdout.step(name, gInfo, "not read yet: kild components refresh")
		case s.Error == "":
			stdout.note(name, fmt.Sprintf("%s, number %d", plural(s.Components, "component"), s.Version)+age)
		}
		if s.Error != "" {
			stdout.step(name, map[bool]glyph{true: gFail, false: gWarn}[s.Refused], "the last check failed: "+s.Error+age)
		}
	}
}

func runIndexBrowse(cmd *cobra.Command, words string, want func(index.Item) bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	l, err := fetchIndex(cmd, c, http.MethodGet, "/v1/component-index")
	if err != nil {
		return err
	}
	items := []index.Item{}
	for _, i := range l.Items {
		text := strings.ToLower(strings.Join(append([]string{i.ID, i.Name, i.Summary, i.Publisher, i.Kind}, i.Tags...), " "))
		ok := want(i)
		for _, w := range strings.Fields(strings.ToLower(words)) {
			ok = ok && strings.Contains(text, w)
		}
		if ok {
			items = append(items, i)
		}
	}
	if flagJSON {
		l.Items = items
		return printJSON(l)
	}
	printSources(l)
	if len(items) == 0 {
		if len(l.Items) > 0 {
			stdout.step("components", gInfo, fmt.Sprintf("none of the %d match. Try fewer words, or kild components browse", len(l.Items)))
		}
		return nil
	}
	rows := make([][]string, len(items))
	for n, i := range items {
		rows[n] = []string{i.ID, i.Name, i.Kind, i.Publisher, string(i.Tier), itemState(i) + itemDoubt(i)}
	}
	table(stdout, []string{"id", "name", "kind", "publisher", "trust", ""}, rows)
	return nil
}

// itemDoubt is what a card in the dashboard warns of.
func itemDoubt(i index.Item) string {
	switch {
	case i.NotKild:
		return " (not from Kild)"
	case i.Lookalike != "":
		return " (looks like " + i.Lookalike + ")"
	}
	return ""
}

func itemState(i index.Item) string {
	switch {
	case i.Builtin:
		return "built in"
	case i.Installed != nil && i.Installed.Revoked != nil:
		return i.Installed.Version + ", withdrawn"
	case i.Installed != nil && i.Installed.Error != "":
		return i.Installed.Version + ", not loaded"
	case i.Update && len(i.Latest.New) > 0:
		return i.Installed.Version + " → " + i.Latest.Version + ", asks for more"
	case i.Update:
		return i.Installed.Version + " → " + i.Latest.Version
	case i.Installed != nil && i.Installed.Pinned:
		return i.Installed.Version + ", pinned"
	case i.Installed != nil:
		return i.Installed.Version + ", installed"
	case i.Latest != nil && i.Latest.Blocked != "":
		return i.Latest.BlockedTag
	case i.Latest != nil:
		return i.Latest.Version
	}
	return ""
}

func getIndexDetail(ctx context.Context, c *apiClient, id, from string) (index.Detail, error) {
	var d index.Detail
	q := url.Values{}
	if from != "" {
		q.Set("index", from)
	}
	err := c.do(ctx, http.MethodGet, indexPath(id), q, nil, &d)
	return d, err
}

func runIndexShow(cmd *cobra.Command, id, from string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	d, err := getIndexDetail(cmd.Context(), c, id, from)
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(d)
	}
	printIndexHead(d.Item)
	if r := installedRevocation(d.Item); r != nil {
		stdout.step("withdrawn", gFail, fmt.Sprintf("%s was withdrawn: %s", d.Installed.Version, r.Reason))
	}
	if d.Latest != nil {
		printPermissions(d.Latest.Permissions, d.Latest.Needs, sandboxed(d.Latest))
	}
	if d.Readme != "" {
		stdout.note("", "")
		for _, l := range strings.Split(d.Readme, "\n") {
			stdout.note("", l)
		}
	}
	rows := [][]string{}
	for _, v := range d.Versions {
		state := cmp.Or(v.BlockedTag, map[bool]string{true: "installed"}[v.Installed], map[bool]string{true: "asks for more"}[len(v.New) > 0])
		changes, _, _ := strings.Cut(v.Changes, "\n")
		rows = append(rows, []string{v.Version, v.Published.Format("2 Jan 2006"), state, changes})
	}
	table(stdout, []string{"version", "published", "", "changes"}, rows)
	return nil
}

func installedRevocation(i index.Item) *index.Revocation {
	if i.Installed == nil {
		return nil
	}
	return i.Installed.Revoked
}

func printIndexHead(i index.Item) {
	trust := map[string]string{"official": "Kild's own", "verified": "the index vouches for this publisher", "community": "not signed: nobody vouches for this publisher"}[string(i.Tier)]
	stdout.step(i.ID, gInfo, i.Name+stdout.dot()+i.Summary)
	stdout.note("publisher", i.Publisher+stdout.dot()+trust+stdout.dot()+"index "+i.Index)
	if i.NotKild {
		stdout.step("careful", gWarn, fmt.Sprintf("this is not from Kild, whatever its name says. It is by %s, from the index %s", strconv.Quote(i.Publisher), i.Index))
	}
	if i.Lookalike != "" {
		stdout.step("careful", gWarn, fmt.Sprintf("its name looks like %s. Make sure this is the one you want", i.Lookalike))
	}
	if i.Source != "" {
		stdout.note("source", i.Source)
	}
}

// permissionText says what a permission means in plain words; the dashboard uses the same ones.
func permissionText(name string, write bool, values []string) string {
	list := strings.Join(values, ", ")
	only := func(any, some string) string {
		if list == "" {
			return any
		}
		return some + " " + list
	}
	switch name {
	case index.LeavesSandbox:
		return "leave the sandbox: your version is WebAssembly, which Kild holds to its list. This one is a program with the rights of the Kild server"
	case "root":
		return only("control this whole server", "control this whole server. It names:")
	case "files":
		if write {
			return only("read and change files outside its own folder", "read and change files outside its own folder. It names:")
		}
		return only("read files outside its own folder", "read files outside its own folder. It names:")
	case "programs":
		return only("run other programs on this server", "run other programs on this server:")
	case "network":
		return only("change this server's network and firewall", "change this server's network and firewall. It names:")
	case "secrets":
		return only("see the secrets of the resources that use it", "see the secrets of the resources that use it. It names:")
	case "devices":
		return only("use hardware directly", "use hardware directly:")
	case "listen":
		return only("accept connections", "accept connections on")
	case "internet":
		return only("connect to the internet", "connect to")
	}
	return name + " (this Kild does not know what that is) " + list
}

// sandboxed: it is WebAssembly, which Kild holds to its permissions.
func sandboxed(v *index.VersionView) bool {
	return slices.Contains(v.Platforms, component.WasmPlatform)
}

func printPermissions(ps []component.Permission, needs []string, sandboxed bool) {
	if len(ps) == 0 {
		stdout.step("asks for", gOK, map[bool]string{true: "nothing: no network, no files", false: "nothing beyond its own folder"}[sandboxed])
	}
	for _, p := range ps {
		g := gInfo
		switch p.Name {
		case "listen", "internet", "devices", "secrets":
		default:
			g = gWarn
		}
		stdout.step("asks to", g, permissionText(p.Name, p.Write, p.Values))
		if p.Why != "" {
			stdout.note("", "why, says its publisher: "+p.Why)
		}
	}
	if len(needs) > 0 {
		stdout.step("needs", gInfo, "installed on the server first: "+strings.Join(needs, ", "))
	}
	if sandboxed {
		stdout.note("", "Sandboxed: it is WebAssembly, and Kild gives it nothing beyond this. It still sees what Kild sends it, including the credentials you enter for it.")
		return
	}
	stdout.note("", "The publisher declares this. Kild shows it but does not enforce it.")
}

func runIndexInstall(ctx context.Context, c *apiClient, id, version, from string, stale bool) error {
	d, err := getIndexDetail(ctx, c, id, from)
	if err != nil {
		return err
	}
	v := d.Latest
	if version != "" {
		v = nil
		for i := range d.Versions {
			if d.Versions[i].Version == version {
				v = &d.Versions[i]
			}
		}
	}
	if v == nil {
		return &cliError{What: strings.TrimSuffix(id+"@"+version, "@") + " is not in the index", Fix: "See its versions:", Cmd: "kild components browse " + id, Code: "not_found"}
	}
	if v.Blocked != "" {
		return &cliError{What: d.Name + " " + v.Version + " cannot be installed", Why: v.Blocked, Code: "cannot_install"}
	}
	if v.Installed && d.Installed.Error == "" {
		if flagJSON {
			return printJSON(d.Installed)
		}
		stdout.step(id, gOK, v.Version+" is installed already")
		return nil
	}
	verb := "Install"
	if !flagJSON {
		d.Tier = v.Tier // of what is installed, not of the newest
		printIndexHead(d.Item)
		if v.KeyChanged != "" {
			stdout.step("key", gWarn, "it is signed with another key than your version, and the old key did not confirm that. The index says: "+v.KeyChanged)
		}
	}
	ask := v.Permissions
	if d.Installed != nil {
		verb = "Change " + d.Installed.Version + " to"
		ask = v.New
	}
	if !flagJSON && (d.Installed == nil || len(ask) > 0) {
		if d.Installed != nil {
			stdout.step("new", gWarn, v.Version+" asks for more than "+d.Installed.Version+":")
		}
		printPermissions(ask, v.Needs, sandboxed(v))
	}
	ok, err := confirm("install", fmt.Sprintf("%s %s %s (%s)?", verb, d.Name, v.Version, humanBytes(v.Size)), false)
	if err != nil {
		return err
	}
	if !ok {
		return &cliError{What: "Not installed", Fix: "Read what it asks for (kild components browse " + id + "), then confirm, or pass --yes:", Cmd: "kild components install " + id + "@" + v.Version + " --yes", Code: "not_confirmed"}
	}
	return startIndexInstall(ctx, c, d.Item, v, stale)
}

func startIndexInstall(ctx context.Context, c *apiClient, i index.Item, v *index.VersionView, stale bool) error {
	var op index.Operation
	if err := c.do(ctx, http.MethodPost, indexPath(i.ID)+"/install", nil,
		map[string]any{"index": i.Index, "version": v.Version, "consent": v.Consent, "acceptStale": stale}, &op); err != nil {
		return err
	}
	sp := stderr.spin(i.ID, "Downloading "+i.Name+" "+v.Version+"…")
	start := op.StartedAt
	for op.FinishedAt == nil {
		select {
		case <-ctx.Done():
			sp.end(gNone, "")
			return &cliError{What: "Stopped waiting", Why: "The installation goes on on the server.", Fix: "See how it went, or cancel the download:", Cmd: "kild components browse " + i.ID + "   or   kild components cancel " + i.ID, Code: "interrupted"}
		case <-time.After(500 * time.Millisecond):
		}
		d, err := getIndexDetail(ctx, c, i.ID, i.Index)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			sp.end(gNone, "")
			return err
		}
		if d.Operation == nil || !d.Operation.StartedAt.Equal(start) {
			sp.end(gNone, "")
			return &cliError{What: "The server lost track of the installation", Why: "It was restarted meanwhile. It finishes or undoes what was interrupted on its own.", Fix: "See what is installed:", Cmd: "kild components browse " + i.ID, Code: "interrupted"}
		}
		op = *d.Operation
	}
	sp.end(gNone, "")
	if flagJSON {
		if err := printJSON(op); err != nil {
			return err
		}
	}
	switch op.Phase {
	case index.PhaseDone:
		if !flagJSON {
			stdout.step(i.ID, gOK, op.Version+" is installed. "+map[bool]string{true: "Set it up in Settings › Components.", false: "Its instances run it."}[op.From == ""])
		}
		return nil
	case index.PhaseCanceled:
		return &cliError{What: "Canceled", Why: "Nothing was changed.", Code: "canceled"}
	}
	return &cliError{What: i.Name + " " + op.Version + " was not installed", Why: op.Error, Code: "install_failed"}
}

func runIndexUpdate(cmd *cobra.Command, ids []string, stale bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		for _, id := range ids {
			d, err := getIndexDetail(cmd.Context(), c, id, "")
			if err != nil {
				return err
			}
			if d.Installed == nil {
				return &cliError{What: d.Name + " is not installed", Fix: "Install it instead:", Cmd: "kild components install " + id, Code: "not_installed"}
			}
			if !d.Update {
				why := "there is nothing newer"
				for _, v := range d.Versions { // the newest first
					if v.Version == d.Installed.Version {
						break
					}
					if v.Blocked != "" {
						why = v.Version + ": " + v.Blocked
						break
					}
				}
				if !flagJSON {
					stdout.step(id, gInfo, "stays on "+d.Installed.Version+stdout.dot()+why)
				}
				continue
			}
			if err := runIndexInstall(cmd.Context(), c, id, "", "", stale); err != nil {
				return err
			}
		}
		return nil
	}
	l, err := fetchIndex(cmd, c, http.MethodGet, "/v1/component-index")
	if err != nil {
		return err
	}
	var todo, review []index.Item
	for _, i := range l.Items {
		switch {
		case !i.Update || i.Installed.Pinned:
		case len(i.Latest.New) > 0 || i.KeyChanged != "":
			review = append(review, i)
		default:
			todo = append(todo, i)
		}
	}
	if !flagJSON {
		if len(todo)+len(review) == 0 {
			printSources(l)
			stdout.step("updates", gOK, "every component from the index is up to date")
			return nil
		}
		for _, i := range todo {
			stdout.step(i.ID, gInfo, i.Installed.Version+" → "+i.Latest.Version)
		}
	}
	var failed error
	if len(todo) > 0 {
		ok, err := confirm("update", "Update "+plural(len(todo), "component")+"? Their instances restart.", false)
		if err != nil {
			return err
		}
		if !ok {
			return &cliError{What: "Not updated", Fix: "Confirm, or pass --yes:", Cmd: "kild components update --yes", Code: "not_confirmed"}
		}
		for _, i := range todo {
			if err := startIndexInstall(cmd.Context(), c, i, i.Latest, stale); err != nil {
				failed = errors.Join(failed, err)
				_ = report(err)
			}
		}
	}
	for _, i := range review {
		if !flagJSON {
			stdout.step(i.ID, gWarn, i.Installed.Version+" → "+i.Latest.Version+" needs a look first: kild components update "+i.ID)
		}
	}
	if failed != nil {
		return &cliError{What: "Some components were not updated", Why: "Each one's reason is above. They run the version from before.", Code: "update_failed", err: failed}
	}
	return nil
}

func runIndexRefresh(cmd *cobra.Command) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	sp := stderr.spin("index", "Reading the component indexes…")
	l, err := fetchIndex(cmd, c, http.MethodPost, "/v1/component-index/refresh")
	sp.end(gNone, "")
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(l.Sources)
	}
	printSources(l)
	for _, i := range l.Items {
		if i.Update {
			stdout.step(i.ID, gInfo, itemState(i))
		}
	}
	return nil
}

// ---- an index of your own ----

func indexRepoCommand() *cobra.Command {
	repo := &cobra.Command{
		Use:   "index",
		Short: "Keep a component index of your own",
		Long: `An index is a folder in git with one JSON file per component and per publisher.
Checked by CI on every change, built into one index.json, signed by you with a key
that never leaves your machine, and served from any https address.`,
		Example: "  kild components index init my-index\n  kild components index check my-index\n  kild components index build my-index",
		Args:    cobra.NoArgs,
	}
	initCmd := &cobra.Command{Use: "init <folder>", Short: "Write a new, empty index repository with its CI check", Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error { return runIndexInit(args[0]) }}
	var previous, out string
	var packages bool
	check := &cobra.Command{Use: "check [folder]", Short: "Check an index repository as its CI does", Args: cobra.MaximumNArgs(1),
		Long: `Checks every file: ids, look-alike names, links, permissions, keys. With --previous
it also holds the change against the published index: a published package never
changes, a revocation is never taken back, a new key needs proof. With --packages it
downloads every new package and compares it with its entry. No package is run.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIndexCheck(cmd.Context(), folderArg(args), previous, packages)
		}}
	check.Flags().BoolVar(&packages, "packages", false, "download new packages and check checksum, signature, manifest and permissions")
	build := &cobra.Command{Use: "build [folder]", Short: "Write the next index.json, for you to sign", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runIndexBuild(cmd.Context(), folderArg(args), previous, out)
		}}
	build.Flags().StringVarP(&out, "output", "o", "", "file to write (default <folder>/dist/index.json)")
	for _, c := range []*cobra.Command{check, build} {
		c.Flags().StringVar(&previous, "previous", "", "the published index.json, a file or an https address (default <folder>/dist/index.json when it exists)")
	}
	keyChange := &cobra.Command{Use: "key-change <publisher> <old-key> <new-key>", Short: "Write the statement a publisher signs with the old key to change to a new one", Args: cobra.ExactArgs(3),
		RunE: func(_ *cobra.Command, args []string) error {
			const file = "key-change.txt"
			if err := os.WriteFile(file, index.KeyStatement(args[0], args[1], args[2]), 0o644); err != nil {
				return err
			}
			stdout.step(file, gOK, "written. Sign it with the OLD key, then put the content of "+file+".minisig into keyChanges in publishers/"+args[0]+".json:")
			stdout.note("", "minisign -Sm "+file)
			return nil
		}}
	repo.AddCommand(cli(initCmd), cli(check), cli(build), cli(keyChange))
	return cli(repo)
}

func folderArg(args []string) string {
	if len(args) == 0 {
		return "."
	}
	return args[0]
}

func runIndexInit(dir string) error {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return &cliError{What: dir + " is not empty", Why: "Nothing is overwritten.", Fix: "Name a folder that does not exist yet.", Code: "not_empty"}
	}
	err := fs.WalkDir(indexrepo.Files, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(p))
		if e.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		b, err := indexrepo.Files.ReadFile(p)
		if err != nil {
			return err
		}
		if p == "settings.json" {
			b, _ = json.MarshalIndent(index.Settings{Name: "my-index", ValidDays: 30}, "", "  ")
			b = append(b, '\n')
		}
		return os.WriteFile(dst, b, 0o644)
	})
	if err != nil {
		return err
	}
	stdout.step(dir, gOK, "written. Give it a name in settings.json, then follow its README.md: add a publisher, a component, check, build, sign.")
	return nil
}

func previousIndex(ctx context.Context, dir, from string) (*index.Doc, error) {
	asked := from != ""
	if !asked {
		from = filepath.Join(dir, "dist", index.FileName)
	}
	var b []byte
	var err error
	if strings.HasPrefix(from, "https://") {
		var req *http.Request
		if req, err = http.NewRequestWithContext(ctx, http.MethodGet, from, nil); err == nil {
			var res *http.Response
			if res, err = outbound.Client(nil).Do(req); err == nil {
				defer func() { _ = res.Body.Close() }()
				if res.StatusCode != http.StatusOK {
					err = fmt.Errorf("it answered %s", res.Status)
				} else {
					b, err = io.ReadAll(io.LimitReader(res.Body, 256<<20))
				}
			}
		}
	} else {
		b, err = os.ReadFile(from)
	}
	if !asked && errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var d index.Doc
	if err == nil {
		err = json.Unmarshal(b, &d)
	}
	if err != nil {
		return nil, &cliError{What: "The published index cannot be read", Why: from + ": " + err.Error(), Fix: "Without it nothing protects what was published. Fix the address, or leave --previous out for the very first index.", Code: "no_previous", err: err}
	}
	return &d, nil
}

func runIndexCheck(ctx context.Context, dir, previous string, packages bool) error {
	prev, err := previousIndex(ctx, dir, previous)
	if err != nil {
		return err
	}
	infos, err := builtinInfos()
	if err != nil {
		return err
	}
	builtins := make([]index.Named, len(infos))
	for i, in := range infos {
		builtins[i] = index.Named{ID: in.ID, Name: in.DisplayName}
	}
	found, err := index.Check(ctx, dir, index.CheckOptions{Builtins: builtins, Previous: prev, Packages: packages})
	if err != nil {
		return &cliError{What: "The index cannot be checked", Why: err.Error(), Code: "check_failed", err: err}
	}
	bad := 0
	for _, f := range found {
		if !f.Warning {
			bad++
		}
		if !flagJSON {
			stdout.step(f.File, map[bool]glyph{true: gWarn, false: gFail}[f.Warning], f.Text)
		}
	}
	if flagJSON {
		if err := printJSON(append([]index.Finding{}, found...)); err != nil {
			return err
		}
	}
	if bad > 0 {
		return &cliError{What: plural(bad, "problem") + " in the index", Fix: "Fix the files above and check again.", Code: "index_problems"}
	}
	if !flagJSON {
		stdout.step("index", gOK, "everything is fine")
	}
	return nil
}

func runIndexBuild(ctx context.Context, dir, previous, out string) error {
	prev, err := previousIndex(ctx, dir, previous)
	if err != nil {
		return err
	}
	if err := runIndexCheck(ctx, dir, previous, false); err != nil {
		return err
	}
	b, d, err := index.Build(dir, prev, time.Now())
	if err != nil {
		return &cliError{What: "The index cannot be built", Why: err.Error(), Code: "build_failed", err: err}
	}
	out = cmp.Or(out, filepath.Join(dir, "dist", index.FileName))
	if err := errors.Join(os.MkdirAll(filepath.Dir(out), 0o755), os.WriteFile(out, b, 0o644)); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(map[string]any{"file": out, "version": d.Version, "expires": d.Expires, "components": len(d.Components)})
	}
	stdout.step("index", gOK, fmt.Sprintf("wrote %s: number %d, %s, valid until %s. Sign it, then publish both files together:", out, d.Version, plural(len(d.Components), "component"), d.Expires.Format("2 Jan 2006")))
	stdout.note("", "minisign -Sm "+out)
	return nil
}
