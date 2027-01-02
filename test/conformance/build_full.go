//go:build !usercli

package conformance

import (
	"github.com/oxums/kild/core/component"
	"github.com/oxums/kild/plugins/function/fwasm"
)

const onlyFull = ""

func wasmRunner() *component.WasmRunner { return fwasm.Runner() }
