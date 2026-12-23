package api

import "encoding/json"

// IaCKinds is for terraform_test.go.
func IaCKinds() map[string]json.RawMessage { return iacKinds() }
