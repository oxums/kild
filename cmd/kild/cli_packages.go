package main

// kild components packages|pack (drop-in packages, D99) and kild flags
// (platform feature flags, D100).

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/lu2000luk/kild/core/component"
)

type pkgStatus struct {
	File, State, Error, ID, Kind, Version, Mode, Tier, Signer, KeyID, Platform string
	Instances                                                                  int
}

func init() {
	var comps *cobra.Command
	for _, c := range root.Commands() {
		if c.Name() == "components" {
			comps = c
		}
	}
	if comps == nil {
		panic("cli_packages: the components command is missing")
	}
	pkgs := &cobra.Command{
		Use:   "packages",
		Short: "Drop-in component packages: list, rescan, add, remove",
		Long: `A component package (.kpkg) dropped into the server's drop-in folder loads as a
component: verified against its SHA256SUMS and signature, checked for this
server's platform and contract versions, then listed in Settings › Components.`,
		Example: "  kild components packages\n  kild components packages add hello-1.0.0.kpkg\n  kild components packages rescan",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPackages(cmd, http.MethodGet, "/v1/component-packages")
		},
	}
	rescan := &cobra.Command{
		Use: "rescan", Short: "Read the drop-in folder again (new, changed and removed files)", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPackages(cmd, http.MethodPost, "/v1/component-packages/rescan")
		},
	}
	var replace bool
	add := &cobra.Command{
		Use: "add <file.kpkg>", Short: "Upload a package into the drop-in folder and load it", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runPackageAdd(cmd, args[0], replace) },
	}
	add.Flags().BoolVar(&replace, "replace", false, "replace a package file of the same name")
	remove := &cobra.Command{
		Use: "remove <file.kpkg>", Short: "Delete a package file and unregister its component (refused while instances use it)", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runPackageRemove(cmd, args[0]) },
	}
	pkgs.AddCommand(cli(clientFlags(rescan)), cli(clientFlags(add)), cli(clientFlags(remove)))
	comps.AddCommand(cli(clientFlags(pkgs)))

	var out string
	var sums bool
	pack := &cobra.Command{
		Use:   "pack <folder>",
		Short: "Pack a folder (manifest.yaml and the binaries it names) into a .kpkg",
		Long: `Writes <id>-<version>.kpkg with a SHA256SUMS of every file. To sign it (packages
load unsigned only when the admin allows it):

  kild components pack ./my-component --sums     # writes ./my-component/SHA256SUMS
  minisign -Sm ./my-component/SHA256SUMS          # writes SHA256SUMS.minisig
  kild components pack ./my-component            # includes the signature

The admin adds your public key (minisign.pub) to component.packages.trusted_keys.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runPack(args[0], out, sums) },
	}
	pack.Flags().StringVarP(&out, "output", "o", "", "package file to write (default <id>-<version>.kpkg)")
	pack.Flags().BoolVar(&sums, "sums", false, "only write SHA256SUMS into the folder, to sign it with minisign")
	comps.AddCommand(cli(pack))

	flagsCmd := &cobra.Command{
		Use:     "flags",
		Short:   "Platform feature flags: list, turn on or off, reset",
		Example: "  kild flags\n  kild flags off sandbox.enabled\n  kild flags on flags.assistant --project prj_123\n  kild flags reset flags.assistant --project prj_123",
		Args:    cobra.NoArgs,
	}
	var project string
	list := func(cmd *cobra.Command, _ []string) error { return runFlagsList(cmd, project) }
	flagsCmd.RunE = list
	flagsCmd.Flags().StringVar(&project, "project", "", "show this project's values")
	for _, v := range []struct {
		use, short string
		on         *bool
	}{{"on <key>", "Turn a flag on", ptr(true)}, {"off <key>", "Turn a flag off", ptr(false)}, {"reset <key>", "Remove the override (inherit again)", nil}} {
		var proj string
		c := &cobra.Command{Use: v.use, Short: v.short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error { return runFlagSet(cmd, args[0], proj, v.on) }}
		c.Flags().StringVar(&proj, "project", "", "for this project only (default: the whole instance)")
		flagsCmd.AddCommand(cli(clientFlags(c)))
	}
	root.AddCommand(cli(clientFlags(flagsCmd)))
}

func ptr[T any](v T) *T { return &v }

func runPackages(cmd *cobra.Command, method, path string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var out struct {
		Items         []pkgStatus
		Dir, Platform string
		AllowUnsigned bool
		TrustedKeys   int
	}
	if err := c.do(cmd.Context(), method, path, nil, nil, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out)
	}
	stdout.note("folder", out.Dir+stdout.dot()+out.Platform+stdout.dot()+fmt.Sprintf("%d trusted key(s)", out.TrustedKeys)+
		map[bool]string{true: stdout.dot() + "unsigned allowed", false: ""}[out.AllowUnsigned])
	if len(out.Items) == 0 {
		stdout.step("packages", gInfo, "None yet: put a .kpkg in the folder and run kild components packages rescan, or kild components packages add <file>")
		return nil
	}
	for _, p := range out.Items {
		printPackage(p)
	}
	return nil
}

func printPackage(p pkgStatus) {
	switch p.State {
	case "loaded":
		mode := p.Mode
		if mode == string(component.ModeWasm) {
			mode = "wasm, sandboxed"
		}
		stdout.step(p.File, gOK, p.ID+" "+p.Version+stdout.paint(rDim, stdout.dot()+mode+stdout.dot()+p.Tier+stdout.dot()+fmt.Sprintf("%d instance(s)", p.Instances)))
	case "missing":
		stdout.step(p.File, gWarn, p.Error)
	default:
		stdout.step(p.File, gFail, p.Error)
	}
}

func runPackageAdd(cmd *cobra.Command, file string, replace bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return &cliError{What: "Can't read " + file, Why: err.Error(), Fix: "Check the path.", Code: "read_failed", err: err}
	}
	q := url.Values{}
	if replace {
		q.Set("replace", "true")
	}
	req, err := c.newRequest(cmd.Context(), http.MethodPut, "/v1/component-packages/"+url.PathEscape(filepath.Base(file)), q, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	res, err := c.hc.Do(req)
	if err != nil {
		return c.transportErr(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode >= 400 {
		err := c.problemErr(res)
		var ce *cliError
		if res.StatusCode == http.StatusConflict && errors.As(err, &ce) {
			ce.Fix, ce.Cmd = "To put this file in its place:", "kild components packages add "+file+" --replace"
		}
		return err
	}
	var st pkgStatus
	if err := decodeJSON(res.Body, &st); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(st)
	}
	printPackage(st)
	if st.State != "loaded" {
		return &cliError{What: filepath.Base(file) + " is in the drop-in folder but was not loaded", Why: st.Error, Code: "package_rejected"}
	}
	if st.Instances > 0 {
		stdout.step("next", gInfo, "its instances go on with the old version until you restart them in Settings › Components")
	}
	return nil
}

func runPackageRemove(cmd *cobra.Command, file string) error {
	ok, err := confirm("remove", "Remove "+file+" and unregister its component?", false)
	if err != nil {
		return err
	}
	if !ok {
		return &cliError{What: "Not removed", Fix: "Confirm, or pass --yes:", Cmd: "kild components packages remove " + file + " --yes", Code: "not_confirmed"}
	}
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	if err := c.do(cmd.Context(), http.MethodDelete, "/v1/component-packages/"+url.PathEscape(file), url.Values{"confirm": {"true"}}, nil, nil); err != nil {
		return err
	}
	stdout.step(file, gOK, "removed")
	return nil
}

func runPack(dir, out string, sumsOnly bool) error {
	raw, err := os.ReadFile(filepath.Join(dir, component.ManifestFile))
	if err != nil {
		return &cliError{What: "No manifest.yaml in " + dir, Why: err.Error(), Fix: "Name the folder that holds it, or write one: " + sdkRepo + "/blob/master/docs/04-component-system.md", Code: "no_manifest"}
	}
	var m component.PackageManifest
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return &cliError{What: "manifest.yaml is not valid YAML", Why: err.Error(), Fix: "Correct the line it names, then pack again.", Code: "bad_manifest"}
	}
	var files []component.PackFile
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		if rel == component.SumsFile || rel == component.SumsSigFile || strings.HasSuffix(rel, component.PackageExt) {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		mode := int64(0o644)
		for _, b := range m.Run.Binaries {
			if b == rel {
				mode = 0o755
			}
		}
		files = append(files, component.PackFile{Path: rel, Data: data, Mode: mode})
		return nil
	})
	if err != nil {
		return err
	}
	if err := component.CheckPermissions(m.Permissions); err != nil {
		return &cliError{What: "The manifest's permissions cannot be used", Why: err.Error(), Fix: "Correct them in " + filepath.Join(dir, component.ManifestFile) + ". An index refuses the package otherwise.", Code: "bad_permissions"}
	}
	if m.Run.Mode == component.ModeWasm {
		if err := component.CheckWasm(&m, dir); err != nil {
			return &cliError{What: "This cannot be a component in WebAssembly", Why: err.Error(), Fix: "A server refuses the package otherwise.", Code: "bad_wasm"}
		}
	}
	sums := component.Sums(files)
	if sumsOnly {
		if err := os.WriteFile(filepath.Join(dir, component.SumsFile), sums, 0o644); err != nil {
			return err
		}
		stdout.step("sums", gOK, "wrote "+filepath.Join(dir, component.SumsFile)+"; sign it with: minisign -Sm "+filepath.Join(dir, component.SumsFile))
		return nil
	}
	var sign func([]byte) ([]byte, error)
	if sig, err := os.ReadFile(filepath.Join(dir, component.SumsSigFile)); err == nil {
		signed, _ := os.ReadFile(filepath.Join(dir, component.SumsFile))
		if !bytes.Equal(signed, sums) {
			return &cliError{What: "The signature is for other files", Why: "SHA256SUMS in the folder does not match its files any more: something changed after you signed.",
				Fix: "Write the sums again and sign them:", Cmd: "kild components pack " + dir + " --sums && minisign -Sm " + filepath.Join(dir, component.SumsFile), Code: "stale_signature"}
		}
		sign = func([]byte) ([]byte, error) { return sig, nil }
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if out == "" {
		out = strings.ReplaceAll(m.ID, "/", "-") + "-" + m.Version + component.PackageExt
	}
	var buf bytes.Buffer
	if err := component.PackFiles(&buf, files, sign); err != nil {
		return err
	}
	part := out + ".part" // a good package from before stays when this one is refused
	defer func() { _ = os.Remove(part) }()
	if err := os.WriteFile(part, buf.Bytes(), 0o644); err != nil {
		return &cliError{What: "Cannot write " + out, Why: err.Error(), Fix: "Name a file in a folder that you can write to: --output <file>", Code: "write_failed"}
	}
	if _, err := component.CheckPackageFile(part, os.TempDir(), component.PackageLimits{}, false); err != nil {
		return &cliError{What: "A server would refuse this package", Why: err.Error(), Fix: "Correct " + filepath.Join(dir, component.ManifestFile) + " or the files it names, then pack again.", Code: "bad_package"}
	}
	if err := os.Rename(part, out); err != nil {
		return err
	}
	signed := "unsigned"
	if sign != nil {
		signed = "signed"
	}
	stdout.step("pack", gOK, fmt.Sprintf("wrote %s (%d files, %s); add it with: kild components packages add %s", out, len(files), signed, out))
	return nil
}

type flagRow struct {
	Key, Title, Stage, Source, Locked string
	Instance, Enabled, PerProject     bool
	Project                           *bool
}

func runFlagsList(cmd *cobra.Command, project string) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	q := url.Values{}
	if project != "" {
		q.Set("projectId", project)
	}
	var out struct{ Items []flagRow }
	if err := c.do(cmd.Context(), http.MethodGet, "/v1/flags", q, nil, &out); err != nil {
		return err
	}
	if flagJSON {
		return printJSON(out.Items)
	}
	for _, f := range out.Items {
		printFlag(f, project)
	}
	return nil
}

func printFlag(f flagRow, project string) {
	g, state := gInfo, "off"
	if f.Enabled {
		g, state = gOK, "on"
	}
	extra := f.Stage + stdout.dot() + f.Source
	if f.Locked != "" {
		extra += stdout.dot() + "locked by " + f.Locked
	}
	if project != "" && f.Project != nil {
		extra += stdout.dot() + "set for this project"
	}
	stdout.step(f.Key, g, state+"  "+f.Title+stdout.paint(rDim, stdout.dot()+extra))
}

func runFlagSet(cmd *cobra.Command, key, project string, on *bool) error {
	c, err := newClient(cmd, true)
	if err != nil {
		return err
	}
	var f flagRow
	path := "/v1/flags/" + url.PathEscape(key)
	if on == nil {
		q := url.Values{}
		if project != "" {
			q.Set("projectId", project)
		}
		err = c.do(cmd.Context(), http.MethodDelete, path, q, nil, &f)
	} else {
		err = c.do(cmd.Context(), http.MethodPut, path, nil, map[string]any{"enabled": *on, "projectId": project}, &f)
	}
	if err != nil {
		return err
	}
	if flagJSON {
		return printJSON(f)
	}
	printFlag(f, project)
	return nil
}
