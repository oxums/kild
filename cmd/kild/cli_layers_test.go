package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/api"
	"github.com/lu2000luk/kild/core/layers"
)

func quietly(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b bytes.Buffer
	out, errs, yes := stdout, stderr, flagYes
	stdout, stderr = &tw{w: &b, width: 160}, &tw{w: &b, width: 160}
	t.Cleanup(func() { stdout, stderr, flagYes = out, errs, yes })
	return &b
}

func errCode(err error) string {
	var e *cliError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// clean shows what goes, and nothing is deleted without an answer.
func TestCacheClean(t *testing.T) {
	b := quietly(t)
	preview := api.LayerPreview{Token: "clean_1", Layers: 2, Total: 9, Bytes: 5 << 30, Items: []api.Layer{{Kind: layers.Deps, Label: "npm ci", Bytes: 1 << 30, Never: true, Users: []api.LayerUser{{Project: "shop", Service: "web"}}}},
		Stays: []api.LayerStays{{Why: "below", Layers: 3}}, Slower: []api.LayerSlower{{Service: "web", Ms: 61_000}}}
	var asked, ran map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/cache/cleanup/preview" {
			_ = json.NewDecoder(r.Body).Decode(&asked)
			_ = json.NewEncoder(w).Encode(preview)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&ran)
		_ = json.NewEncoder(w).Encode(api.LayerFreed{Deleted: 1, FreedBytes: 7, Kept: 1})
	})
	f := cleanFlags{unused: "30d", kinds: []string{"folder=keep", "app=12h"}, dry: true}
	if err := runCacheClean(t.Context(), c, f); err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(asked); string(raw) != `{"kinds":{"app":12,"folder":-1},"unusedHours":720}` {
		t.Errorf("asked %s", raw)
	}
	for _, want := range []string{"npm ci", "shop/web", "never", "2 of 9 layers go, which frees 5", "other layers stand on them", "build of web takes about 1m1s longer"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
	f.dry = false
	if err := runCacheClean(t.Context(), c, f); errCode(err) != "confirmation_required" || ran != nil {
		t.Errorf("deleted without an answer: %v %v", err, ran)
	}
	flagYes = true
	if err := runCacheClean(t.Context(), c, f); err != nil || ran["token"] != "clean_1" || !strings.Contains(b.String(), "1 did not go") {
		t.Errorf("%v %v\n%s", err, ran, b)
	}
	// Every layer asks for words, also with --yes.
	preview.Confirm, ran = "delete everything", nil
	if err := runCacheClean(t.Context(), c, f); errCode(err) != "confirmation_required" || ran != nil {
		t.Errorf("%v %v", err, ran)
	}
	f.confirm = "delete everything"
	if err := runCacheClean(t.Context(), c, f); err != nil || ran["confirm"] != "delete everything" {
		t.Errorf("%v %v", err, ran)
	}
	for _, bad := range []cleanFlags{{}, {unused: "5m"}, {unused: "x"}, {kinds: []string{"deps"}}} {
		if err := runCacheClean(t.Context(), c, bad); errCode(err) != "bad_flag" {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

func TestCacheRulesFile(t *testing.T) {
	b := quietly(t)
	var saved map[string]any
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(api.LayerRulesView{MaxAgeMs: 30 * 24 * 3_600_000, BuilderBytes: 20 << 30, Limits: map[string]int64{"deps": 1 << 30},
				Rules: []layers.Rule{{ID: "a", Kind: layers.Deps, Hours: 1440, MaxBytes: 2 << 30, PerProject: true}, {ID: "b", Never: true, Previews: true}}})
		case http.MethodPost:
			_ = json.NewEncoder(w).Encode(api.LayerRulesEffect{Layers: 3, Bytes: 10})
		default:
			_ = json.NewDecoder(r.Body).Decode(&saved)
			_, _ = w.Write([]byte("{}"))
		}
	})
	if err := runCacheRules(t.Context(), c, ""); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"keep deps for 60 days after the last use, up to 2", "per project", "keep all layers of previews for good", "keep everything else for 30 days", "at most 20"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b)
		}
	}
	file := filepath.Join(t.TempDir(), "rules.json")
	write := func(s string) { _ = os.WriteFile(file, []byte(s), 0o600) }
	write(`{"rules":[{"id":"a","hours":5}],"maxBytes":7}`)
	if err := setCacheRules(t.Context(), c, "prj_1", file, ""); errCode(err) != "confirmation_required" || saved != nil {
		t.Errorf("%v %v", err, saved)
	}
	flagYes = true
	if err := setCacheRules(t.Context(), c, "prj_1", file, ""); err != nil || saved["projectId"] != "prj_1" || saved["maxBytes"] != nil {
		t.Errorf("%v %v", err, saved)
	}
	write(`{"rulez":[]}`)
	if err := setCacheRules(t.Context(), c, "", file, ""); errCode(err) != "bad_flag" {
		t.Errorf("%v", err)
	}
}
