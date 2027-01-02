# Component system

This is the heart of Kild. Everything else is built on it, so it is designed and tested first (P0).

## Component kinds

| Prefix | Kind | Chosen per | First-party components |
|---|---|---|---|
| `c` | Container backend | Resource | `container`, `gvisor`, `microvm`, `kvm`, `kubernetes`, `docker` (optional) |
| `net` | Network | Node (one active) | `bridge` |
| `n` | Ingress, with a role of router or exposure | Project or resource | Routers: built-in Caddy, `nginx`, `traefik`, `envoy`. Exposures: `regular`, `cf`, `ts` |
| `e` | Egress | Project or resource | `direct`, `gateway`, `ts`, `cf` |
| `b` | Builder | Resource | `dockerfile`, `railpack`, `gh`, `nixpacks` (legacy) |
| `bc` | Build cache | Project or resource | `local`, `registry`, `s3`, `none` |
| `f` | Function runner | Resource | `source`, `oci`, `workerd`, `deno`, `wasm` (WASI HTTP components on Wasmtime, D123, D334) and presets |
| `s` | Bucket storage | Bucket | `local`, `s3`, `r2`, `hf` |
| `v` | Volume driver | Volume | `dir`, `btrfs`, `zfs`, `image`, `nfs`, `csi` |
| `g` | Source provider | Resource | `github`, `gitlab`, `gitea`, `git`, `upload` |
| `o` | Telemetry store | Instance (one active, many exporters) | `victoria` |
| `ai` | Model provider | Instance or user | `openai` (also any OpenAI-compatible server), `openrouter`, `anthropic`, `gemini` (D110) |
| `dns` | DNS provider (P3b) | Domain or project | `cloudflare`, `route53`, `hetzner`, `digitalocean`, `rfc2136` |
| `chat` | Chat platform for commands, approvals and notifications (P3b) | Workspace or project | `discord`, `slack` |
| `q` | Queue store for queue resources (P3b) | Queue resource | `builtin`, `nats`, `redis` |
| `kv` | Key-value store for KV resources (P3b) | KV resource | `builtin`, `redis` |

The last four come from [17-adopted-features.md](17-adopted-features.md), which describes their contracts.

The system database is not a component (see D3). Registry, backups, the internal job runner, email and webhook notifications, the vulnerability scanner and the secret store start inside the core behind internal interfaces and can be promoted to kinds later without changing their callers.

## One contract, several ways to run

Each kind has one Protobuf package, for example `kild.container.v1`. All run modes speak that same contract over ConnectRPC, which serves gRPC and plain JSON over HTTP from one handler.

