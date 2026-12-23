// The Spin import in the browser (?mock=1): an application with every kind of row, in the words of the server
// (core/api/ops_imports_spin*.go). What it stages is remembered, so a second import shows "Update" and "Unchanged",
// but it is not put on the canvas. In the repository field: "private", "slow" and "changed" show their errors, "many"
// an application with 60 components, and "none" one that cannot run here.
import { ApiError } from "@/api/api";
import type { spinApi, SpinPreview, SpinRow } from "./spin";

type Body = { environmentId: string; repository?: { url: string }; manifest?: string; values: Record<string, string>; skip?: string[] };

const wait = (ms: number) => new Promise((r) => setTimeout(r, ms));
const failed = (detail: string) => new ApiError(422, "That Spin application can't be imported", detail, "import_failed");

const row = (r: Partial<SpinRow> & Pick<SpinRow, "key" | "kind" | "title">): SpinRow => ({ group: "becomes", action: "create", notes: [], optional: false, ...r });
const component = (id: string, r: Partial<SpinRow> = {}): SpinRow =>
  row({
    key: `component/${id}`, kind: "function", title: id, optional: true, detail: `answers /${id}/... · ghcr.io/acme/${id}:1.4.0`,
    check: { state: "runs", text: "The runner has everything it asks for.", missing: [] }, ...r,
  });
const variable = (name: string, v: Partial<NonNullable<SpinRow["value"]>>, r: Partial<SpinRow> = {}): SpinRow =>
  row({ key: `variable/${name}`, kind: "variable", title: name, detail: `${v.secret ? "Sealed shared" : "Shared"} variable SHOP_${name.toUpperCase()}`, value: { variable: name, secret: false, required: false, filled: false, ...v }, ...r });

const ROWS: SpinRow[] = [
  component("storefront", { detail: "answers /... · apps/storefront/storefront.wasm in the repository", notes: ["Its rules send /api/... to api and /webhooks/... to payment-provider-webhook-receiver-and-dispatcher-eu-central-1."] }),
  component("api", { detail: "answers /api/... · runs at */5 * * * * UTC · ghcr.io/acme/shop-api:1.4.0", notes: ["The address in DATABASE_URL is that of the new database Postgres."] }),
  component("payment-provider-webhook-receiver-and-dispatcher-eu-central-1", {
    detail: "answers /webhooks/... · registry.internal.acme-payments.example.com/platform/webhooks/payment-provider-webhook-receiver-and-dispatcher:2026.12.23-rc.4",
    reason: "its registry wants a login", fix: "add the login to registry.mirror.logins, or make the package public",
    check: { state: "login", text: "registry.internal.acme-payments.example.com wants a login and Kild has none that works, so the component could not be read and a deployment would fail. An admin adds the login for registry.internal.acme-payments.example.com to registry.mirror.logins (Settings → Registry).", missing: [] },
  }),
  component("thumbnails", { detail: "no public address · compiled by Kild from apps/thumbnails/src/lib.rs", check: { state: "unread", text: "Kild compiles it with its own Rust toolchain and not with the file's build command: it is checked at the first deployment.", missing: [] } }),
  row({ key: "kv/default", kind: "kv", title: "shop-default", detail: "Key-value store for the label default. It starts empty: the data of your Spin application is not copied." }),
  row({ key: "database/postgres", kind: "database", title: "Postgres", optional: true, detail: "PostgreSQL database. database_url gets its address. It starts empty." }),
  variable("region", { filled: true, default: "eu-central-1" }),
  variable("page_size", { filled: true, default: "50" }, { notes: ["Products on one page"] }),
  variable("store_name", { required: true }, { group: "needs", notes: ["The name customers see at the top of every page and in each mail"] }),
  variable("payment_api_key", { secret: true }, { group: "needs", notes: ["The file has a default for this secret. Everyone who can read the file knows it, so it is not used: make a new one."] }),
  component("recommendations", {
    group: "lost", action: "none", optional: false, detail: undefined,
    reason: "the component imports fermyon:spin/llm@2.0.0 and wasi:nn/graph@0.2.0-rc-2024-10-28, which this runner does not provide", fix: "change what is named here, build it again and import again",
    check: { state: "missing", text: "", missing: [
      { name: "fermyon:spin/llm@2.0.0", label: "language models", cause: "the llm module of the Spin SDK", fix: "Call a model provider over HTTP" },
      { name: "wasi:nn/graph@0.2.0-rc-2024-10-28", label: "neural networks", fix: "Call a model provider over HTTP" },
    ] },
  }),
  row({ key: "lost/1", group: "lost", kind: "other", action: "none", title: "Redis trigger of order-events-consumer", reason: "Kild has no Redis trigger", fix: "send the messages to a Kild queue, which calls the function", line: 48 }),
];
const NOTES = ["Line 12: the application's authors are not kept.", "No imported component uses these variables, so they are left out: old_region, legacy_token."];

const staged = new Map<string, string[]>(); // what an earlier import left out, by environment and application

function plan(b: Body, apply: boolean): SpinPreview {
  const from = b.repository?.url ?? b.manifest ?? "";
  if (/private/.test(from)) throw failed(`https://${from} answered 404 Not Found: it does not exist, or it is private. A private repository needs a source provider that reaches it (Settings → Components → g/github).`);
  if (/slow/.test(from)) throw failed("The repository did not answer within imports.spin.read_timeout (2m0s). Try again, or have an admin raise it.");
  const app = /^\s*name\s*=\s*"(.+)"/m.exec(from)?.[1] ?? (/many/.test(from) ? "marketplace" : "shop");
  const id = `${b.environmentId}/${app}`;
  const before = staged.get(id);
  const skip = b.skip ?? before ?? [];
  const all = /none/.test(from) ? ROWS.filter((r) => r.group === "lost") : /many/.test(from) ? [...ROWS, ...Array.from({ length: 56 }, (_, i) => component(`service-${i + 1}`))] : ROWS;
  const rows = all.map((r): SpinRow => {
    if (r.optional && skip.includes(r.key)) return { ...r, action: "skip", detail: "Left out", notes: [] };
    const typed = !!r.value && !!b.values[r.value.variable];
    const filled = !!r.value && (r.value.filled || typed || !!before);
    const next: SpinRow = r.value ? { ...r, group: filled ? "becomes" : r.group, value: { ...r.value, filled } } : r;
    if (!before || r.group === "lost") return next;
    return r.key === "component/api" ? { ...next, action: "update", notes: ["Changed here since the last import, and kept: LOG_LEVEL."] } : { ...next, action: before.includes(r.key) ? "create" : "unchanged" };
  });
  if (apply) staged.set(id, skip);
  return { app, version: 2, commit: b.repository ? "4f1c2ab" : undefined, planHash: `${id}:${skip.join()}`, rows, notes: NOTES, applied: apply };
}

export const mockSpin: typeof spinApi = {
  async preview(b) {
    await wait(700);
    return plan(b, false);
  },
  async apply(b: Body) {
    await wait(500);
    if (/changed/.test(b.repository?.url ?? "")) throw new ApiError(409, "It changed since you looked", "The application, one of its components or this environment is not what the preview showed. Nothing was staged: look at the preview again, then import.", "import_changed");
    return plan(b, true);
  },
};
