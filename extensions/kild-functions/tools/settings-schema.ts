// Writes the JSON schema of .kild/function.json (a function's triggers and
// limits, D122) from Kild's OpenAPI document, so the editor validates and
// completes exactly what the API accepts. Run by scripts/build-vscode-ext.sh:
//   bun tools/settings-schema.ts <gen/openapi/kild.json> <out.json>
const [from, to] = process.argv.slice(-2);
const doc = await Bun.file(from).json();
const all: Record<string, Record<string, unknown>> = doc.components?.schemas ?? {};
const spec = all.Spec as { properties?: Record<string, unknown> } | undefined;
if (!spec?.properties) throw new Error(`settings-schema: ${from} has no components.schemas.Spec: regenerate it (just gen)`);
const keys = ["http", "schedules", "queues", "limits", "permissions", "telemetry"];
// What the Go structs leave undocumented.
const docs: Record<string, Record<string, string>> = {
  Limits: {
    timeoutMs: "Longest one invocation may run, in ms (0: functions.invoke.timeout).",
    memoryMb: "Memory one instance may use, in MiB (0: the runner's default).",
    concurrency: "Invocations running at once (0: the runner's default).",
  },
  Permissions: { read: "Paths it may read (f/deno).", write: "Paths it may write (f/deno)." },
};
const defs: Record<string, unknown> = {};
const take = (v: unknown): unknown => {
  if (Array.isArray(v)) return v.map(take);
  if (!v || typeof v !== "object") return v;
  const o: Record<string, unknown> = {};
  for (const [k, x] of Object.entries(v)) {
    if (k === "$ref" && typeof x === "string") {
      const name = x.split("/").pop()!;
      if (!(name in defs)) {
        defs[name] = {};
        const d = take(all[name]) as Record<string, unknown>;
        const props = d.properties as Record<string, Record<string, unknown>> | undefined;
        for (const [p, text] of Object.entries(docs[name] ?? {})) if (props?.[p] && !props[p].description) props[p].description = text;
        delete d.$schema; // huma's per-schema link
        if (props) delete props.$schema;
        defs[name] = { ...d, additionalProperties: false };
      }
      o.$ref = `#/definitions/${name}`;
    } else o[k] = take(x);
  }
  return o;
};
const properties: Record<string, unknown> = { $schema: { type: "string" } };
for (const k of keys) properties[k] = take(spec.properties[k]);
properties.http = { ...(properties.http as object), description: "The HTTP trigger." };
properties.schedules = { ...(properties.schedules as object), description: "Cron triggers: each fires the function's scheduled handler." };
properties.queues = { ...(properties.queues as object), description: "Queue triggers: each delivers batches to the function's queue handler." };
properties.limits = { ...(properties.limits as object), description: "Bounds on one invocation." };
properties.permissions = { ...(properties.permissions as object), description: "What an isolate may touch (f/deno enforces all four)." };
properties.telemetry = { ...(properties.telemetry as object), description: "Tracing, log tags and metrics of this function (the global kild API); unset fields follow functions.telemetry.*." };
await Bun.write(
  to,
  JSON.stringify(
    {
      $schema: "http://json-schema.org/draft-07/schema#",
      title: "Kild function triggers and limits",
      description: "This function's triggers and limits. Saving updates your working copy; Deploy (Kild sidebar) makes them live with the code.",
      type: "object",
      additionalProperties: false,
      properties,
      definitions: defs,
    },
    null,
    2,
  ) + "\n",
);
