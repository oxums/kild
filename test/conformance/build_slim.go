//go:build usercli

package conformance

import "github.com/lu2000luk/kild/core/component"

// The slim CLI (D175) links no plugin: it has neither the container suite, which prepares volumes with
// their drivers, nor the program that runs WebAssembly.

const onlyFull = ". This is the kild for clients: container is checked with the full one, on a Linux server"

func wasmRunner() *component.WasmRunner { return nil }
