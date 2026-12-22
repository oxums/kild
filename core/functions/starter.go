package functions

// The starter of a new function: it answers HTTP, a schedule and a queue, so
// every trigger works the moment it is deployed. The same Workers-style
// module runs on every JavaScript runner (D13's shared bootstrap, and
// f/source's shim). Every starter has a README.md (get-started docs, never
// bundled: runners read .md as text, imported only if code imports it), and
// isolate starters show the global kild API (D130) with its types in
// .kild/kild.d.ts, next to the .kild/function.json VS Code shows.

import (
	_ "embed"
	"regexp"
	"strings"
)

// The isolate starter (starter/index.ts), its README template and the kild global's types.
var (
	//go:embed starter/index.ts
	starterIsolate string
	//go:embed starter/README.md
	starterReadme string
	// KildTypes is .kild/kild.d.ts: the global kild API and the handler types, for editors.
	//go:embed starter/kild.d.ts
	KildTypes string
	// StarterWasm is a new f/wasm function's component: hello world over HTTP. Its
	// source and how it is built are in tools/f-wasm/guests.
	//go:embed starter/wasm/starter.wasm
	StarterWasm []byte
)

// TypesPath is where a function keeps KildTypes.
const TypesPath = ".kild/kild.d.ts"

const starterTS = `// A Kild function. fetch answers HTTP (Triggers → HTTP shows its URL),
// scheduled runs on its schedules, queue gets batches from its queues.
// Variables you set on the function arrive in env.
export default {
  async fetch(request: Request, env: Record<string, string>): Promise<Response> {
    const url = new URL(request.url);
    const name = url.searchParams.get("name") ?? "world";
    console.log(` + "`Hello ${name} from ${url.pathname}`" + `);
    return Response.json({ message: ` + "`Hello, ${name}!`" + `, at: new Date().toISOString() });
  },

  async scheduled(event: { cron: string; scheduledTime: number }, env: Record<string, string>) {
    console.log(` + "`Scheduled run (${event.cron}) at ${new Date(event.scheduledTime).toISOString()}`" + `);
  },

  async queue(batch: { queue: string; messages: { id: string; body: unknown; ack(): void; retry(): void }[] }, env: Record<string, string>) {
    for (const message of batch.messages) {
      console.log(` + "`${batch.queue}: ${JSON.stringify(message.body)}`" + `);
      message.ack(); // message.retry() delivers it again later
    }
  },
};
`

const starterJS = `// A Kild function. fetch answers HTTP (Triggers → HTTP shows its URL),
// scheduled runs on its schedules, queue gets batches from its queues.
// Variables you set on the function arrive in env.
export default {
  async fetch(request, env) {
    const url = new URL(request.url);
    const name = url.searchParams.get("name") ?? "world";
    console.log(` + "`Hello ${name} from ${url.pathname}`" + `);
    return Response.json({ message: ` + "`Hello, ${name}!`" + `, at: new Date().toISOString() });
  },

  async scheduled(event, env) {
    console.log(` + "`Scheduled run (${event.cron}) at ${new Date(event.scheduledTime).toISOString()}`" + `);
  },

  async queue(batch, env) {
    for (const message of batch.messages) {
      console.log(` + "`${batch.queue}: ${JSON.stringify(message.body)}`" + `);
      message.ack(); // message.retry() delivers it again later
    }
  },
};
`

const starterPy = `# A Kild function. fetch answers HTTP (Triggers -> HTTP shows its URL),
# scheduled runs on its schedules, queue gets batches from its queues.
# Variables you set on the function arrive in env. Functions may be async.
from datetime import datetime, timezone
from urllib.parse import parse_qs, urlsplit

from kild import Response


def fetch(request, env, ctx):
    url = urlsplit(request.url)
    name = parse_qs(url.query).get("name", ["world"])[0]
    print(f"Hello {name} from {url.path}")
    return Response.json({"message": f"Hello, {name}!", "at": datetime.now(timezone.utc).isoformat()})


def scheduled(event, env, ctx):
    print(f"Scheduled run ({event.cron})")


def queue(batch, env, ctx):
    for message in batch.messages:
        print(f"{batch.queue}: {message.body}")
        message.ack()  # message.retry() delivers it again later
`

// Starter is a new function's spec, for a function called name. builds: the
// runner builds from files with presets (f/source); otherwise a process
// runner runs image (f/oci).
func Starter(name string, isolate bool, preset string, builds bool, image string) *Spec {
	sp := &Spec{HTTP: HTTP{}, Schedules: []Schedule{}, Queues: []Consumer{}}
	switch {
	case isolate:
		sp.Entry, sp.Files = "index.ts", []File{{Path: "index.ts", Content: starterIsolate}, {Path: TypesPath, Content: KildTypes}}
	case builds && preset == "python":
		sp.Preset, sp.Entry, sp.Files = "python", "main.py", []File{{Path: "main.py", Content: starterPy}}
	case builds && preset == "bun":
		sp.Preset, sp.Entry, sp.Files = "bun", "index.ts", []File{{Path: "index.ts", Content: starterTS}}
	case builds:
		sp.Preset, sp.Entry, sp.Files = "node", "index.js", []File{{Path: "index.js", Content: starterJS}}
	default:
		sp.Image = image
		return sp
	}
	sp.Files = append(sp.Files, File{Path: "README.md", Content: Readme(name, sp.Entry, isolate)})
	return sp
}

// Readme is the starter README.md: the template's sections for this tier
// (<!-- isolate --> or <!-- process -->), with the function's name and entry.
func Readme(name, entry string, isolate bool) string {
	keep, drop := "process", "isolate"
	if isolate {
		keep, drop = "isolate", "process"
	}
	s := regexp.MustCompile(`(?s)<!-- `+drop+` -->.*?<!-- /`+drop+` -->\n?`).ReplaceAllString(starterReadme, "")
	s = regexp.MustCompile(`<!-- /?`+keep+` -->\n?`).ReplaceAllString(s, "")
	if strings.TrimSpace(name) == "" {
		name = "My function"
	}
	return strings.NewReplacer("{{name}}", name, "{{entry}}", entry).Replace(s)
}
