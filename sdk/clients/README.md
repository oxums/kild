# Sandbox clients

Clients for Kild's sandbox API (D90): create a sandbox, run commands, read and
write its files, pause and resume it, snapshot it and start new sandboxes from
a snapshot, set its timeout, delete it. They are generated from the server's
OpenAPI document; do not edit the generated code.

| Language | Where | Generator |
|---|---|---|
| TypeScript | `typescript/src/gen` | [@hey-api/openapi-ts](https://heyapi.dev) 0.99 (the web app's, from `web/tools/api-client`) |
| Python | `python/kild_sandbox` | [openapi-python-client](https://github.com/openapi-generators/openapi-python-client) 0.28 |

`openapi.json` is the subset they are built from: the operations tagged
Sandboxes and Files (the Files API takes a sandbox id as `{id}`), and the
schemas they use.

## Regenerate

```sh
just gen-sdk
```

which runs, from the repository root:

```sh
go run ./cmd/kild openapi -o gen/openapi/kild.json   # the server's whole API (also part of `just gen`)
go run ./sdk/clients/gen                              # → sdk/clients/openapi.json
cd web/tools/api-client && ./node_modules/.bin/openapi-ts -i ../../../sdk/clients/openapi.json \
  -o ../../../sdk/clients/typescript/src/gen -c @hey-api/client-fetch -p @hey-api/typescript @hey-api/sdk --no-log-file
uvx --from "openapi-python-client==0.28.*" openapi-python-client generate --path sdk/clients/openapi.json \
  --output-path sdk/clients/python --overwrite --config sdk/clients/python-config.yaml
```

Needs Go, Bun (`just setup`) and [uv](https://docs.astral.sh/uv/) (`uvx` fetches the Python generator once).

## Use

Every call needs a token: Settings → Tokens, sent as `Authorization: Bearer kild_pat_…`.
`{id}` in `/v1/environments/{id}/…` is the environment the sandbox lives in.

TypeScript:

```ts
import { createClient } from "./typescript/src/gen/client";
import { createSandbox, execSandbox, pauseSandbox, resumeSandbox, snapshotSandbox, deleteSandbox } from "./typescript/src/gen";

const client = createClient({ baseUrl: "https://kild.example.com", headers: { Authorization: `Bearer ${process.env.KILD_TOKEN}` } });
const o = { client, throwOnError: true } as const;

const { data: sb } = await createSandbox({ ...o, path: { id: envId }, body: { image: "python:3.13-slim" } });
const { data: run } = await execSandbox({ ...o, path: { id: sb.id }, body: { command: "python -c 'print(6*7)'" } });
console.log(run.exitCode, run.stdout); // 0 "42\n"
await pauseSandbox({ ...o, path: { id: sb.id } });   // memory and files saved, nothing runs
await resumeSandbox({ ...o, path: { id: sb.id }, body: {} });
const { data: snap } = await snapshotSandbox({ ...o, path: { id: sb.id }, body: { name: "warm" } });
await createSandbox({ ...o, path: { id: envId }, body: { snapshot: snap.id } });
await deleteSandbox({ ...o, path: { id: sb.id } });
```

Python:

```python
from kild_sandbox import AuthenticatedClient
from kild_sandbox.api.sandboxes import create_sandbox, exec_sandbox, pause_sandbox, resume_sandbox, delete_sandbox
from kild_sandbox.models import SandboxCreate, SandboxExec, TimeoutInBody

client = AuthenticatedClient(base_url="https://kild.example.com", token=os.environ["KILD_TOKEN"])
sb = create_sandbox.sync(client=client, id=env_id, body=SandboxCreate(image="python:3.13-slim"))
run = exec_sandbox.sync(client=client, id=sb.id, body=SandboxExec(command="python -c 'print(6*7)'"))
print(run.exit_code, run.stdout)
pause_sandbox.sync(client=client, id=sb.id)
resume_sandbox.sync(client=client, id=sb.id, body=TimeoutInBody())
delete_sandbox.sync_detailed(client=client, id=sb.id)
```

Streaming output (`POST /v1/sandboxes/{id}/exec/stream`) answers NDJSON lines
(`{"stdout":…}`, `{"stderr":…}`, then `{"exitCode":…}`); the generators do
not model NDJSON bodies, so read it with the client's HTTP layer
(`client.get_httpx_client().stream("POST", …)` in Python, `fetch` and a
`ReadableStream` reader in TypeScript).
