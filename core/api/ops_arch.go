package api

// A service's architecture setting (D91, core/deploy/arch.go): built for that
// platform and, when no machine has it, run under emulation on the server's own
// (QEMU via binfmt_misc on c/container with its emulation setting on).

import "encoding/json"

var archProp = x{"x-kild-impact": "deploy", "type": "string", "title": "Architecture", "enum": []string{"default", "amd64", "arm64", "riscv64"}, "default": "default",
	"x-ui": x{"widget": "richselect", "group": "Resources", "order": 20, "advanced": true, "docs": docs + "#architecture", "options": []x{
		opt("default", "Project default", "The project's runtime.architecture, else the server's own.", "Default", "accent"),
		opt("amd64", "x86-64 (amd64)", "Intel and AMD."),
		opt("arm64", "ARM64 (aarch64)", "Graviton, Ampere, Raspberry Pi 4/5, Apple silicon."),
		opt("riscv64", "RISC-V 64", "Emulated on most servers.", "", "warn"),
	}, "help": "Another architecture than the server's is built for that platform and runs on a node that has it. Without one it runs on the server under emulation (QEMU), several times slower, and is labelled \"emulated\": that needs c/container's emulation setting and the host's binfmt_misc handler (docker run --privileged --rm tonistiigi/binfmt --install all)."}}

func withArch(raw json.RawMessage) json.RawMessage {
	var sc map[string]any
	if err := json.Unmarshal(raw, &sc); err != nil {
		panic(err)
	}
	props, _ := sc["properties"].(map[string]any)
	props["architecture"] = archProp
	return mustJSON(sc)
}

func init() { serviceSchema = withArch(serviceSchema) }
