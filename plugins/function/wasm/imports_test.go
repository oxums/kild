package wasm

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

// The core refuses a component by capabilities.imports before a deploy, so the
// list has to be what the runner's own source says it links.
func TestImportsMatchTheRunner(t *testing.T) {
	src, err := os.ReadFile("../../../tools/f-wasm/src/engine.rs")
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`(?s)const PROVIDED: \[&str; \d+\] = \[(.*?)\];`).FindSubmatch(src)
	if list == nil {
		t.Fatal("engine.rs has no PROVIDED")
	}
	var want []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllSubmatch(list[1], -1) {
		want = append(want, string(m[1]))
	}
	b := newBench(t, "")
	c := b.caps()
	var got []string
	for _, p := range c.Imports {
		name, version, ok := strings.Cut(p, "@")
		if !ok || strings.HasPrefix(version, "0.3") {
			t.Errorf("%s: want a version, and nothing of WASI 0.3 while wasi03 is off", p)
		}
		got = append(got, name)
	}
	slices.Sort(want)
	slices.Sort(got)
	got = slices.Compact(got) // wasi:config has two versions
	if !slices.Equal(got, want) {
		t.Errorf("capabilities.imports has %v, engine.rs links %v", got, want)
	}
	if !slices.Equal(c.Presets, presets.IDs()) {
		t.Errorf("presets %v", c.Presets)
	}
}
