//go:build !usercli

package main

// P3 function runners (D13): f/deno and f/workerd run isolates from the
// shared bootstrap, f/source and f/oci plan containers. f/fake is in
// conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/function/deno"
	_ "github.com/lu2000luk/kild/plugins/function/oci"
	_ "github.com/lu2000luk/kild/plugins/function/source"
	_ "github.com/lu2000luk/kild/plugins/function/wasm"
	_ "github.com/lu2000luk/kild/plugins/function/workerd"
)
