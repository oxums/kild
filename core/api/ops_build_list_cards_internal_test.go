package api

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/assistant"
	"github.com/lu2000luk/kild/core/buildnodes"
	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/nodes"
	"github.com/lu2000luk/kild/core/registry"
)

// twoMachines are forge and berlin, which build.
type twoMachines struct{ buildnodes.Machines }

func (twoMachines) BuildPlaces() ([]nodes.BuildPlace, error) {
	return []nodes.BuildPlace{{ID: "forge", Name: "forge", Role: nodes.RoleBuilds}, {ID: "berlin", Name: "berlin", Role: nodes.RoleBuilds}}, nil
}
func (twoMachines) Name(id string) string { return id }

// The assistant changes where code is built only after somebody agreed, and to exactly
// that: the card names every machine in its order, and a list that is another one by the
// time of the click is neither overwritten nor used, and one in use by then not deleted.
func TestBuildListCards(t *testing.T) {
	w := newMentionWorld(t)
	log := slog.New(slog.DiscardHandler)
	lists := buildnodes.NewLists(w.st, w.s.cfg, log, twoMachines{})
	w.s.builders = buildnodes.New(buildnodes.Options{Config: w.s.cfg, Log: log, Machines: twoMachines{}, Dir: t.TempDir(), Lists: lists,
		Registry: func() *registry.Registry { return nil }, Changed: func(string) {}})
	p := principalFrom(w.owner)
	tools := &assistantTools{s: w.s, p: p, ids: append(slices.Clone(assistantActs), assistantConfirm...), pr: w.shop}
	card := func(name, input string, says ...string) *assistant.Approval {
		t.Helper()
		out, isErr := tools.Call(w.owner, "conv_1", callBlock(name, input))
		var pending struct{ Status, ApprovalID string }
		if isErr || json.Unmarshal([]byte(out), &pending) != nil || pending.Status != "awaiting_approval" {
			t.Fatalf("%s makes no card: %v %s", name, isErr, out)
		}
		a, err := w.s.aiState().assistant.Approval(w.owner, p.User.ID, pending.ApprovalID)
		must(t, err)
		for _, s := range says {
			if !strings.Contains(a.Title+"\n"+a.Detail, s) {
				t.Errorf("the card of %s does not say %q:\n%s\n%s", name, s, a.Title, a.Detail)
			}
		}
		return a
	}
	click := func(a *assistant.Approval, want string) {
		t.Helper()
		done, err := w.s.aiState().assistant.Decide(w.owner, p.User.ID, a.ID, true, w.s.runApproved(p, nil))
		if err != nil || done.State != want {
			t.Fatalf("%s: %+v %v", a.Operation, done, err)
		}
	}
	all := func() []buildnodes.BuildList {
		t.Helper()
		out, err := lists.All(w.owner, "*")
		must(t, err)
		return out
	}

	click(card("create-build-list", `{"body":{"name":"Fast","pool":["forge","berlin"],"strategy":"round_robin","fallbacks":["server"],"cache":"share"}}`, "Fast", "everybody", "forge, berlin", "server", "Share"), assistant.ApprovalDone)
	l := all()[0]
	if l.Name != "Fast" || l.Revision != 1 {
		t.Fatalf("it made %+v", l)
	}
	old := []*assistant.Approval{
		card("update-build-list", `{"id":"`+l.ID+`","revision":1,"body":{"name":"Fast","pool":["berlin","forge"],"strategy":"round_robin","fallbacks":["server"],"cache":"clear"}}`, "forge, berlin → berlin, forge", "Share", "Clear"),
		card("choose-build-list", `{"body":{"scope":"project","scopeId":"`+w.shop.ID+`","list":"fast"}}`, "Fast", "shop", "forge, berlin"),
	}
	l.Pool = []string{"berlin"}
	l, err := lists.Save(w.owner, l)
	must(t, err)
	for _, a := range old {
		click(a, assistant.ApprovalFailed)
	}
	project := config.Chain{{Scope: config.ScopeInstance}, {Scope: config.ScopeProject, ID: w.shop.ID}}
	if now := all()[0]; now.ID != l.ID || now.Revision != l.Revision || w.s.cfg.Resolve(buildnodes.SetList.Key, project).Value != buildnodes.DefaultList {
		t.Errorf("a card from before did something: %+v", now)
	}

	// What was agreed to is that list, also under another name.
	unused := card("delete-build-list", `{"id":"`+l.ID+`"}`, "Fast", "Nothing chose it")
	click(card("choose-build-list", `{"body":{"scope":"project","scopeId":"`+w.shop.ID+`","list":"fast"}}`), assistant.ApprovalDone)
	must(t, w.st.SetOverride(w.owner, config.Override{Ref: config.Ref{Scope: config.ScopeProject, ID: w.shop.ID}, Key: buildnodes.SetList.Key, Value: json.RawMessage(`"` + l.ID + `"`)})) // the settings of this world are only in memory
	click(unused, assistant.ApprovalFailed)
	l.Name = "Slow"
	_, err = lists.Save(w.owner, l)
	must(t, err)
	if got, _, _ := buildnodes.Pick(w.s.cfg, all(), project, ""); got.ID != l.ID {
		t.Errorf("with a new name the project builds by %s", got.Name)
	}
}
