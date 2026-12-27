package main

// kild registry (D372): logins for container registries, for this Kild, a
// workspace or a project. Maps onto /v1/registry-logins. A token comes from a
// prompt without echo or from standard input, never from an argument, which
// would stay in the shell's history.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type apiRegistryCheck struct {
	OK      bool      `json:"ok"`
	Code    string    `json:"code"`
	Title   string    `json:"title"`
	Message string    `json:"message"`
	At      time.Time `json:"at"`
}

type apiRegistryLogin struct {
	ID       string            `json:"id"`
	Scope    string            `json:"scope"`
	Host     string            `json:"host"`
	Path     string            `json:"path"`
	Username string            `json:"username"`
	Hint     string            `json:"hint"`
	Place    string            `json:"place"`
	Ended    string            `json:"ended"`
	Check    *apiRegistryCheck `json:"check"`
	Uses     []struct {
		ProjectName, EnvironmentName, Name string
	} `json:"uses"`
}

func (l apiRegistryLogin) name() string { return strings.TrimSuffix(l.Host+"/"+l.Path, "/") }

type apiRegistryLogins struct {
	Items   []apiRegistryLogin `json:"items"`
	Presets []struct {
		Host, User, UserLabel, UserHint, TokenLabel, Need, TokenURL string
	} `json:"presets"`
	AppNote string `json:"appNote"`
	For     *struct {
		Host    string `json:"host"`
		Own     bool   `json:"own"`
		LoginID string `json:"loginId"`
	} `json:"for"`
}

type registryScope struct {
	*scope
	kind, id, name string
	flags          string // for commands that repeat this place
}

// registryPlace is where --project or --workspace point; without them, the whole Kild.
func registryPlace(cmd *cobra.Command) (*registryScope, error) {
	c, err := newClient(cmd, true)
	if err != nil {
		return nil, err
	}
	s := &scope{cmd: cmd, c: c}
	switch p, w := flagStr(cmd, "project"), flagStr(cmd, "workspace"); {
	case p != "" && w != "":
		return nil, &cliError{What: "Two places at once", Why: "--project and --workspace were both given.", Fix: "Name one of them. A project's own login goes before its workspace's.", Code: "usage"}
	case p != "":
		if s, err = newScope(cmd); err != nil { // with the projects
			return nil, err
		}
		pr, err := s.project(p)
		return &registryScope{s, "project", pr.ID, "project " + pr.Name, " --project " + quoteArg(pr.Name)}, err
	case w != "":
		var l struct {
			Items []struct{ ID, Name string } `json:"items"`
		}
		if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/workspaces", url.Values{"limit": {"500"}}, nil, &l); err != nil {
			return nil, err
		}
		ws, err := match("workspace", w, l.Items, func(w struct{ ID, Name string }) string { return w.ID }, func(w struct{ ID, Name string }) string { return w.Name })
		return &registryScope{s, "workspace", ws.ID, "workspace " + ws.Name, " --workspace " + quoteArg(ws.Name)}, err
	}
	return &registryScope{s, "instance", "", "every project on this Kild", ""}, nil
}

func (r *registryScope) list(q url.Values) (*apiRegistryLogins, json.RawMessage, error) {
	if r.kind != "instance" {
		q.Set(r.kind+"Id", r.id)
	}
	var raw json.RawMessage
	if err := r.c.do(r.cmd.Context(), http.MethodGet, "/v1/registry-logins", q, nil, &raw); err != nil {
		return nil, nil, err
	}
	var l apiRegistryLogins
	return &l, raw, json.Unmarshal(raw, &l)
}

