// Command e-hello is a drop-in package component for tests (D99): e/fake's
// egress plugin under its own id, as a third party would ship it.
package main

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lu2000luk/kild/plugins/egress/fake"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

// ID is the id the package manifest declares.
const ID = "e/hello"

// broken, set by the linker, is an update that answers and takes over the config, then does not start (D362).
var broken string

func main() {
	sdk.Main(func(env *sdk.Env) (*sdk.Plugin, error) {
		p, err := fake.New(env)
		if err != nil {
			return nil, err
		}
		p.Info.ID, p.Info.DisplayName, p.Info.Version = ID, "Hello (drop-in package)", "1.0.0"
		if broken != "" {
			p.Info.ConfigVersion = 2
			p.Migrate = func(context.Context, uint32, json.RawMessage) (json.RawMessage, []string, error) {
				return json.RawMessage(`{"publicAddress":"203.0.113.9"}`), nil, nil
			}
			p.Configure = func(context.Context, json.RawMessage) error { return errors.New("the new version is broken") }
		}
		return p, nil
	})
}
