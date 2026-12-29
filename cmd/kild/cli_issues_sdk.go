package main

// kild issues key and kild issues sourcemaps: errors from Sentry's SDKs (core/api ops_issues_sdk.go, D384).

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func issueKeyCmd() *cobra.Command {
	var on, off, renew, endOld, everyPage bool
	var origins []string
	c := &cobra.Command{Use: "key [service]", Short: "The DSN of a service: take errors from Sentry's SDKs, or stop", Args: cobra.MaximumNArgs(1),
		Long: "Shows what to give a Sentry SDK as SENTRY_DSN so that its errors arrive in Kild, and what arrived so far. " +
			"Turning it on needs no deployment. The key in it is public: every visitor of a page with the SDK has it, and it can only add errors to this service.",
		Example: `  kild issues key web --on
  kild issues key web --origins https://shop.example.com,https://www.example.com
  kild issues key web --any-origin
  kild issues key web --renew             # the old key works for a while longer
  kild issues key web --renew --end-old   # and here it does not
  kild issues key web --off`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if on && off || everyPage && len(origins) > 0 {
				return &cliError{What: "These exclude each other", Why: "--on and --off, and --origins and --any-origin, say opposite things.", Fix: "Pass one of them.", Code: "usage"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			_, _, r, err := s.service(firstOr(args, ""))
			if err != nil {
				return err
			}
			change := map[string]any{}
			if on || off {
				change["enabled"] = on
			}
			if renew {
				change["renew"] = true
			}
			if endOld {
				change["endOld"] = true
			}
			if everyPage {
				change["origins"] = []string{}
			} else if len(origins) > 0 {
				change["origins"] = origins
			}
			if endOld {
				rerun := "kild issues key " + quoteArg(r.Name) + " --end-old"
				if renew {
					rerun += " --renew"
				}
				if err := confirmDanger("ending the old key of "+r.Name+", so that pages and deployments that still have it lose their errors", r.Name, rerun); err != nil {
					return err
				}
			}
			method, body := http.MethodGet, any(nil)
			if len(change) > 0 {
				method, body = http.MethodPost, change
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), method, "/v1/services/"+url.PathEscape(r.ID)+"/errors-key", nil, body, &raw); err != nil {
				return err
			}
			var v struct {
				Enabled     bool      `json:"enabled"`
				DSN         string    `json:"dsn"`
				OldKeyUntil time.Time `json:"oldKeyUntil"`
				Origins     []string  `json:"origins"`
				Warnings    []string  `json:"warnings"`
				Counts      struct {
					Received, Ignored, Limited, Refused, Broken int64
					LastAt                                      time.Time
				} `json:"counts"`
			}
			if done, err := rawOut(raw, &v); done || err != nil {
				return err
			}
			if !v.Enabled {
				stdout.step("off", gWarn, r.Name+" takes no errors from SDKs. Turn it on: kild issues key "+quoteArg(r.Name)+" --on")
				return nil
			}
			stdout.step("on", gOK, r.Name+" takes errors from Sentry's SDKs")
			if v.DSN != "" {
				_, _ = fmt.Fprintln(stdout.w, "SENTRY_DSN="+oneLine(v.DSN, 500))
			}
			if len(v.Origins) > 0 {
				stdout.step("pages", gOK, "only "+oneLine(strings.Join(v.Origins, ", "), 1000))
			}
			if !v.OldKeyUntil.IsZero() {
				stdout.step("old key", gOK, "works until "+v.OldKeyUntil.Local().Format("Mon Jan 2 15:04"))
			}
			n := v.Counts
			say := "nothing arrived since Kild started"
			if n.Received+n.Ignored+n.Limited+n.Refused+n.Broken > 0 {
				say = fmt.Sprintf("since Kild started %d taken, %d no errors, %d told to wait, %d refused, %d not readable", n.Received, n.Ignored, n.Limited, n.Refused, n.Broken)
			}
			stdout.step("arrived", gOK, say)
			for _, w := range v.Warnings {
				stderr.step("check", gWarn, oneLine(w, 600))
			}
			return nil
		}}
	f := c.Flags()
	f.BoolVar(&on, "on", false, "take errors from SDKs")
	f.BoolVar(&off, "off", false, "stop: the address answers 404")
	f.BoolVar(&renew, "renew", false, "make a new key; the old one works for issues.sdk.key_overlap longer")
	f.BoolVar(&endOld, "end-old", false, "the key from before a renewal stops working now")
	f.StringSliceVar(&origins, "origins", nil, "pages that may send, such as https://shop.example.com")
	f.BoolVar(&everyPage, "any-origin", false, "every page may send")
	return c
}

var reScriptMap = regexp.MustCompile(`(?i)\.[cm]?js\.map$`)

