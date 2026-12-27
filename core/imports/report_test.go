package imports

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

var reportDay = time.Date(2026, 12, 27, 23, 0, 0, 0, time.UTC)

func TestReportText(t *testing.T) {
	name, text := ImportReport{From: "railway", Project: "My Project", LeftOut: []string{"worker"},
		Failed: []Unmapped{
			{"web: build command", "Kild has no separate build command: its builders (Railpack, Dockerfile) detect the build. Fix: put `TOKEN=hunter2 npm run build --env=prod` in the package's build script."},
			{"Volumes", "Railway's API did not list them. Fix: add them."},
			{"web: domain a.example.com", "Added later."},
		},
		Notes: []string{"web: gets a generated Kild domain"}}.Text(reportDay)
	if name != "kild-import-railway-my-project-2026-12-27.txt" {
		t.Error(name)
	}
	want := `Kild import: what is left to do

Platform:      Railway
Project:       My Project
Date:          2026-12-27
Not imported:  3
To check:      1
Left out:      1

Put an x between the brackets when a line is done. Values of variables are not
in this file.

NOT IMPORTED: DO THESE BY HAND
==============================

web
---

  1. [ ] build command
         Why:     Kild has no separate build command: its builders (Railpack,
                  Dockerfile) detect the build.
         By hand: put ` + "`TOKEN=... npm run build --env=prod`" + ` in the package's
                  build script.

  2. [ ] domain a.example.com
         Why:     Added later.

The project as a whole
----------------------

  3. [ ] Volumes
         Why:     Railway's API did not list them.
         By hand: add them.

IMPORTED, BUT CHECK THESE
=========================

[ ] web: gets a generated Kild domain

LEFT OUT BY YOU
===============

[ ] worker
`
	if text != want {
		t.Errorf("got:\n%s", text)
	}
}

func TestReportTextOddNames(t *testing.T) {
	safe := regexp.MustCompile(`^kild-import-[a-z0-9-]+-2026-12-27\.txt$`)
	for project, want := range map[string]string{
		"":                        "kild-import-heroku-2026-12-27.txt",
		"магазин":                 "kild-import-heroku-2026-12-27.txt",
		`..\..\CON:<a>|"b"?*/x `:  "kild-import-heroku-con-a-b-x-2026-12-27.txt",
		"a\r\nb":                  "kild-import-heroku-a-b-2026-12-27.txt",
		strings.Repeat("é-x", 90): "",
	} {
		name, text := ImportReport{From: "heroku", Project: project, Failed: []Unmapped{{"we\u202eb\n[ ] fake: \x1b[31mdata\x00", "wh\ny. Fix: d\to"}}}.Text(reportDay)
		if want != "" && name != want || !safe.MatchString(name) || len(name) > 100 {
			t.Errorf("%q: %q", project, name)
		}
		if strings.ContainsAny(text, "\x1b\x00\u202e\r") || strings.Contains(text, "\n[ ] fake") || !utf8.ValidString(text) {
			t.Errorf("%q", text)
		}
	}
}

func TestReportTextEmptyAndMany(t *testing.T) {
	if _, text := (ImportReport{From: "spin"}).Text(reportDay); !strings.Contains(text, "Nothing: everything was carried over.") || strings.Contains(text, "[ ]") {
		t.Error(text)
	}
	var r ImportReport
	for i := range 500 {
		r.Failed = append(r.Failed, Unmapped{fmt.Sprintf("service-%d: data", i%50), strings.Repeat("слово ", 40) + "Fix: do it."})
	}
	_, text := r.Text(reportDay)
	if n := strings.Count(text, ". [ ] data"); n != 500 || !strings.Contains(text, "\n500. [ ] data") {
		t.Errorf("%d lines", n)
	}
	for _, l := range strings.Split(text, "\n") {
		if utf8.RuneCountInString(l) > reportWidth {
			t.Fatalf("too long: %q", l)
		}
	}
}

// No importer puts the value of a variable into its report, and the file has none either.
func TestReportHasNoValues(t *testing.T) {
	const secret = "hunter2-value"
	railway, err := FromRailway(&RailwayProject{Name: "shop", Services: []RailwayService{
		{Name: "Postgres", Image: "postgres:16", Variables: map[string]string{"POSTGRES_PASSWORD": secret}},
		{Name: "web", Repo: "acme/web", BuildCommand: "API_KEY=" + secret + " npm run build", Region: "eu", Variables: map[string]string{"KEY": secret, "RAILWAY_X": secret},
			ServiceDomains: []RailwayDomain{{Domain: "web.up.railway.app"}}, CustomDomains: []RailwayDomain{{Domain: "acme.com"}}, Mounts: []RailwayMount{{Volume: "data", MountPath: "/data"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	heroku, err := FromHeroku(HerokuInput{Procfile: "web: npm start", ConfigVars: "DATABASE_URL=postgres://u:" + secret + "@h/d\nKEY=" + secret,
		AppJSON: `{"name":"shop","env":{"A":{"value":"` + secret + `"},"B":{"required":true}},"addons":["heroku-postgresql","papertrail"],"buildpacks":[{"url":"heroku/nodejs"}],
			"formation":{"web":{"quantity":0}},"scripts":{"postdeploy":"KEY='` + secret + `' curl https://me:` + secret + `@acme.com/?token=` + secret + ` --api-token ` + secret + ` -H 'Authorization: Bearer ` + secret + `'"}}`})
	if err != nil {
		t.Fatal(err)
	}
	caprover, err := FromCapRover(CapRoverInput{AppName: "wiki", Values: map[string]string{"cap_pass": secret}, Definition: `
captainVersion: 4
services:
  $$cap_appname:
    image: acme/wiki
    environment: { PASS: $$cap_pass }
    volumes: ["/srv/$$cap_pass:/in/$$cap_pass"]
    ports: ["80:80"]
caproverOneClickApp:
  variables: [{ id: $$cap_pass }, { id: $$cap_mail }]
  instructions: { end: "Open $$cap_appname and sign in with $$cap_pass." }
`})
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Join(caprover.Notes, " "); !strings.Contains(n, "Open wiki and sign in with <value of cap_pass>.") {
		t.Error(n)
	}
	if fmt.Sprint(caprover.Unmapped, caprover.Notes) != strings.ReplaceAll(fmt.Sprint(caprover.Unmapped, caprover.Notes), secret, "") {
		t.Errorf("a value in %v %v", caprover.Unmapped, caprover.Notes)
	}
	for _, r := range []*Result{railway, heroku, caprover} {
		if len(r.Unmapped) < 2 || len(r.Notes) == 0 || r.Project == "" || !strings.Contains(r.Source, secret) {
			t.Fatalf("%s tests nothing: %+v", r.From, r)
		}
		if _, text := (ImportReport{From: r.From, Project: r.Project, Failed: r.Unmapped, Notes: r.Notes}).Text(reportDay); strings.Contains(text, secret) {
			t.Errorf("%s: a value in\n%s", r.From, text)
		}
	}
}
