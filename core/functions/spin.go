package functions

import (
	"io"

	functionv1 "github.com/lu2000luk/kild/gen/kild/function/v1"
	"github.com/lu2000luk/kild/plugins/function/wasm/presets"
)

// Inspect reads a component that is not a function's yet (an import, D367)
// against a runner with caps: what it imports and exports, and why the runner
// cannot take it, "" when nothing speaks against it. An error says why it
// cannot be read, such as a core module.
func (s *Service) Inspect(caps *functionv1.Capabilities, r io.Reader) (v *WitView, refusal string, err error) {
	if v, err = s.inspect(caps, r); err != nil {
		return nil, "", err
	}
	if refusal = v.refusal(); refusal == "" && !v.answers() {
		refusal = "it exports nothing that Kild calls: it has to export wasi:http/incoming-handler, or kild:function/schedule for a schedule. Spin's own exports for cron, Redis and the like are not called"
	}
	return v, refusal, nil
}

// CompileEntries are the files Kild starts compiling a language's source at, as repoSource looks for them.
func CompileEntries(language string) []string {
	var out []string
	switch language {
	case "rust":
		out = append(out, "src/lib.rs")
	case "go":
		out = append(out, "main.go")
	case "python":
		out = append(out, "app.py")
	}
	if entry, _ := presets.Starter("", language); entry != "" {
		out = append(out, entry)
	}
	return out
}
