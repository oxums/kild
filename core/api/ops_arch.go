package api

// A service's architecture setting (D91, core/deploy/arch.go): built for that
// platform and, when no machine has it, run under emulation on one where that is
// on (QEMU, ops_emulation.go).

import "encoding/json"

var archProp = x{"x-kild-impact": "deploy", "type": "string", "title": "Architecture", "enum": []string{"default", "amd64", "arm64", "riscv64"}, "default": "default",
	"x-ui": x{"widget": "richselect", "group": "Resources", "order": 20, "advanced": true, "docs": docs + "#architecture", "options": []x{
		opt("default", "Project default", "The project's runtime.architecture, else the server's own.", "Default", "accent"),
		opt("amd64", "x86-64 (amd64)", "Intel and AMD."),
		opt("arm64", "ARM64 (aarch64)", "Graviton, Ampere, Raspberry Pi 4/5, Apple silicon."),
		opt("riscv64", "RISC-V 64", "Emulated on most servers.", "", "warn"),
	}, "help": "Another architecture than the server's is built for that platform and runs on a node that has it. Without one it runs under emulation (QEMU) on a machine where that is on (Settings → Nodes, the machine, Processors), several times slower, and is labelled \"emulated\"."}}

func withProp(raw json.RawMessage, name string, prop x) json.RawMessage {
	var sc map[string]any
	if err := json.Unmarshal(raw, &sc); err != nil {
		panic(err)
	}
	props, _ := sc["properties"].(map[string]any)
	props[name] = prop
	return mustJSON(sc)
}

func init() { serviceSchema = withProp(serviceSchema, "architecture", archProp) }
