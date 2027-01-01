package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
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
