// Package fake is v/fake: the v/dir driver with its volumes kept in the
// component's state directory on every OS, for dev mode, UI work and tests.
// It behaves exactly like v/dir (leases, generations, grow-only resize, size
// groups, fences, copies to other machines), so the deploy engine sees real
// single-writer semantics, and adds snapshots as full directory copies
// (snapshots.go). Each instance is one machine: give two of them different
// state directories, and a volume can be moved from one to the other.
package fake

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"sync"

	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "v/fake"

// New is the Factory.
func New(env *sdk.Env) (*sdk.Plugin, error) {
	f := &faults{left: map[string]int{}}
	return withSnapshots(dir.NewWith(dir.Options{ID: ID, DisplayName: "Fake volumes", Schema: instanceSchema, Fault: f.next, Root: root,
		Shared: func(raw json.RawMessage) bool {
			c, err := sdk.Decode[faultConfig](raw)
			return err == nil && c.SharedRoot != ""
		},
		Description: "Volumes kept in the component's state directory. For dev mode, UI work and tests."}), f)(env)
}

func init() { sdk.Register(ID, New) }

// faultConfig makes copies from other machines fail on purpose. Both count
// from the last time the settings were saved.
type faultConfig struct {
	FailImports int `json:"failImports"`
	WrongSums   int `json:"wrongSums"`

	Root       string `json:"root"`
	SharedRoot string `json:"sharedRoot"`
}

// root is the shared directory, when this machine plays one with network storage.
func root(_ context.Context, raw json.RawMessage, _ string) (string, error) {
	c, err := sdk.Decode[faultConfig](raw)
	return cmp.Or(c.SharedRoot, c.Root), err
}

const faultProps = `{
  "sharedRoot": {"type": "string", "default": "", "maxLength": 1024, "title": "Shared directory",
    "description": "Keep the volumes in this directory and say that other machines have the same one, as with network storage. Give two machines the same.", "x-ui": {"group": "Faults", "order": 32}},
  "failImports": {"type": "integer", "default": 0, "minimum": -1, "maximum": 1000000, "title": "Copies that stop half way",
    "description": "This many of the next copies from another machine stop in the middle, as if the connection broke. -1: all.", "x-ui": {"group": "Faults", "order": 30}},
  "wrongSums": {"type": "integer", "default": 0, "minimum": -1, "maximum": 1000000, "title": "Copies with a wrong sum",
    "description": "This many of the next complete copies from another machine are found to differ from their source. -1: all.", "x-ui": {"group": "Faults", "order": 31}}
}`

var instanceSchema = func() []byte {
	var sc, extra map[string]any
	if err := json.Unmarshal(dir.InstanceSchema(), &sc); err != nil {
		panic(err)
	}
	if err := json.Unmarshal([]byte(faultProps), &extra); err != nil {
		panic(err)
	}
	maps.Copy(sc["properties"].(map[string]any), extra)
	sc["title"] = "Fake volumes"
	out, _ := json.Marshal(sc)
	return out
}()

// faults counts down the copies that still have to fail.
type faults struct {
	mu   sync.Mutex
	left map[string]int
}

func (f *faults) configure(raw json.RawMessage) error {
	c, err := sdk.Decode[faultConfig](raw)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.left = map[string]int{dir.FaultCut: c.FailImports, dir.FaultSum: c.WrongSums}
	return nil
}

func (f *faults) next(what string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.left[what] > 0 {
		f.left[what]--
		return true
	}
	return f.left[what] < 0
}
