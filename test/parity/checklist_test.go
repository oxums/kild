package parity

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Item is one checklist entry (checklist.json).
type Item struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Row    string `json:"row"`   // the docs/11 "Railway parity summary" row it belongs to
	Phase  string `json:"phase"` // P1, P2, P3, P4
	Area   string `json:"area"`  // P1: the area that built it; P2: the docs/23 agent
	Status string `json:"status"`
	Issue  string `json:"issue"`
	Go     string `json:"go,omitempty"`
	UI     string `json:"ui,omitempty"`
	Note   string `json:"note,omitempty"`
}

var checklist = func() map[string]Item {
	raw, err := os.ReadFile("checklist.json")
	if err != nil {
		panic("parity: reading test/parity/checklist.json: " + err.Error())
	}
	var doc struct{ Items []Item }
	if err := json.Unmarshal(raw, &doc); err != nil {
		panic("parity: test/parity/checklist.json is not valid: " + err.Error())
	}
	out := map[string]Item{}
	for _, it := range doc.Items {
		if _, dup := out[it.ID]; dup {
			panic("parity: duplicate checklist id " + it.ID)
		}
		out[it.ID] = it
	}
	return out
}()

// item gates a test on its checklist entry: pending and out-of-scope items
// skip, and without KILD_PARITY=1 every server test skips. It returns the
// signed-in owner.
func item(t *testing.T, id string) *client {
	t.Helper()
	it, ok := checklist[id]
	if !ok {
		t.Fatalf("%s is not in test/parity/checklist.json: add it, or fix the id", id)
	}
	switch it.Status {
	case "pending":
		t.Skipf("pending: %s (%s) — enable in test/parity/checklist.json when it lands", it.Area, it.Issue)
	case "out-of-scope":
		t.Skipf("out of scope until %s", it.Phase)
	}
	if !enabled {
		t.Skip("needs a running kild: " + runHint)
	}
	return owner
}

// unwritten marks a pending item's test that has no body yet: flipping the
// item to active without writing the test fails instead of passing empty.
func unwritten(t *testing.T) {
	t.Helper()
	t.Fatal("this checklist item is active but its test is not written: write it in test/parity")
}

var metaTests = []string{"TestChecklistDrift"}

