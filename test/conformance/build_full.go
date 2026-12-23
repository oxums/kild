//go:build !usercli

package conformance

import (
	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/plugins/function/fwasm"
)

const onlyFull = ""

func wasmRunner() *component.WasmRunner { return fwasm.Runner() }
