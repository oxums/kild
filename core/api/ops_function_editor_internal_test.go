package api

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/functions"
)

func TestApplyWorkcopy(t *testing.T) {
	sp := functions.Spec{Entry: "index.ts", Files: []functions.File{{Path: "index.ts", Content: "a"}, {Path: "lib/u.ts", Content: "b"}}}
	got, err := applyWorkcopy(sp, FunctionWorkcopyPut{
		Files:  []functions.File{{Path: "lib/u.ts", Content: "b2"}, {Path: "new.ts", Content: "n"}},
		Rename: map[string]string{"index.ts": "main.ts"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Entry != "main.ts" {
		t.Fatalf("the entry did not follow its rename: %q", got.Entry)
	}
	want := []functions.File{{Path: "main.ts", Content: "a"}, {Path: "lib/u.ts", Content: "b2"}, {Path: "new.ts", Content: "n"}}
	if !slices.Equal(got.Files, want) {
		t.Fatalf("files %+v", got.Files)
	}
	if len(sp.Files) != 2 || sp.Files[0].Path != "index.ts" {
		t.Fatal("the input spec was changed")
	}
	got, _ = applyWorkcopy(got, FunctionWorkcopyPut{Delete: []string{"main.ts"}})
	if got.Entry != "lib/u.ts" {
		t.Fatalf("deleting the entry should pick the first file, got %q", got.Entry)
	}
	if _, err := applyWorkcopy(sp, FunctionWorkcopyPut{Rename: map[string]string{"nope.ts": "x.ts"}}); err == nil {
		t.Fatal("renaming a missing file was accepted")
	}
	if _, err := applyWorkcopy(sp, FunctionWorkcopyPut{Rename: map[string]string{"index.ts": "lib/u.ts"}}); err == nil {
		t.Fatal("renaming onto an existing file was accepted")
	}
	whole := functions.Spec{Entry: "x.ts", Files: []functions.File{{Path: "x.ts"}}}
	if got, _ := applyWorkcopy(sp, FunctionWorkcopyPut{Spec: &whole}); !slices.Equal(got.Files, whole.Files) {
		t.Fatal("spec did not replace the working copy")
	}
}

func TestChangedPathsAndSameCode(t *testing.T) {
	a := functions.Spec{Files: []functions.File{{Path: "a", Content: "1"}, {Path: "b", Content: "2"}}}
	b := functions.Spec{Files: []functions.File{{Path: "a", Content: "1"}, {Path: "b", Content: "3"}, {Path: "c"}}}
	if got := changedPaths(a, b); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("changed %v", got)
	}
	if got := changedPaths(b, a); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("removed %v", got)
	}
	bin := functions.Spec{Files: []functions.File{{Path: "a", Content: "1", Encoding: functions.EncodingBase64}, {Path: "b", Content: "2"}}}
	if got := changedPaths(a, bin); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("encoding change %v", got)
	}
	if got, _ := applyWorkcopy(a, FunctionWorkcopyPut{Files: []functions.File{{Path: "b", Content: "AAE=", Encoding: functions.EncodingBase64}}}); !got.Files[1].Binary() {
		t.Fatal("applyWorkcopy dropped the encoding")
	}
	x, y := a, a
	y.Tier = functions.TierIsolate
	if !sameCode(x, y) {
		t.Fatal("Kild's own tier counted as an edit")
	}
}

