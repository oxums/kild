//go:build !usercli

package main

// o/victoria, the default telemetry store, built into kild so `kild server`
// can run it in-process and `kild conformance o/victoria` finds it.
import _ "github.com/oxums/kild/plugins/telemetry/victoria"
