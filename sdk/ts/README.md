# @kild/component-sdk

Write Kild components in TypeScript. A component is a process the Kild host starts; this
runtime does everything components share, the same way the Go SDK (`sdk/go`) does:

- the handshake (`kild|1|unix|<socket>`; loopback TCP on Windows and when the socket cannot be made), with the host's magic cookie and token;
- Connect-protocol serving over HTTP/2 cleartext (unary and server-streaming calls, binary Protobuf);
- `kild.component.v1` from your hooks: GetInfo, ValidateConfig (your JSON Schema, then your `validate`),
  Configure (atomic: a rejected config keeps the old one), TestConfig, ResolveOptions, MigrateConfig, Reconcile;
- the gRPC health service (SERVING once configured, and your `health` hook passes);
- JSON logs on stderr, which the host shows in the component's log view;
- a graceful stop when the host closes stdin or sends SIGTERM: running calls get `graceMs` (3 seconds), then `close` runs.

[`sdk/BEHAVIOUR.md`](https://github.com/oxums/kild/blob/master/sdk/BEHAVIOUR.md) is the exact list, for every SDK, and `just test-sdks ts` checks it.

Types for every contract are generated from `proto/` into `src/gen` by `just gen`.

## Install

```sh
npm install @kild/component-sdk
```

Node 22.18 or newer, which runs your own `.ts` files as they are.

## A component in 40 lines

See [`example/hello.ts`](https://github.com/oxums/kild/blob/master/sdk/ts/example/hello.ts), an egress component:

```ts
import { ConnectError, serve, service } from "@kild/component-sdk";
import { EgressService, PathKind } from "@kild/component-sdk/gen/kild/egress/v1/egress_pb.js";

serve<{ port: number }>((env) => ({
  info: {
    id: "e/hello-ts", kind: "egress", version: "0.1.0", displayName: "Hello egress (TypeScript)",
    contracts: { egress: ["1.0"] }, stability: "experimental",
    instanceSchema: { type: "object", properties: { port: { type: "integer", default: 3128 } } },
  },
  configure(cfg) { env.log.info("configured", { port: cfg.port }); },
  services: [
    service(EgressService, {
      getCapabilities: () => ({ capabilities: { kinds: [PathKind.L7] } }),
      ensure(req) {
        if (!req.projectId) throw new ConnectError("invalid_argument", "project_id is required");
        return { path: { id: `hello-${req.projectId}`, redirectTcpPort: 3128 } };
      },
      // methods left out answer Unimplemented
    }),
  ],
}));
```

`service(Desc, impl)` is typed from the generated descriptor: each method gets its request message and
returns its response's init shape (plain objects are fine). Throw `ConnectError(code, message)` for a
specific status; any other error is `unknown`. Write error messages that say what happened, why, and how
to fix it: the dashboard shows them as they are.

## Test it

```sh
kild conformance --kind egress node hello.ts     # your own component
```

In Kild's repository:

```sh
cd sdk/ts && bun install          # or npm install
kild conformance --kind egress node sdk/ts/example/hello.ts
go test ./sdk/ts/                 # the same suites, from Go
```

Node 22.18 or newer runs the `.ts` files directly (type stripping), so there is no build step. The
code sticks to erasable TypeScript (`erasableSyntaxOnly`), and `bun run check` type-checks it.

## Ship it

Package it as a drop-in (`docs/04-component-system.md`, D99). The host runs `run.binaries` directly,
so give each platform a launcher: a single executable from `bun build --compile example/hello.ts`
(one per `os/arch`), or a script that runs node.

```yaml
# manifest.yaml
format: 1
id: e/hello-ts
kind: egress
version: 0.1.0
publisher: you
stability: experimental
contracts: { egress: ">=1.0 <2" }
run:
  mode: process
  binaries: { linux/amd64: bin/hello-linux-amd64, linux/arm64: bin/hello-linux-arm64 }
```

```sh
kild components pack ./hello-pkg -o hello-0.1.0.kpkg
minisign -S -m hello-pkg/SHA256SUMS   # optional; then pack again to include the signature
kild components packages add hello-0.1.0.kpkg
```

An unsigned package loads only where `component.packages.allow_unsigned` is on (as the Community tier);
a signature from a key in `component.packages.trusted_keys` makes it Verified.

## Limits

- Unary and server-streaming methods only (client and bidi streaming need the Go, Rust or Python SDK).
- One thread: a handler in blocking code holds up everything, health and the stop too. The host then restarts or kills it.
- Binary Protobuf only (the host always speaks it); no compression.
