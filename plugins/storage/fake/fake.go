// Package fake is s/fake: the s/local driver with its buckets kept in the
// component's state directory on every OS, for dev mode, UI work and tests.
// It behaves exactly like s/local (S3 listing, multipart, ETags, ranges), so
// the gateway and the UI see real bucket semantics.
package fake

import (
	"github.com/lu2000luk/kild/plugins/storage/local"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

const ID = "s/fake"

// New is the Factory.
var New = local.NewWith(local.Options{ID: ID, DisplayName: "Fake buckets",
	Description: "Buckets kept in the component's state directory. For dev mode, UI work and tests."})

func init() { sdk.Register(ID, New) }