// TestChecklistDrift keeps checklist.json, the Go tests, the Playwright specs
// and the docs/11 parity table in step. It needs no server.
func TestChecklistDrift(t *testing.T) {
	logSummary(t)
	phases := []string{"P1", "P2", "P2b", "P3", "P4"}
	statuses := []string{"active", "pending", "out-of-scope"}
	for id, it := range checklist {
		if it.Title == "" || it.Row == "" || it.Area == "" || it.Issue == "" {
			t.Errorf("%s: title, row, area and issue are required", id)
		}
		if !slices.Contains(phases, it.Phase) || !slices.Contains(statuses, it.Status) {
			t.Errorf("%s: phase %q / status %q not one of %v / %v", id, it.Phase, it.Status, phases, statuses)
		}
		if it.Status == "out-of-scope" && (it.Go != "" || it.UI != "") {
			t.Errorf("%s: out-of-scope items have no tests", id)
		}
		if it.Status != "out-of-scope" && it.Go == "" && it.UI == "" {
			t.Errorf("%s: needs a Go test (go), a Playwright spec (ui) or both", id)
		}
		// P3 and P4 are being built (docs/28, docs/33). A P4 item is out of scope until its package turns it on.
		if it.Phase == "P4" && it.Status == "pending" || it.Phase != "P3" && it.Phase != "P4" && it.Status == "out-of-scope" {
			t.Errorf("%s: P4 items are active or out-of-scope, and items before P3 are never out-of-scope", id)
		}
	}

	// Go: every Test function maps to exactly the ids that name it, and back.
	calls := goItemCalls(t) // test function → ids it gates on
	named := map[string]string{}
	for fn, ids := range calls {
		if slices.Contains(metaTests, fn) || fn == "TestMain" {
			continue
		}
		if len(ids) != 1 {
			t.Errorf("%s: call item(t, id) exactly once (found %v)", fn, ids)
			continue
		}
		it, ok := checklist[ids[0]]
		switch {
		case !ok:
			t.Errorf("%s gates on %q, which is not in checklist.json", fn, ids[0])
		case it.Go != fn:
			t.Errorf("%s gates on %s, but checklist.json names %q as its test", fn, ids[0], it.Go)
		}
		named[ids[0]] = fn
	}
	for id, it := range checklist {
		if it.Go != "" && named[id] == "" {
			t.Errorf("%s: checklist.json names %s, which does not exist (or does not call item(t, %q))", id, it.Go, id)
		}
	}

	// Playwright: parity("id", …) calls in web/e2e/parity/tests.
	specs, _ := filepath.Glob("../../web/e2e/parity/tests/*.spec.ts")
	if len(specs) == 0 {
		t.Error("no Playwright specs in web/e2e/parity/tests")
	}
	inUI := map[string]bool{}
	re := regexp.MustCompile(`parity\(\s*"([^"]+)"`)
	for _, f := range specs {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			it, ok := checklist[m[1]]
			if !ok || it.UI == "" {
				t.Errorf("%s: parity(%q) is not a checklist item with a ui spec", filepath.Base(f), m[1])
			}
			inUI[m[1]] = true
		}
	}
	for id, it := range checklist {
		if it.UI != "" && !inUI[id] {
			t.Errorf("%s: checklist.json promises a ui spec (%q) but no parity(%q, …) exists", id, it.UI, id)
		}
	}

	// Docs: every row of the parity table has items, and every item's row is in the table.
	rows := parityRows(t)
	covered := map[string]bool{}
	for id, it := range checklist {
		if !slices.Contains(rows, it.Row) {
			t.Errorf("%s: row %q is not in docs/11-platform-core.md's parity table", id, it.Row)
		}
		covered[it.Row] = true
	}
	for _, r := range rows {
		if !covered[r] {
			t.Errorf("docs/11 parity row %q has no checklist items", r)
		}
	}
}

func goItemCalls(t *testing.T) map[string][]string {
	fset := token.NewFileSet()
	files, _ := filepath.Glob("*_test.go")
	out := map[string][]string{}
	for _, f := range files {
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			ids := []string{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 2 {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "item" {
					return true
				}
				if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					s, _ := strconv.Unquote(lit.Value)
					ids = append(ids, s)
				} else {
					ids = append(ids, fmt.Sprintf("<non-literal at %s>", fset.Position(call.Pos())))
				}
				return true
			})
			out[fn.Name.Name] = ids
		}
	}
	return out
}

// parityRows reads the feature column of docs/11's "Railway parity summary" table.
func parityRows(t *testing.T) []string {
	b, err := os.ReadFile("../../docs/11-platform-core.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(b), "## Railway parity summary")
	if !ok {
		t.Fatal(`docs/11-platform-core.md has no "## Railway parity summary" section`)
	}
	var rows []string
	for _, line := range strings.Split(after, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "## ") {
			break
		}
		if !strings.HasPrefix(line, "|") || strings.HasPrefix(line, "|---") || strings.HasPrefix(line, "| Feature") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		rows = append(rows, strings.TrimSpace(cells[0]))
	}
	return rows
}

// logSummary prints the counts and the pending items by area (go test -v, or just parity-status).
func logSummary(t *testing.T) {
	count := map[string]int{}
	var pending []string
	for _, it := range checklist {
		count[it.Status]++
		if it.Status == "pending" {
			pending = append(pending, fmt.Sprintf("%-8s %-28s %s", it.Area, it.ID, it.Issue))
		}
	}
	slices.Sort(pending)
	t.Logf("%d items: %d active, %d pending, %d out-of-scope", len(checklist), count["active"], count["pending"], count["out-of-scope"])
	for _, p := range pending {
		t.Log("pending  " + p)
	}
}