// find is the login called ref (id, host or host/path) in this place.
func (r *registryScope) find(ref string) (*apiRegistryLogin, error) {
	l, _, err := r.list(url.Values{"uses": {"true"}})
	if err != nil {
		return nil, err
	}
	want := strings.TrimSuffix(strings.ToLower(ref), "/")
	for i, it := range l.Items {
		if it.Scope == r.kind && (it.ID == ref || it.name() == want) {
			return &l.Items[i], nil
		}
	}
	return nil, &cliError{What: "There is no login for " + ref + " for " + r.name, Why: "Logins of another place are not looked at: name it with --project or --workspace.", Fix: "See which there are:", Cmd: "kild registry ls" + r.flags, Code: "not_found"}
}

func registryCheckLine(c *apiRegistryCheck, ended string) (glyph, string) {
	switch {
	case ended != "":
		return gFail, "sign-in ended"
	case c == nil:
		return gInfo, "never checked"
	case c.OK:
		return gOK, "works, " + ago(c.At)
	}
	return gFail, c.Title + ", " + ago(c.At)
}

func registryResult(r apiRegistryCheck, failed string) error {
	if flagJSON {
		if err := printJSON(r); err != nil || r.OK {
			return err
		}
	}
	if !r.OK {
		return &cliError{What: r.Title, Why: r.Message, Fix: failed, Code: r.Code}
	}
	stdout.step("checked", gOK, r.Title)
	if r.Message != "" {
		stdout.note("", r.Message)
	}
	return nil
}

func init() { root.AddCommand(registryCommand()) }

// registryHost splits what a person types for a registry (ghcr.io, https://ghcr.io/acme) into host and path.
func registryHost(v string) (host, path string) {
	if _, rest, ok := strings.Cut(v, "://"); ok {
		v = rest
	}
	host, path, _ = strings.Cut(v, "/")
	path, _, _ = strings.Cut(strings.Trim(path, "/"), ":")
	if path == "v1" || path == "v2" { // what docker login writes
		path = ""
	}
	return host, path
}

// isRegistryHost tells ghcr.io and localhost:5000 from an image like nginx:1.27.
func isRegistryHost(v string) bool {
	name, _, _ := strings.Cut(v, ":")
	return !strings.Contains(v, "/") && (strings.Contains(name, ".") || name == "localhost")
}

