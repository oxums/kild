package flags_test

import (
	"testing"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/flags"
)

var testFlag = flags.Define("flags-test.widget", false, flags.Beta, "Widget", "A flag for this test.")

func TestFlagLayers(t *testing.T) {
	r := config.NewResolver(config.NewMemStore(), nil)
	if testFlag.OnFor(r, "") || testFlag.OnFor(r, "p1") {
		t.Fatal("default is off")
	}
	if err := r.Set(config.Ref{Scope: config.ScopeInstance}, testFlag.Key, true, "u"); err != nil {
		t.Fatal(err)
	}
	if err := r.Set(config.Ref{Scope: config.ScopeProject, ID: "p1"}, testFlag.Key, false, "u"); err != nil {
		t.Fatal(err)
	}
	if !testFlag.OnFor(r, "") || !testFlag.OnFor(r, "p2") {
		t.Error("the instance value applies where no project overrides it")
	}
	if testFlag.OnFor(r, "p1") {
		t.Error("the project override wins over the instance value")
	}
	if !testFlag.PerProject() || testFlag.Def().Group != "Feature flags" || !testFlag.Def().Client {
		t.Errorf("Define: per project, grouped and client-visible; got %+v", testFlag.Def())
	}
}

func TestLookupAndList(t *testing.T) {
	for _, k := range []string{"flags.flags-test.widget", "flags-test.widget"} {
		if f, ok := flags.Lookup(k); !ok || f != testFlag {
			t.Errorf("Lookup(%q) = %v, %v", k, f, ok)
		}
	}
	if _, ok := flags.Lookup("nope"); ok {
		t.Error("unknown flag found")
	}
	all := flags.All()
	for i := 1; i < len(all); i++ {
		if all[i-1].Key >= all[i].Key {
			t.Fatalf("All is not sorted: %s before %s", all[i-1].Key, all[i].Key)
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("a duplicate flag must panic")
		}
	}()
	flags.Define("flags-test.widget", true, flags.Stable, "Again", "")
}
