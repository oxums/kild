package presets

import (
	"io/fs"
	"strings"
)

// folder lists the files under files/<root>; .txt keeps Go's own tools away from function.go and go.mod.
func folder(root string) (files []File) {
	root = "files/" + root
	err := fs.WalkDir(embedded, root, func(at string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := embedded.ReadFile(at)
		files = append(files, File{Path: strings.TrimSuffix(strings.TrimPrefix(at, root+"/"), ".txt"), Content: b})
		return err
	})
	if err != nil {
		panic(err) // embedded
	}
	return files
}

// readme is what a starter's README says about its language.
var readme = map[string]struct{ retry, packages, variables, http, limits string }{
	"rust": {
		retry:     "Answer `{\"retry\": [\"<message id>\"]}` for the messages to deliver again later; an error delivers the whole batch again.",
		packages:  "List them in `Cargo.toml` (`cargo add`) and commit `Cargo.lock` too: without it a later build may get other versions. A crate has to support the target `wasm32-wasip2`; one that needs a C library, threads or sockets does not.",
		variables: "They are environment variables: `std::env::var`.",
		http:      "`wstd::http::Client` sends them.",
		limits:    "`wstd::task::sleep` waits, `wstd::runtime::spawn` runs a future beside the others.",
	},
	"go": {
		retry:     "Answer `{\"retry\": [\"<message id>\"]}` for the messages to deliver again later; a status of 500 or more delivers the whole batch again.",
		packages:  "List them in `go.mod` and `go.sum` (`go get`, `go mod tidy`) and commit both. A package that uses cgo or opens sockets does not work.",
		variables: "They are environment variables: `os.Getenv`.",
		http:      "`wasihttp.DefaultClient` sends them; `http.DefaultClient` cannot.",
		limits:    "Goroutines work, on one processor.",
	},
	"javascript": {
		retry:     "`message.retry()` delivers one again later; an error delivers the whole batch again.",
		packages:  "List them in a `package.json` (`npm install <name>`) and commit `package-lock.json` too: without it a later build may get other versions. Packages for browsers and workers work. Those that need Node's own modules (`node:fs`, `node:net`) do not, and install scripts do not run.",
		variables: "They arrive in `env`.",
		http:      "`fetch` sends them.",
		limits:    "`Intl` is missing. Code outside of the handlers runs once, while the function is compiled: no `fetch`, no timers and no variables there.",
	},
	"python": {
		retry:     "`message.retry()` delivers one again later; an error delivers the whole batch again.",
		packages:  "List them in a `requirements.txt` with exact versions (`name==1.2.3`). Only packages written in Python work: numpy, pandas and pydantic 2 are machine code for Linux.",
		variables: "They arrive in `env`.",
		http:      "`poll_loop.send` of componentize-py sends them; `requests` and `httpx` need sockets.",
		limits:    "`asyncio` works. Code outside of the handlers runs once, while the function is compiled: import everything there, and read variables and files' contents in it with care, as they stay as they were.",
	},
}

// Starter is a new function called title: it answers HTTP, a schedule and a
// queue message. entry is "" for a language that does not exist.
func Starter(title, id string) (entry string, files []File) {
	l := Of(id)
	if l == nil {
		return "", nil
	}
	if title = strings.TrimSpace(title); title == "" {
		title = "My function"
	}
	r := readme[id]
	text := strings.NewReplacer("{{name}}", title, "{{entry}}", l.starter, "{{retry}}", r.retry, "{{packages}}", r.packages,
		"{{variables}}", r.variables, "{{http}}", r.http, "{{limits}}", r.limits).Replace(file("starter.md"))
	return l.starter, append(folder(id+"/starter"), File{Path: "README.md", Content: []byte(text)})
}