func TestAgentPrompt(t *testing.T) {
	p := agentPrompt("api", "res_1", FunctionAgentAsk{Text: "add a route", File: "index.ts"}, FunctionWorkcopy{Version: 42, Spec: functions.Spec{Entry: "index.ts", Files: []functions.File{{Path: "index.ts", Content: "export default {}"}, {Path: "add.wasm", Content: "AGFzbQE=", Encoding: functions.EncodingBase64}}}})
	if strings.Contains(p, "AGFzbQE=") || !strings.Contains(p, `<file path="add.wasm" binary bytes=5/>`) {
		t.Errorf("binary file in prompt: %s", p)
	}
	for _, want := range []string{"put-function-workcopy", "baseVersion", "version 42", `<file path="index.ts">`, "export default {}", "My request: add a route", "cannot deploy"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

// saveAs runs one save against cur like putWorkcopy does and returns the working copy after it.
func saveAs(t *testing.T, cur FunctionWorkcopy, in FunctionWorkcopyPut, client string, now time.Time) (FunctionWorkcopy, error) {
	t.Helper()
	d, err := nextWorkcopy(cur, in, "test!", client, now)
	if err != nil || d == nil {
		return cur, err
	}
	return FunctionWorkcopy{Spec: d.Spec, Version: d.Version, Client: d.Client, Session: d.Session, UpdatedAt: &now, changed: d.Changed}, nil
}

// jsRound is what a JavaScript client sends back for a version it parsed from JSON (a float64).
func jsRound(v int64) int64 { return int64(float64(v)) }

func isConflict(err error) bool {
	var p *Problem
	return errors.As(err, &p) && p.Code == "workcopy_changed"
}

// The owner's bug: VS Code saved index.ts twice and the second save "changed elsewhere (by vscode)".
func TestWorkcopySelfConflict(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 123456789, time.UTC)
	cur := FunctionWorkcopy{Spec: functions.Spec{Entry: "index.ts", Files: []functions.File{{Path: "index.ts", Content: "v0"}}}}
	save := func(content string, base int64, session string) error {
		t.Helper()
		next, err := saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "index.ts", Content: content}}, BaseVersion: &base, Client: "vscode", Session: session}, "vscode", now)
		if err == nil {
			cur = next
		}
		now = now.Add(time.Millisecond)
		return err
	}
	for i, c := range []string{"v1", "v2", "v3"} {
		if err := save(c, jsRound(cur.Version), "tab-a"); err != nil {
			t.Fatalf("save %d conflicted with itself: %v", i+1, err)
		}
	}
	if cur.Version > maxSafeVersion {
		t.Fatalf("version %d is not exact in JavaScript", cur.Version)
	}
	// Two saves in flight from one tab both send the version before them: no conflict either.
	base := cur.Version
	if err := save("v4", base, "tab-a"); err != nil {
		t.Fatal(err)
	}
	if err := save("v5", base, "tab-a"); err != nil {
		t.Fatalf("same tab, stale base: %v", err)
	}
	// A record from before the fix: nanosecond version, rounded by the client.
	cur.Version, cur.changed = now.UnixNano(), nil
	if err := save("v6", jsRound(cur.Version), ""); err != nil {
		t.Fatalf("old record: %v", err)
	}
}

func TestWorkcopyMergeAndConflict(t *testing.T) {
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cur := FunctionWorkcopy{Version: 0, Spec: functions.Spec{Entry: "index.ts", Files: []functions.File{{Path: "index.ts", Content: "a"}, {Path: "lib.ts", Content: "b"}}}}
	cur, err := saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "index.ts", Content: "a1"}}}, "vscode", now)
	if err != nil {
		t.Fatal(err)
	}
	start := cur.Version // both editors are here
	now = now.Add(10 * time.Second)
	cur, err = saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "lib.ts", Content: "dash"}}, BaseVersion: &start, Session: "dash"}, "dashboard", now)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	// VS Code (still on start) saves another file: merges.
	merged, err := saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "index.ts", Content: "a2"}}, BaseVersion: &start, Session: "vs"}, "vscode", now)
	if err != nil || merged.Spec.Files[0].Content != "a2" || merged.Spec.Files[1].Content != "dash" {
		t.Fatalf("merge: %v %+v", err, merged.Spec.Files)
	}
	// The same content as now: a no-op, whatever the base.
	if same, err := saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "lib.ts", Content: "dash"}}, BaseVersion: &start, Session: "vs"}, "vscode", now); err != nil || same.Version != cur.Version {
		t.Fatalf("no-op save: %v, version %d → %d", err, cur.Version, same.Version)
	}
	// VS Code (still on start) saves the file the dashboard changed: a real conflict, said plainly.
	_, err = saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "lib.ts", Content: "mine"}}, BaseVersion: &start, Session: "vs"}, "vscode", now)
	if !isConflict(err) {
		t.Fatalf("want a conflict, got %v", err)
	}
	for _, want := range []string{"lib.ts", "in the dashboard's Code tab", "10 s ago", "overwrite theirs"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("conflict text lacks %q: %s", want, err)
		}
	}
	if strings.Contains(err.Error(), "baseVersion") {
		t.Errorf("conflict text talks API: %s", err)
	}
	// Overwrite theirs: the same save without a base wins.
	over, err := saveAs(t, cur, FunctionWorkcopyPut{Files: []functions.File{{Path: "lib.ts", Content: "mine"}}, Session: "vs"}, "vscode", now)
	if err != nil || over.Spec.Files[1].Content != "mine" || over.Version <= cur.Version {
		t.Fatalf("overwrite: %v %+v", err, over.Spec.Files)
	}
	// Settings (non-file fields) count as their own path.
	sp := cur.Spec
	sp.Entry = "lib.ts"
	if got := touchedPaths(cur.Spec, sp); !slices.Equal(got, []string{""}) {
		t.Fatalf("touched %v", got)
	}
}

func TestNextWorkcopyVersion(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	if v := nextWorkcopyVersion(0, now); v != now.UnixMilli() {
		t.Fatal(v)
	}
	if v := nextWorkcopyVersion(now.UnixMilli(), now); v != now.UnixMilli()+1 {
		t.Fatalf("same millisecond: %d", v)
	}
	if v := nextWorkcopyVersion(now.UnixNano(), now); v != now.UnixMilli() {
		t.Fatalf("after a nanosecond version: %d", v)
	}
}