func registryCommand() *cobra.Command {
	reg := &cobra.Command{
		Use: "registry", Aliases: []string{"registries"}, Short: "Logins for container registries (private images)",
		Long: `Kild signs in to a container registry with these logins wherever it reads an image from it: services,
builds, sandboxes, functions, image scans and update checks. A login belongs to the whole Kild, a workspace
or a project, and the nearest one that fits the image is used. Tokens are stored encrypted and never shown again.`,
	}
	places := func(c *cobra.Command) *cobra.Command {
		c.Flags().String("project", "", "a project's own logins (default: those for every project)")
		c.Flags().String("workspace", "", "a workspace's logins")
		return verb(c)
	}
	reg.AddCommand(places(&cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "The registry logins, with who uses them", Args: cobra.NoArgs,
		Example: "  kild registry ls\n  kild registry ls --project shop",
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := registryPlace(cmd)
			if err != nil {
				return err
			}
			l, raw, err := r.list(url.Values{"uses": {"true"}})
			if err != nil {
				return err
			}
			if flagJSON {
				return printJSON(raw)
			}
			if len(l.Items) == 0 {
				stdout.step("", gInfo, "No registry logins. Public images need none; for a private one: kild registry add ghcr.io"+r.flags)
				return nil
			}
			var cells [][]string
			for _, it := range l.Items {
				g, said := registryCheckLine(it.Check, it.Ended)
				cells = append(cells, []string{stdout.glyph(g) + " " + it.name(), it.Username, it.Hint, it.Place, plural(len(it.Uses), "service"), said})
			}
			table(stdout, []string{"  REGISTRY", "USER", "TOKEN", "FOR", "USED BY", "LAST CHECK"}, cells)
			return nil
		}}))

	var user, path, img, file string
	var fromStdin, skip, github bool
	add := &cobra.Command{Use: "add [host]", Aliases: []string{"set"}, Short: "Add a login, or replace the one there is (the token is asked for, or --stdin)", Args: cobra.MaximumNArgs(1),
		Long: `Asks for the token without showing it, or reads it from standard input with --stdin. The registry is asked before
the login is stored. A whole Docker config.json works in place of a token (--stdin or --docker-config) and adds every login in it.`,
		Example: `  kild registry add ghcr.io --username octocat
  echo "$TOKEN" | kild registry add registry.example.com:5000 --username ci --stdin
  kild registry add ghcr.io --github
  kild registry add ghcr.io/acme --username octocat   # only for images under acme
  kild registry add --docker-config ~/.docker/config.json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := registryPlace(cmd)
			if err != nil {
				return err
			}
			host, under := registryHost(firstOr(args, ""))
			if under != "" {
				if path != "" && strings.Trim(path, "/") != under {
					return &cliError{What: "Two paths at once", Why: args[0] + " and --path " + path + " name different ones.", Fix: "Give the path once:", Cmd: "kild registry add " + host + " --path " + under + r.flags, Code: "usage"}
				}
				path = under
			}
			if github {
				if host != "" && host != "ghcr.io" {
					return &cliError{What: "--github is for ghcr.io", Why: "GitHub's sign-in works for its own registry only.", Fix: "Leave the host out:", Cmd: "kild registry add --github" + r.flags, Code: "usage"}
				}
				return r.connectGitHub(path, img)
			}
			rerun := strings.TrimSpace("kild registry add "+host) + r.flags
			if path != "" {
				rerun += " --path " + path
			}
			tok := ""
			switch {
			case file != "":
				b, err := os.ReadFile(file) //nolint:gosec // the person's own file
				if err != nil {
					return &cliError{What: "Can't read " + file, Why: err.Error(), Fix: "Docker keeps its logins in ~/.docker/config.json after docker login.", Code: "usage"}
				}
				tok = string(b)
			case host == "" && !fromStdin:
				return &cliError{What: "Which registry?", Why: "No host was given.", Fix: "Name it as it stands in front of an image, for example:", Cmd: "kild registry add ghcr.io" + r.flags, Code: "usage"}
			case fromStdin: // all of it: a config.json and Google's key have many lines
				b, err := io.ReadAll(io.LimitReader(os.Stdin, 256<<10))
				if tok = strings.TrimSpace(string(b)); err != nil || tok == "" {
					return &cliError{What: "Nothing on standard input", Why: "--stdin was given but there was no token.", Fix: "Pipe it in:", Cmd: `echo "$TOKEN" | ` + rerun + " --stdin", Code: "input_required"}
				}
			}
			if host != "" && strings.HasPrefix(strings.TrimSpace(tok), "{") && strings.Contains(tok, `"auths"`) {
				return &cliError{What: "A whole Docker config and one host", Why: "The config names its registries itself, so " + host + " would be left aside.", Fix: "Leave the host out to add every login in it:", Cmd: "kild registry add --docker-config ~/.docker/config.json" + r.flags, Code: "usage"}
			}
			old := ""
			if host != "" {
				l, _, err := r.list(url.Values{"image": {host + "/x"}})
				if err != nil {
					return err
				}
				if l.For != nil {
					host = l.For.Host
				}
				want := strings.TrimSuffix(host+"/"+strings.Trim(path, "/"), "/")
				for _, it := range l.Items {
					if it.Scope == r.kind && it.name() == want {
						old = it.ID
						if user == "" {
							user = it.Username
						}
					}
				}
				label, need, link := "Token", "", ""
				who, hint, fixed := "User name", "", false
				for _, p := range l.Presets {
					if p.Host == host {
						label, need, link = p.TokenLabel, p.Need, p.TokenURL
						who, hint, fixed = p.UserLabel, p.UserHint, p.User != ""
					}
				}
				if user == "" && !fixed && interactive() {
					if err := ask("user", who+" for "+host, hint, &user, false, nil); err != nil {
						return err
					}
				}
				if tok == "" {
					if need != "" {
						stderr.note("", need)
						stderr.note("", link)
					}
					if tok, err = readSecret("token", label+" for "+host, "stdin", rerun, false); err != nil {
						return err
					}
				}
			}
			body := map[string]any{"username": user, "token": tok, "image": img, "skipCheck": skip}
			var out struct {
				ID, Host, Path string
				Login          *apiRegistryLogin `json:"login"`
				Imported       *struct {
					Added   []apiRegistryLogin `json:"added"`
					Kept    []string           `json:"kept"`
					Skipped []string           `json:"skipped"`
				} `json:"imported"`
			}
			method, at := http.MethodPost, "/v1/registry-logins"
			if old != "" {
				method, at = http.MethodPatch, at+"/"+url.PathEscape(old)
			} else {
				body["scope"], body["scopeId"], body["host"], body["path"] = r.kind, r.id, host, path
			}
			if err := r.c.do(cmd.Context(), method, at, nil, body, &out); err != nil {
				return err
			}
			if flagJSON {
				if old != "" {
					return printJSON(map[string]string{"id": out.ID, "host": out.Host, "path": out.Path})
				}
				return printJSON(out)
			}
			if im := out.Imported; im != nil {
				for _, l := range im.Added {
					g, said := registryCheckLine(l.Check, "")
					stdout.step("added", g, l.name()+stdout.dot()+said)
				}
				for _, k := range im.Kept {
					stdout.step("kept", gInfo, k+" has a login here already")
				}
				for _, k := range im.Skipped {
					stdout.step("skipped", gWarn, k)
				}
				return nil
			}
			done := "added"
			if old != "" {
				done = "replaced"
			}
			stdout.step(done, gOK, strings.TrimSuffix(host+"/"+strings.Trim(path, "/"), "/")+stdout.dot()+"for "+r.name)
			stdout.note("", "Images from there are read with it from now on. A deployment that failed for want of it: kild redeploy <service>")
			return nil
		}}
	add.Flags().StringVar(&user, "username", "", "the user name the registry knows")
	add.Flags().StringVar(&path, "path", "", "only for images under this path, like acme/private")
	add.Flags().StringVar(&img, "image", "", "an image it is for: the check looks whether it can be read")
	add.Flags().StringVar(&file, "docker-config", "", "add every login of this Docker config.json")
	add.Flags().BoolVar(&fromStdin, "stdin", false, "read the token from standard input")
	add.Flags().BoolVar(&skip, "skip-check", false, "store it without asking the registry")
	add.Flags().BoolVar(&github, "github", false, "sign in with GitHub in the browser in place of a token (ghcr.io)")
	reg.AddCommand(places(add))

	reg.AddCommand(places(&cobra.Command{Use: "rm <host>", Aliases: []string{"remove", "delete"}, Short: "Remove a login", Args: cobra.ExactArgs(1),
		Example: "  kild registry rm ghcr.io --yes",
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := registryPlace(cmd)
			if err != nil {
				return err
			}
			l, err := r.find(args[0])
			if err != nil {
				return err
			}
			ask := "Remove the login for " + l.name() + " for " + r.name + "?"
			if n := len(l.Uses); n > 0 {
				names := []string{}
				for i, u := range l.Uses {
					if i == 5 {
						names = append(names, fmt.Sprintf("and %d more", n-5))
						break
					}
					names = append(names, u.ProjectName+"/"+u.EnvironmentName+"/"+u.Name)
				}
				ask += " " + plural(n, "service") + " use it (" + strings.Join(names, ", ") + "): they go on running, but cannot pull their image again"
			}
			ok, err := confirm("remove", ask, false)
			if err != nil {
				return err
			}
			if !ok {
				return &cliError{What: "Not removed", Why: "Removing needs a yes, and there was none (no terminal, or you said no).", Fix: "Run it again with --yes:", Cmd: "kild registry rm " + l.name() + r.flags + " --yes", Code: "confirmation_required"}
			}
			if err := r.c.do(cmd.Context(), http.MethodDelete, "/v1/registry-logins/"+url.PathEscape(l.ID), nil, nil, nil); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(map[string]string{"removed": l.ID, "host": l.Host})
			}
			stdout.step("removed", gOK, l.name())
			stdout.note("", "Revoke the token at "+l.Host+" too if nothing else uses it.")
			return nil
		}}))

	reg.AddCommand(places(&cobra.Command{Use: "check <host or image>", Short: "Ask a registry whether it takes the login, or whether an image can be read", Args: cobra.ExactArgs(1),
		Example: "  kild registry check ghcr.io\n  kild registry check ghcr.io/acme/app:1.2 --project shop",
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := registryPlace(cmd)
			if err != nil {
				return err
			}
			q, id := url.Values{}, ""
			if l, err := r.find(args[0]); err == nil {
				id = l.ID
			} else if isRegistryHost(args[0]) {
				return err
			} else {
				l, _, err := r.list(url.Values{"image": {args[0]}})
				if err != nil {
					return err
				}
				if l.For == nil || l.For.LoginID == "" {
					host := args[0]
					if l.For != nil {
						host = l.For.Host
					}
					if l.For != nil && l.For.Own {
						return &cliError{What: host + " is Kild's own registry", Why: "Kild signs in to it by itself.", Fix: "Nothing to do.", Code: "own_registry"}
					}
					return &cliError{What: "No login fits " + args[0], Why: "It is asked for without one, for " + r.name + ".", Fix: "If the image is private, add a login:", Cmd: "kild registry add " + host + r.flags, Code: "not_found"}
				}
				id, q = l.For.LoginID, url.Values{"image": {args[0]}}
			}
			var res apiRegistryCheck
			if err := r.c.do(cmd.Context(), http.MethodPost, "/v1/registry-logins/"+url.PathEscape(id)+"/check", q, nil, &res); err != nil {
				return err
			}
			return registryResult(res, "Replace the token with kild registry add, or see the logins with kild registry ls"+r.flags+".")
		}}))
	return reg
}

// connectGitHub signs in with GitHub's device flow, which the server runs.
func (r *registryScope) connectGitHub(path, img string) error {
	type flow struct {
		ID              string `json:"id"`
		State           string `json:"state"`
		UserCode        string `json:"userCode"`
		VerificationURL string `json:"verificationUrl"`
		IntervalMs      int64  `json:"intervalMs"`
		Code            string `json:"code"`
		Message         string `json:"message"`
		Login           *struct {
			Username string `json:"username"`
		} `json:"login"`
	}
	var f flow
	ctx := r.cmd.Context()
	if err := r.c.do(ctx, http.MethodPost, "/v1/registry-logins/github", nil, map[string]string{"scope": r.kind, "scopeId": r.id, "path": path, "image": img}, &f); err != nil {
		return err
	}
	stderr.step("github", gInfo, "Open "+f.VerificationURL+" and type this code:")
	stderr.printf("\n   %s\n\n", stderr.paint(rBold, f.UserCode))
	if interactive() {
		_ = openBrowser(f.VerificationURL) // the address is above
	}
	for f.State == "waiting" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(max(f.IntervalMs, 1000)) * time.Millisecond):
		}
		if err := r.c.do(ctx, http.MethodGet, "/v1/registry-logins/github/"+url.PathEscape(f.ID), nil, nil, &f); err != nil {
			return err
		}
	}
	if f.State != "connected" {
		return &cliError{What: "GitHub is not connected", Why: f.Message, Fix: "Start again, or use a token:", Cmd: "kild registry add ghcr.io" + r.flags, Code: f.Code}
	}
	if flagJSON {
		return printJSON(f)
	}
	who := ""
	if f.Login != nil {
		who = " as " + f.Login.Username
	}
	stdout.step("connected", gOK, "ghcr.io"+who+stdout.dot()+"for "+r.name)
	stdout.note("", f.Message)
	return nil
}
