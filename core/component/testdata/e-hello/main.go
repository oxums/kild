// Command e-hello is a drop-in package component for tests (D99): e/fake's
// egress plugin under its own id, as a third party would ship it.
package main

import (
	"github.com/lu2000luk/kild/plugins/egress/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ID is the id the package manifest declares.
const ID = "e/hello"

func main() {
	sdk.Main(func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := fake.New(env)
		if err != nil {
			return nil, err
		}
		p.Info.ID, p.Info.DisplayName, p.Info.Version = ID, "Hello (drop-in package)", "1.0.0"
		return p, nil
	})
}
