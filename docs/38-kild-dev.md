# `kild dev`: run a program that uses Kild on your own computer

Status: plan, waiting for the owner's yes. Nothing is built. Decisions D500 to D505 are kept for it.

The owner's words (2027-01-02): test a program built using Kild's APIs locally, without a Kild instance, something like `wrangler dev`, bundled in the CLI people already have.

## What it does

```
kild dev -- bun run dev
```

1. Starts a small Kild inside the CLI: key-value, queues, workflows and buckets. No account, server, container or internet.
2. Starts your command with the variables it would get on a server (`SESSIONS_KV_URL`, `ORDERS_QUEUE_URL`, `KILD_WORKFLOW_URL`, the bucket keys, `PORT`).
3. Opens a local page on request, where you see keys, messages, workflow runs, files and logs.
4. Ctrl+C stops both. The data is still there next time.

| Command | What it does |
|---|---|
| `kild dev -- <command>` | As above. Without a command: the one in the project file |
| `kild dev --kv sessions --queue orders --bucket media` | Names what exists when there is no project file |
| `kild dev test -- npm test` | Fresh, empty data, runs once, ends with the command's exit code. For tests and CI |
| `kild dev reset` | Empties the local data, after asking |
| `kild dev env` | Prints the variables, for an editor's debugger |

Keys in the terminal: `o` opens the page, `r` restarts the program, `s` skips the waiting times of workflows, `q` quits.

## How it works

- **The real code.** `q/builtin`, `kv/builtin`, `s/local` and `core/workflows` are plain Go over SQLite and files. The same code runs here and on a server, so the two do not drift apart. Cloudflare moved `wrangler dev` to its real runtime for the same reason.
- **Your program is a normal process.** A small container backend, `c/process`, runs the command where a server would start a container. Workflows, queue deliveries, private references and logs then go the usual way. It exists only in `kild dev`; a server refuses it.
- **What exists** is read from `.kild/project.yaml`, `.json` or `.ts`. Without one it takes the flags, and offers to write the file.
- **Secrets** come from `.env.local`. A missing one is named, with the line to add. It never reads secrets from a server.
- **Data** is in `.kild/dev/`, with a `.gitignore` of its own.
- **Only this computer reaches it.** It listens on 127.0.0.1 and checks the `Host` and `Origin` headers, so a website in your browser cannot read it. The local page needs no sign-in, but its address carries a key.
- **The local page** is the dashboard itself, with only the sections that mean something here.

## What it does not do at first

| Part | What happens |
|---|---|
| Postgres, MySQL, Redis | Takes the address from `.env.local`. Part 2 starts them with Docker, if Docker runs |
| Functions | An error that says so. Part 2 |
| Sandboxes | An error that says so. Part 2, and only with Docker |
| Domains, HTTPS, limits, scaling, sleeping | Left out: there is nothing to test locally |

It is not a copy of the server: your system, your Node version and your files are used, not the image that gets built.

## Changes around it

- **The name is taken.** Today `kild dev` starts a server with pretend components for working on Kild itself. It moves to the hidden `kild devserver`. `just dev`, `just parity`, `just test-terraform`, CI and docs 14, 15 and 36 move with it, and so do the two lines on the docs site.
- **The slim CLI gets server code.** D175 keeps it out and `scripts/check-usercli.sh` guards that. The guard changes to a list of packages that are allowed.

**Size of the CLI** (macOS, Apple silicon, compressed, measured 2027-01-02 on 994df7780):

| What is inside | Download |
|---|---|
| Today | 10 MB |
| Only the engines: no page, no deployments | 12 MB |
| Engines, API and deploy engine | 25 MB, and 6 MB for the page |
| The whole server | 58 MB, and 6 MB for the page |

The two in the middle are the least it can be: the packages were only linked in, nothing uses them yet. Proposed: the third row, because the local page needs the API. The engines alone would be a second way to do everything the API does.

## Edge cases to settle in the build

- The port is taken: take the next free one and say so; with `--port`, stop and name the program that has it.
- Two `kild dev` in one folder: the second says where the first one runs. In two folders: both work.
- The program ends at once: show its last lines and wait for `r` or a change, no restart loop.
- The program starts children (npm, bun): all of them end with it, on Windows through a job object.
- A hard stop or power cut: the next start finds the data whole and workflow runs go on, as on a server.
- The program changes a running workflow's code: the old run says so and offers to start again. On a server this is a new deployment; here it is not.
- Data written by a newer CLI: refuse, name both versions, offer `kild dev reset`.
- The folder is on a network drive or read-only: say it, and name `--data`.
- The computer sleeps for hours: schedules that were missed run once, not for every missed time.
- No terminal (CI): no keys, no colours, no questions.

## Parts

1. **The runtime:** engines, variables, `kild dev -- …`, `test`, `reset`, `env`, the rename.
2. **The local page** and the terminal keys.
3. **Databases, functions and sandboxes.**
4. **Chosen parts from a real server** (`--remote orders`), off by default, with a warning that it changes real data.

Every limit, port, time and folder above is a setting under `dev.`.

## Questions for the owner

1. The name: `kild dev` for this, and the internal command becomes `kild devserver`? (proposed: yes)
2. Is a CLI of about 31 MB instead of 10 MB fine? (proposed: yes)
3. Databases with Docker in the third part, not the first? (proposed: yes)

## Sources

- Cloudflare: [local data](https://developers.cloudflare.com/workers/local-development/local-data/), [which parts are local or remote](https://developers.cloudflare.com/workers/local-development/bindings-per-env/), [remote bindings](https://blog.cloudflare.com/connecting-to-production-the-architecture-of-remote-bindings/), [why wrangler 3 runs the real runtime](https://blog.cloudflare.com/wrangler3)
- Encore: [local development](https://encore.dev/features/local-development)
- Inngest: [dev server](https://www.inngest.com/docs/local-development.md)
- Temporal: [test server that skips waiting times](https://docs.temporal.io/develop/typescript/best-practices/testing-suite)
