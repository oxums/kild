// Package fake is v/fake: the v/dir driver with its volumes kept in the
// component's state directory on every OS, for dev mode, UI work and tests.
// It behaves exactly like v/dir (leases, generations, grow-only resize, size
// groups), so the deploy engine sees real single-writer semantics, and adds
// snapshots as full directory copies (snapshots.go).
package fake

import (
	"github.com/lu2000luk/kild/plugins/volume/dir"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "v/fake"

// New is the Factory.
var New = withSnapshots(dir.NewWith(dir.Options{ID: ID, DisplayName: "Fake volumes",
	Description: "Volumes kept in the component's state directory. For dev mode, UI work and tests."}))

func init() { sdk.Register(ID, New) }