| Mode | How it runs | Use |
|---|---|---|
| **Process** | The host spawns the binary and talks over a unix socket. A handshake line on stdout carries the protocol version and socket address. | The reference mode. All first-party components. |
| **Drop-in package** | A `.kpkg` file (a tar holding the manifest, `SHA256SUMS`, an optional minisign signature and per-platform binaries) placed in the drop-in folder (`component.packages.dir`) or uploaded. The host verifies it, unpacks it and runs it in process mode (D99). | "Put a file in a folder and it loads." |
| **Native library** | A `.so`/`.dll`/`.dylib` exporting a small C ABI (named, versioned exports exchanging Protobuf buffers; `sdk/native/kild_component.h`), shipped in a `.kpkg` with `run.mode: native`. A separate **shim host** process (`kild-shim`) loads it and exposes the normal contract (D99). | Authors who want to ship a library, in any language with a C ABI. Admin-only. |
| **External** | A remote HTTPS endpoint, or several, speaking the same contract with mutual TLS or a bearer token. The host load-balances and health-checks them. | Shared or hosted components. |
| **WebAssembly** (`wasm`, built, D367) | A `.wasm` component in a `.kpkg` with `run.mode: wasm`: one file for every platform. A process per instance (`f-wasm component`, the program of `f/wasm`, D123) compiles it and holds it in a sandbox; see [WebAssembly](#webassembly-built-d367). | Third-party components of the kinds chat, dns and egress, which are logic and HTTP. The only mode whose permissions are enforced. |

A native library is never loaded into `kild server` or `kild agent`. It lives in the shim host, so a crash is a component crash, not a platform crash.

## Shared `component.v1` service

Every component implements:

| Call | Purpose |
|---|---|
| `GetInfo` | Id, version, contract versions supported, capabilities, both config schemas, the host programs it needs (requirements, D114) |
| `ValidateConfig` | Authoritative validation; errors returned by JSON-pointer path |
| `Configure` | Receives the instance config, with secrets resolved |
| `TestConfig` | "Test connection" button |
| `ResolveOptions` | Dynamic dropdown contents, for example a region list that depends on a token |
| `MigrateConfig` | Upgrades a stored config from an older `configVersion` |
| `Reconcile` | Called after every start; the database is the source of truth |
| Health | Standard health service |

## Manifest

```yaml
id: n/cf
kind: ingress
role: exposure
version: 1.4.0
contracts: { ingress: ">=1.2 <2", component: "1" }
run:
  mode: process              # process | native | external | wasm (binaries: { wasm: bin/n-cf.wasm })
  binaries: { linux/amd64: bin/n-cf_linux_amd64, linux/arm64: bin/n-cf_linux_arm64 }
  multiplex: false           # one process per instance unless true
  configReload: live         # live | restart
requires: [{ kind: network, capabilities: [netns] }]
provides: { capabilities: [wildcard-subdomains, tls.auto] }
privileges: { network: host, devices: [], caps: [] }
scope: [instance, project]   # where instances may be created
schemas: { instance: schema/instance.json, binding: schema/binding.json }
sidecars:
  - name: cloudflared
    image: cloudflare/cloudflared:<pinned>
    data: [{ path: /etc/cloudflared, backup: true }]
    ports: []
signature: { cosign: bundle.sigstore.json }
```

## Two config schemas per component

- **Instance schema**: filled in by an admin when creating a component instance. Credentials, endpoints, global behaviour.
- **Binding schema**: filled in by a user when a resource uses that instance. Domain, region, runtime version.

This split is what makes the Admin and User roles work: admins set up instances, users only see the binding form.

Both are JSON Schema 2020-12, restricted to a subset that renders well, plus these hints:

| Hint | Effect |
|---|---|
| `x-ui.widget`, `x-ui.group`, `x-ui.order` | Layout |
| `x-ui.advanced` | Hidden behind "Advanced" |
| `x-secret` (with `writeOnly`) | Stored encrypted; never sent back to the browser |
| `x-options: { rpc, dependsOn }` | Dropdown filled by `ResolveOptions` |
| `x-action: test` | Shows a test button wired to `TestConfig` |
| `x-flow` | Multi-step setup such as an OAuth sign-in |

A linter in the SDK rejects schema constructs the form renderer cannot display (deep `oneOf`, `if/then` chains).

Components contribute configuration UI by declaring it. They do not ship UI code in v1. Sandboxed iframe panels for richer views can come later.

## Capabilities and validation

Every contract has a typed capabilities message. Examples for a container backend: `isolation: process | sandbox | vm`, `exec.tty`, `checkpoint: none | fs | memory`, `live_update`, `volume_kinds`, `network: netns | tap | foreign`, `host_ports`, `gpu`.

Each contract also has a `Validate` call that takes the thing about to be applied and returns errors, warnings and the fields the component will ignore. The UI shows these before the user deploys. Manifests declare `requires` and `provides` between kinds, so an incompatible pairing (an ingress that needs a network feature the active network lacks) is refused when the binding is chosen.

## Host requirements (built, D114)

A component that runs a program on its host declares it in `GetInfo` (`requirements`, `kild.component.v1.Requirement`), so Kild can show the exact install command before anyone hits the error. In Go: `sdk.Info.Requirements` with `sdk/go/require`; Kild's own declarations are in `plugins/hostreq`.

| Field | Meaning |
|---|---|
| `name`, `why` | What to install and what the component uses it for (for an optional one: which settings need it) |
| `binaries` | Any one of these on PATH meets it (`["crun", "runc"]`) |
| `paths` | Also found here off PATH, where the component looks too (`~/.local/bin/nixpacks`, `/sbin/mount.nfs`) |
| `version_args`, `min_version` | Optional version check: `<binary> <version_args>`, first `x.y[.z]` in the output, compared numerically |
| `optional` | Only some configurations need it; it never counts as missing |
| `docs_url` | The official install page |
| `recipes` | `InstallRecipe`s, in order of preference |

An `InstallRecipe` is one complete shell line (prerequisites, signing key, repository, `apt-get update`, install), never "first enable X, then": `id`, `label`, the os-release `ID`/`ID_LIKE` values (`os`), `goos` and `arch` it fits, the `manager` it runs (one of `require.Managers`), `command`, `needs_root` (true whenever it uses sudo; `require.Lint` checks) and `docs_url`.

**Choosing.** The host reads `/etc/os-release` and which managers are on PATH, then picks the first recipe that fits the OS family, GOOS and architecture and whose manager exists; if none has its manager, the first that fits. So list distribution packages first, generic scripts last, RHEL-family recipes before Fedora ones and Ubuntu ones before Debian ones.

**Checking.** Where the component runs: on the server's host, or for the components the kild agent runs (`agent.HostSide`) through `kild.agent.v1.CheckRequirements`, which only describes the agent's own components and looks their declared programs up. Results are cached for `component.requirements.cache_ttl`; version checks time out after `component.requirements.version_timeout`.

**API.** `GET /v1/components/catalog` carries a report per component (`requirements`: host, host facts, missing count, each requirement met or not with the chosen recipe and the others, and per recipe `runnable` or `notRunnable` with why); `GET /v1/components/{id}` carries the instance's; `GET /v1/components/catalog/requirements?component=&fresh=true` checks one again.

**Running a recipe** (`POST /v1/components/catalog/requirements/install`, NDJSON output) is for admins and only for a declared recipe picked by id that needs no root, fits the server's host, has its manager, for a component the server itself runs, while Kild does not run as root and the program is missing (and `component.requirements.install` is on). It runs `sh -c` as the server's user in its own process group, non-interactive, one at a time, at most `component.requirements.install_timeout`, output cut at `component.requirements.install_output`, audited as `component.requirement.install` before it starts, and ends with the requirement checked again. Everything else is refused with 409 saying why and what to run instead.

**Errors.** A component's own error for a missing program ends with `Requirement.Fix()`: the same complete command, chosen for the host it runs on.

## Lifecycle

```
discovered → verified (signature, digest) → installed → instance created → spawned
→ handshake → GetInfo (pick highest shared contract version) → Configure → Healthy
→ Serving ⇄ Reconfiguring → Draining → Stopped
any failure → Backoff → Degraded
```

- **Supervision:** health checks, restart with exponential backoff, `Degraded` after a crash loop, an event and a notification. Settings that are refused (`InvalidArgument`) are `Degraded` until there are others. A host that misses something, such as a program (`Configure` answers `FailedPrecondition`, as the SDKs do for any error of it), is looked at again every `component.supervisor.degraded.retry` (5 minutes). When what it needs is only not up yet, such as Docker or containerd while the server starts, `Configure` answers `Unavailable` (in Go, `connect.NewError(connect.CodeUnavailable, …)` with words that say what it waits for). It is then asked again at the pace of the backoff (`component.supervisor.backoff.*`, at the latest after 30 seconds), however long that takes.
- **Upgrade:** start the new version, negotiate, pass health, switch calls over, drain the old one.
- **Backends must reattach.** A restarted or upgraded container backend finds its running workloads through `Recover` and `List`. Killing workloads on restart is a conformance failure.
- **Compatibility promise:** the core supports the current and previous major of each contract. Remote nodes may lag one minor version.

## Attached containers (sidecars)

A component may declare containers it needs, for example `cloudflared` or a database. They run as system-scope workloads on the instance's default container backend, not on Docker. Declared data paths automatically get a volume under the data directory and are included in backups. Host ports and extra privileges are listed in the manifest and shown to the admin for approval at install.

## Distribution and trust

| Aspect | Design |
|---|---|
| Packaging | OCI artifacts, one per platform; `.kpkg` for drop-in |
| Index | A signed JSON list made from a git repository (built, D362, below) |
| Signing | cosign bundles; minisign for air-gapped installs |
| Pinning | A lockfile records each digest; the host re-checks it at every start |
| Trust tiers | Official, verified publisher, unsigned. Unsigned needs an explicit admin setting |
| Privileges | Declared in the manifest (`permissions`) and shown at install. Enforced for `run.mode: wasm`, for every other mode not |
| Isolation | Each process component runs as its own user with systemd sandboxing, and gets a per-component token for its socket |

### Drop-in packages (built, D99)

```
hello-1.0.0.kpkg            tar, optionally gzipped
├── manifest.yaml           format: 1, id, kind, version, publisher, stability,
│                           contracts: {egress: ">=1.0 <2"}, run: {mode, binaries: {linux/amd64: bin/hello}}; run.python: "3.11" for a
│                           Python zip application: Kild starts it with an interpreter it finds
├── SHA256SUMS              every other file, `sha256  path`
├── SHA256SUMS.minisig      optional: minisign (Ed25519, prehashed) signature of SHA256SUMS
└── bin/hello …             one build per os/arch
```

`kild components pack <folder>` writes the sums and the archive (and keeps an existing signature only if it still matches). Sign with `minisign -S -m SHA256SUMS`; trust a publisher by adding their public key to `component.packages.trusted_keys`. Packages are loaded at start, on Rescan (`kild components packages rescan`, the Components screen) and on upload (`PUT /v1/component-packages/{file}`); a poll (`component.packages.watch`) is off by default. A refused package stays listed with its reason and fix. Instances of a package pick up a new version at their next restart.

### Native libraries (built, D99)

The library exports `kild_abi_version` (returns 1), `kild_v1_call(method, req, req_len, &resp, &resp_len)` (0 or a Connect code; the response is an encoded message, or an error message for a non-zero code) and `kild_v1_free`, plus optional `kild_v1_init` (instance id, state dir and log level as JSON), `kild_v1_flags` (bit 0: thread-safe, else calls are serialised) and `kild_v1_shutdown`. `method` is the full RPC path (`/kild.component.v1.ComponentService/GetInfo`, `/kild.egress.v1.EgressService/Ensure`), so the shim forwards every kind without knowing it. Unary calls only in ABI 1. The library must not unwind across the boundary, install signal handlers or write to stdout (the handshake line). A crash ends the shim, which the host restarts with backoff like any process component.

### WebAssembly (built, D367)

```yaml
kind: egress                               # chat, dns or egress
permissions: [{ name: internet, values: [api.example.com], why: It asks the gateway for its address. }]
run: { mode: wasm, binaries: { wasm: bin/hello.wasm } }
```

**How it runs.** `core/component/wasmhost` starts `f-wasm component` once per instance and talks to it in length-prefixed frames over stdin and stdout ([tools/f-wasm/README.md](../tools/f-wasm/README.md#components)). In the kild server the component is a `nativeshim.Library`, so the SDK serves it in process and the rest of Kild sees an ordinary component. When the child ends, the instance has crashed with the child's own words as the reason: restart with backoff, then Degraded. The guest is a `wasi:cli/run` program that pulls its calls ([WIT](../wit/kild-component/kild-component.wit)), so its source is the same as in process mode: `sh pack.sh wasm` in the Rust template. What an SDK does differently there is in [sdk/BEHAVIOUR.md](../sdk/BEHAVIOUR.md#webassembly).

**What it gets.** Its instance id and log level, memory, time, a log, and the calls Kild sends. No files, environment, arguments, programs, sockets or ports. `wasi:http` exists only when the signed manifest declares `internet`, and reaches only the hosts it names (none named: every public one), never private, metadata or this server's own addresses; `component.wasm.allow_cidrs` is the admin's exception. An import that was not declared is refused at install, with the line to add. `root`, `files`, `programs`, `network`, `devices` and `listen` are refused in its manifest, because it could never have them. `secrets` is accepted and says something Kild cannot take away: a component sees what Kild sends it, the credentials of its configuration included.

**Kinds.** Calls have one request and one answer and run one at a time. That fits chat, dns and egress. The table in `core/component/wasm.go` says for every other kind why not, and the install repeats it.

**Limits.** `component.wasm.*`: memory (all memories together), time per call and until it is ready, memory and threads of the compiler, message size, log lines, tables, parts, open handles, HTTP requests at once. Over a limit the call fails with what happened and the setting, and the instance starts again. It is compiled at every start: Kild keeps no compiled code, which would be native code in a file. What it does keep is the answer to `GetInfo`, beside the unpacked package and under its digest: the server waits for its packages before it listens, so a restart does not compile each one only to check it again. The answer is asked for again when the contracts this Kild speaks change.

| Threat | What holds | Pinned by |
|---|---|---|
| A call that never ends | An epoch deadline for each call; if the process itself hangs, Kild kills it 5 s later | `TestWasmComponentTimeout`, `TestWasmHostHostileChild`, `a_limit_ends_the_component_and_says_which` |
| It takes all memory, in one memory or many, in tables or in handles | One count over everything; the compiler has a limit of its own (`RLIMIT_DATA`, Linux) | `TestWasmComponentMemory`, `a_limit_ends_the_component_and_says_which` |
| It is native code under a `.wasm` name, or a precompiled `.cwasm` | The first bytes are checked at pack, in the index and at install; the process compiles, and never loads compiled code | `TestWasmComponentRefusals` |
| It asks for less than it uses | The imports are compared with the manifest before it runs | `TestWasmComponentPermissions`, `only_a_component_that_declares_what_it_imports_starts` |
| It reaches your private network, or a name that points into it | The address is checked after the name was looked up, for every connection | `requests_reach_the_declared_hosts_only`, `a_component_reaches_the_hosts_it_declares` |
| It breaks out of WebAssembly through a bug in Wasmtime | No capabilities, no files (name resolution's when it has internet), system calls filtered, no secrets of the server in its environment, one process per instance | `it_runs_behind_every_wall` |
| It broke out and lies to Kild: a huge length, an answer nobody asked for, silence | Lengths are capped before anything is allocated, an answer must fit the call that waits, a time limit from outside | `TestWasmHostHostileChild`, `TestWasmComponentHostileChild` |
| An index calls a program "sandboxed" | `platforms: ["wasm"]` and `run.mode: wasm` must agree | `TestIndexCheckPackages` |

What stays: a component can misuse the credentials it is given at the hosts it may reach, and one that broke out can connect to any address over TCP and UDP. The dashboard says "Sandboxed" with both halves: what it cannot do and what it still sees.

### The component index (built, D362)

`core/component/index` reads one or more indexes (`component.index.urls`), each an https address or a folder with its minisign key. An index is one `index.json` and its signature: a number that never goes down, an expiry, the publishers with their keys, the components with the SHA-256 of every package, and the revocations. It is made from a git repository with one file per component; the layout, its README and its CI check are the folder `index/` here, and `kild components index init|check|build` work on any copy of it. The owner signs by hand; no CI has the key.

**Two signatures, two jobs.** The index's key vouches for the list. The publisher's key signs the package. A package an index lists is refused when its own signature is missing or somebody else's.

**An installation**: the bytes are downloaded to a quarantine (kept copy, the index's folder, the mirror, then the publisher's addresses), cut off at the signed size and hashed. The archive is unpacked and compared with the index: id, kind, version, signature, permissions. Nothing of it has run until then. What is put into the drop-in folder is hashed again while it is copied. A record per component (`component.index.installed`) then tells the host which bytes and which key it may load under which id; that pin is all an index can make the host trust. An update restarts the instances that ran and waits for them; if one does not serve, the version before and its configuration come back. While something runs, an update does not start without a verified copy of the version before. An update a crash interrupted, on the way there or back, is finished or undone at the next start; until then nobody can start another one for that component.

**Which key.** Every version has exactly one key: the publisher's of today, or its own `key` when it is older than the last key change (`kild components index build` writes it). That key is what the card shows, what the tier is computed from, what an admin agrees to and what the package is checked with. An update may be signed by another key than the installed version only when the installed key handed over to it, forwards; a hand-over that ends at a known key proves nothing, since anybody can sign one about their own key. An installed component belongs to the index's key, not to its name.

**Permissions** (`permissions` in the manifest: root, files, programs, network, secrets, devices, listen, internet) are declared and signed by the publisher, shown before anything is installed, and compared at an update: more than before always waits for an admin. For a component in WebAssembly they are [enforced](#webassembly-built-d367). For every other one they are **not**, and every surface says so: it runs with the rights of the kild server.

| Threat | What holds | Pinned by |
|---|---|---|
| Somebody changes the list on the way or on disk | Signature over the bytes, checked before they are parsed and again when the kept copy is read | `TestIndexRefusals` |
| An old list is replayed to hide a fix or a warning | The highest number seen is kept in the database and in the kept file; either one is enough after a restart or a restore (go-tuf compared with zero there, CVE-2022-29173) | `TestIndexRollback` |
| A list is held back for ever | Expiry, then a grace; after it a warning, no automatic updates, and an installation asks a second time | `TestIndexFreeze` |
| Parts of two lists are combined | One signed file; list and signature must fit together | `TestIndexMixAndMatch` |
| The clock is wrong, or a list is from the future | Refused, and the message blames the clock | `TestIndexRefusals` |
| A mirror or a publisher's server lies | SHA-256 and size are the signed ones; the next address is tried | `TestIndexChecksum`, `TestIndexDownloads` |
| The package was signed by somebody else, or not at all | The package's own signature against the publisher's key, also when unsigned packages are allowed | `TestIndexPublisherKey`, `TestIndexUnsignedRefused` |
| The list shows fewer permissions than the package asks for | The signed manifest must not ask for more, `..` in a path included | `TestIndexPublisherKey`, `TestIndexCheckPackages` |
| The entry changes between reading and confirming | The answer carries a hash of package, key and permissions as shown | `TestIndexInstallUpdateRevoke` |
| The file is swapped between check and install, or later in the drop-in folder | Hashed again while it is put in place and at every load; the pin is for these bytes | `TestIndexSwappedPackage` |
| The unpacked folder is changed while Kild is down | Compared with the signed sums before it is used again, else replaced | `TestUnpackedFolderIntact` |
| Archive tricks: `..`, links, devices, duplicates, names equal on Windows, sparse files, data behind the end, a bomb | Refused while reading; sizes and counts are capped | `TestPackageArchiveTricks` |
| An index or a server of 1 GB, or one that never ends or stalls | Caps on both, a stall limit | `TestIndexRefusals`, `TestIndexDownloads` |
| An address or a redirect leads into the server's own network | The guarded client checks the address of every connection after DNS; https only | `TestIndexInternalAddress`, `TestIndexDownloads` |
| A publisher's key is replaced by a thief | Accepted only when the installed key signed the change or the index reviewed it; reviewed ones are shown and never automatic | `TestPublisherKeyChange`, `TestKeyChanges` |
| A thief claims that their key was followed by a known one, or signs new versions with a key that was replaced | Changes count forwards from the installed key only; the repository's check wants today's key for everything new | `TestPublisherKeyChange`, `TestIndexCheck` |
| A good component turns greedy | An update with more permissions is never automatic and marks what is new | `TestUpdateMorePermissions`, `TestMorePermissions` |
| A version says it is sandboxed and a program is installed, or a sandboxed component updates to a program with the same list | The WebAssembly package always wins over a build for the platform, every entry with the same bytes must agree, and leaving the sandbox counts as asking for more | `TestIndexSandbox`, `TestIndexCheckPackages` |
| A second index offers the same id, or calls itself like the first | Both are shown with their source; updates come only from the index it was installed from, known by its key; a taken name is refused, and one that became free does not inherit | `TestIndexNameClash` |
| A name that looks like another one, in the id or on the card | Refused by the repository's check, marked on the card. Compared by what they look like: accents, digits, letters of other alphabets (UTS #39) | `TestIndexLookalikes`, `TestIndexNames` |
| A publisher, a component or an index with a name like Kild's | Refused by the repository's check; in Kild's own index, where one publisher is Kild, it tells the reviewer to compare the key. An index that calls itself so is refused by the server too; a publisher or component is marked "This is not from Kild" | `TestNames`, `TestIndexBorrowedNames`, `TestIndexNameClash` |
| A name of blank letters, a kind nobody knows | The id is shown instead; an unknown kind is called by its own word and cannot be installed | `TestIndexBorrowedNames` |
| Published packages are replaced, a warning is taken back, a component changes hands | The repository's check compares with the published list | `TestIndexCheck` |
| Text or pictures in an entry attack the browser, or tell who looks | Plain text without control and reordering characters; https links; icons by name only | `TestIndexContentSafe` |
| Two installations of one component at once, one during a removal, or several components side by side | One at a time per component; what they share is locked | `TestIndexConcurrentInstalls` |
| A lost copy of the list or a clock that was ahead puts off the next check | Read again at once | `TestIndexDue` |
| An update does not start, or Kild stops in the middle, also on the way back | Back to the version before with its configuration | `TestIndexUpdateRollback`, `TestIndexInterruptedUpdate` |

**What does not hold**: a malicious publisher with an honest-looking entry. The index's owner reads every pull request for that, automatic updates wait 12 hours, and a revocation reaches a server at its next check (24 hours by default). The index installs on the server itself, not on other nodes: put the package into a node's drop-in folder.

### Support tiers (built, D99)

| Tier | Meaning |
|---|---|
| Official | Built into Kild or signed with Kild's release key; tested in CI against the conformance suite |
| Verified | Signed by a publisher key this instance trusts, or by the publisher an index vouches for |
| Community | Unsigned, loaded because `component.packages.allow_unsigned` is on |
| Experimental | Declared `stability: experimental` by its author, whatever the signature |

The tier is computed from where the component comes from and its declared stability, never set by hand. It shows on component cards and pages, on package rows and in the generated component docs.

Helper binaries a component needs (crun, BuildKit, a proxy, a guest kernel) are downloaded when an admin enables the component, pinned by digest in a manifest signed with each release.

## SDKs and conformance

- **SDKs** handle the handshake, health, typed config decoding, structured logs and the schema linter. Go first (P0), TypeScript (P3, `sdk/ts`: process mode on Node, Connect unary and server streaming; see its README), Rust (`sdk/rust`) and Python (`sdk/python`) with P4 (D366). What each must do is one list, `sdk/BEHAVIOUR.md`, and one black-box test drives all four through it (`just test-sdks`). `kild components new <name> --lang rust|python` writes a project that passes its suite and packs.
- **`kild conformance --kind <kind> <component>`** runs golden scenarios against a component. Every first-party component must pass in CI, and third parties get the same tool. For backends the suite includes "survive a restart with workloads running".
- **Fake components** (`c/fake`, `net/fake`, `b/fake` and so on) implement each contract in memory. They power dev mode, UI work on Windows and the core's own tests.
- **Support tiers** are published per component and per combination: tested in CI, expected to work, or experimental.
