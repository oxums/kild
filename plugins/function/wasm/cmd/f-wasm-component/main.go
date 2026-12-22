// Command f-wasm-component runs f/wasm as a process-mode component. (f-wasm is
// the Rust program it supervises: tools/f-wasm.)
package main

import (
	"github.com/lu2000luk/kild/plugins/function/wasm"
	sdk "github.com/lu2000luk/kild/sdk/go"
)

func main() { sdk.Main(wasm.New) }