func issueMapsCmd() *cobra.Command {
	maps := &cobra.Command{Use: "sourcemaps", Short: "Source maps: what turns errors of built scripts back into your code"}
	var service, deployment, prefix string
	upload := &cobra.Command{Use: "upload <folder>", Short: "Upload the source maps of a build (.js.map) to a deployment", Args: cobra.ExactArgs(1),
		Long: "Kild finds source maps in a service's image and in a static site by itself. This is for builds that take them out of the image, or are made elsewhere. " +
			"They are never served to visitors.",
		Example: `  kild issues sourcemaps upload dist --service web
  kild issues sourcemaps upload .next/static --prefix /_next/static --deployment dep_01jx`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var files []string
			err := filepath.WalkDir(args[0], func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() && d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				if d.Type().IsRegular() && reScriptMap.MatchString(d.Name()) {
					files = append(files, p)
				}
				return nil
			})
			if err != nil {
				return &cliError{What: "Can't read " + args[0], Why: err.Error(), Fix: "Pass the folder your build writes to, such as dist.", Code: "usage"}
			}
			if len(files) == 0 {
				return &cliError{What: "No source maps in " + args[0], Why: "There is no .js.map file in it or below it.", Fix: "Turn them on in your build (Vite: build.sourcemap 'hidden', Next.js: productionBrowserSourceMaps), build again, and pass the folder it writes to.", Code: "not_found"}
			}
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			if deployment, err = s.mapsOf(cmd.Context(), service, deployment); err != nil {
				return err
			}
			sent := []json.RawMessage{}
			for _, p := range files {
				b, err := os.ReadFile(p)
				if err != nil {
					return &cliError{What: "Can't read " + p, Why: err.Error(), Fix: "Check that you may read the file, then run it again: what was sent is replaced.", Code: "io"}
				}
				rel, err := filepath.Rel(args[0], p)
				if err != nil {
					return err
				}
				if !json.Valid(b) {
					return &cliError{What: p + " is not a source map", Why: "It is not JSON.", Fix: "Build again, or leave the file out.", Code: "usage"}
				}
				name := path.Join("/", prefix, filepath.ToSlash(rel))
				var out json.RawMessage
				if err := s.c.do(cmd.Context(), http.MethodPost, "/v1/deployments/"+url.PathEscape(deployment)+"/sourcemaps", url.Values{"path": {name}}, json.RawMessage(b), &out); err != nil {
					return err
				}
				if sent = append(sent, out); !flagJSON {
					stdout.step("sent", gOK, name)
				}
			}
			if flagJSON {
				return printJSON(map[string]any{"deployment": deployment, "sourceMaps": sent})
			}
			stdout.step("done", gOK, plural(len(sent), "source map")+" for "+deployment)
			return nil
		}}
	upload.Flags().StringVar(&service, "service", "", "service: its newest deployment gets them; default: the attached one")
	upload.Flags().StringVar(&deployment, "deployment", "", "id of the deployment they are of")
	upload.Flags().StringVar(&prefix, "prefix", "", "where the folder is on the site, such as /_next/static")
	envRefFlags(upload)

	list := &cobra.Command{Use: "list [service]", Short: "The source maps Kild has of a deployment, and why some are missing", Args: cobra.MaximumNArgs(1),
		Example: `  kild issues sourcemaps list web
  kild issues sourcemaps list --deployment dep_01jx`,
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newScope(cmd)
			if err != nil {
				return err
			}
			id, err := s.mapsOf(cmd.Context(), firstOr(args, ""), deployment)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := s.c.do(cmd.Context(), http.MethodGet, "/v1/deployments/"+url.PathEscape(id)+"/sourcemaps", nil, nil, &raw); err != nil {
				return err
			}
			var v struct {
				Items []struct {
					Path  string
					Bytes int64
				}
				Read bool
				Note string
			}
			if done, err := rawOut(raw, &v); done || err != nil {
				return err
			}
			if v.Note != "" {
				stderr.step("note", gWarn, oneLine(v.Note, 600))
			}
			if len(v.Items) == 0 {
				say := id + " has no source maps. Turn them on in your build (Vite: build.sourcemap 'hidden', Next.js: productionBrowserSourceMaps), or send them: kild issues sourcemaps upload"
				if !v.Read {
					say = "The files of " + id + " were not looked at yet. That happens once it is live and its service takes errors from SDKs (kild issues key --on)"
				}
				stdout.step("none", gNone, say)
				return nil
			}
			rows := make([][]string, len(v.Items))
			for i, m := range v.Items {
				rows[i] = []string{oneLine(m.Path, 200), humanBytes(m.Bytes)}
			}
			table(stdout, []string{"SCRIPT", "SOURCE MAP"}, rows)
			return nil
		}}
	list.Flags().StringVar(&deployment, "deployment", "", "id of a deployment; default: the newest one of the service")
	envRefFlags(list)
	maps.AddCommand(verb(upload), verb(list))
	return maps
}

// mapsOf is the deployment that source maps are of: the named one, or the newest of a service.
func (s *scope) mapsOf(ctx context.Context, service, deployment string) (string, error) {
	if deployment != "" {
		return deployment, nil
	}
	_, _, r, err := s.service(service)
	if err != nil {
		return "", err
	}
	var list struct {
		Items []struct{ ID string } `json:"items"`
	}
	if err := s.c.do(ctx, http.MethodGet, "/v1/resources/"+url.PathEscape(r.ID)+"/deployments", url.Values{"limit": {"1"}}, nil, &list); err != nil {
		return "", err
	}
	if len(list.Items) == 0 {
		return "", &cliError{What: r.Name + " has no deployment yet", Why: "Source maps belong to a deployment.", Fix: "Deploy it first:", Cmd: "kild up", Code: "not_found"}
	}
	return list.Items[0].ID, nil
}
