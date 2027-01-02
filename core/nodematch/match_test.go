package nodematch_test

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/oxums/kild/core/nodematch"
)

func has(id string, free float64, labels ...string) nodematch.Machine {
	return nodematch.Machine{ID: id, Labels: labels, RAM: nodematch.Measure{Free: free, Total: 100, Known: true}}
}

func order(q nodematch.Question, m ...nodematch.Machine) (ids []string) {
	a := nodematch.Match(q, m)
	for _, p := range a.Order {
		ids = append(ids, p.ID)
	}
	return ids
}

func nvme() nodematch.Wish {
	return nodematch.Wish{Need: &nodematch.Need{Type: nodematch.TypeLabel, Is: nodematch.Names{"nvme"}}}
}

// TestCloseIsEqual: of two machines within 10 percent the next entry decides, and so each of these
// three is better than one of the others and worse than the other. Compared in pairs, the first
// would be whoever comes first in the alphabet. Compared with the best one left it is always the same.
func TestCloseIsEqual(t *testing.T) {
	var q nodematch.Question
	q.Prefers = []nodematch.Wish{{Measure: "ramFree"}, nvme(), {Measure: "cpuFree"}}
	for _, id := range [][3]string{{"a", "b", "c"}, {"a", "c", "b"}, {"b", "a", "c"}, {"b", "c", "a"}, {"c", "a", "b"}, {"c", "b", "a"}} {
		most, middle, label := has(id[0], 90), has(id[1], 83), has(id[2], 76, "nvme")
		for i, m := range []*nodematch.Machine{&most, &middle, &label} {
			m.CPU = nodematch.Measure{Free: []float64{1, 8, 1}[i], Total: 8, Known: true}
		}
		if got := order(q, most, middle, label); !slices.Equal(got, []string{id[1], id[0], id[2]}) {
			t.Errorf("with the names %v the order is %v", id, got)
		}
	}
}

// TestOrderIsTheOneToFallBackIn: whatever the machines have, the order does not depend on how they
// are called or listed, and without the best one the others stay as they were.
func TestOrderIsTheOneToFallBackIn(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // the same ones every time
	for range 2000 {
		var q nodematch.Question
		q.Prefers = []nodematch.Wish{{Measure: "ramFree"}, nvme(), {Measure: "cpuFree"}, {Measure: "fastest"}}
		r.Shuffle(len(q.Prefers), func(i, j int) { q.Prefers[i], q.Prefers[j] = q.Prefers[j], q.Prefers[i] })
		turns := r.Perm(8)
		var list []nodematch.Machine
		for i := range 2 + r.IntN(6) {
			m := has(string(rune('a'+i)), float64(40+r.IntN(40)))
			m.RAM.Known = r.IntN(6) > 0 // a few do not say it
			m.CPU = nodematch.Measure{Free: float64(r.IntN(9)), Total: 8, Known: true}
			m.Turn = uint64(turns[i])                            //nolint:gosec // small
			m.Took = time.Duration(r.IntN(4)) * 10 * time.Second // 0: it was never there
			if r.IntN(2) == 0 {
				m.Labels = []string{"nvme"}
			}
			list = append(list, m)
		}
		want := order(q, list...)
		names := r.Perm(len(list))
		other, was := slices.Clone(list), map[string]string{}
		for i := range other {
			other[i].ID = string(rune('A' + names[i]))
			was[other[i].ID] = list[i].ID
		}
		r.Shuffle(len(other), func(i, j int) { other[i], other[j] = other[j], other[i] })
		got := order(q, other...)
		for i := range got {
			got[i] = was[got[i]]
		}
		if !slices.Equal(got, want) {
			t.Fatalf("called and listed in another way the order is %v, and it was %v", got, want)
		}
		rest := slices.DeleteFunc(slices.Clone(list), func(m nodematch.Machine) bool { return m.ID == want[0] })
		if got := order(q, rest...); !slices.Equal(got, want[1:]) {
			t.Fatalf("without %s the order is %v, and it was %v", want[0], got, want)
		}
	}
}

// TestSilentMachine: what a machine last said is too old. That is never room for anything, it comes
// behind one that is nearly full, and it is still known that it is too small for good.
func TestSilentMachine(t *testing.T) {
	now := time.Now()
	var m nodematch.Meter
	m.Add(nodematch.Sample{At: now.Add(-time.Minute), RAMFree: 60, RAMTotal: 64}, 10*time.Second)
	silent := nodematch.Machine{ID: "silent", RAM: m.Read(now, 10*time.Second, 30*time.Second, 0).RAM}
	state := func(a nodematch.Amount) nodematch.State {
		x := nodematch.Match(ask(nodematch.Need{Type: nodematch.TypeRAM, Amount: a}), []nodematch.Machine{silent})
		return x.State
	}
	if got := state("1b"); got != nodematch.Later {
		t.Errorf("nobody knows what is free there, and the answer is %s", got)
	}
	if got := state("65b"); got != nodematch.Never {
		t.Errorf("it never had that much, and the answer is %s", got)
	}
	var q nodematch.Question
	q.Prefers = []nodematch.Wish{{Measure: "ramFree"}}
	if got := order(q, silent, has("z", 1)); got[0] != "z" {
		t.Errorf("a machine that says nothing is before one that has little: %v", got)
	}
}

// TestNothingToWaitFor: a machine that is away now and does not have the label either is none to wait
// for. Only for later does a step wait, by default ten minutes, and then it fails all the same.
func TestNothingToWaitFor(t *testing.T) {
	away := has("away", 90)
	away.Out = "It is unreachable"
	q := ask(*nvme().Need)
	if got := nodematch.Match(q, []nodematch.Machine{has("here", 90), away}); got.State != nodematch.Never {
		t.Errorf("no machine has the label, and the answer is %s: %s", got.State, got.Reason)
	}
	away.Labels = []string{"nvme"}
	if got := nodematch.Match(q, []nodematch.Machine{has("here", 90), away}); got.State != nodematch.Later {
		t.Errorf("the one that has the label may come back, and the answer is %s: %s", got.State, got.Reason)
	}
}
