// Connect: the address and tokens (tokens copied without ever being shown,
// read inside the click; manage permission), the variables Connect to
// key-value stages and the references to paste by hand, what this store can
// do (ordered lists, watch, versions), and ready-made snippets for the Go,
// TypeScript and Python clients and curl, with the variable names they read.
import { Cable, KeyRound } from "lucide-react";
import type { ReactNode } from "react";
import { useResource } from "@/api/queries";
import { canvasHandle } from "@/canvas/handle";
import { compatOn } from "@/compat/ops";
import { envNames } from "@/lib/envnames";
import { useChoice } from "@/lib/choice";
import { cn } from "@/lib/cn";
import { CopyButton } from "@/panel/CopyButton";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Skeleton } from "@/ui/skeleton";
import { Tabs } from "@/ui/tabs";
import { Tip } from "@/ui/tooltip";
import { kvApi } from "./api";
import { connectServiceMenu } from "./connect";
import { reference, snippet, type SnippetLang } from "./logic";
import { notFound, useKV } from "./queries";
import { openKVDialog } from "./store";

function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex h-8 items-center gap-2 text-xs">
      <span className="w-32 shrink-0 font-mono text-[11px] text-fg-subtle">{label}</span>
      {children}
    </div>
  );
}

const langs: { value: SnippetLang; label: string }[] = [
  { value: "ts", label: "TypeScript" },
  { value: "go", label: "Go" },
  { value: "python", label: "Python" },
  { value: "curl", label: "curl" },
];

export function ConnectTab({ envId, kvId }: { envId: string; kvId: string }) {
  const r = useResource(envId, kvId);
  const q = useKV(kvId);
  const v = q.data;
  const [lang, setLang] = useChoice<SnippetLang>("kv-client", langs.map((l) => l.value), "ts");
  if (!r) return null;
  const names = envNames(r.name, "kv");
  const code = snippet(lang, r.name);
  const token = (which: "token" | "readToken") => () => kvApi.connection(kvId).then((c) => c[which]);
  const caps = v?.capabilities;

  return (
    <div className="flex flex-col gap-5">
      <section className="flex flex-col gap-0.5 rounded-lg bg-surface px-3 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
        {v ? (
          <>
            <Row label="KV_URL">
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg-muted select-all" title={v.url}>
                {v.url}
              </span>
              <CopyButton text={v.url} what="KV_URL" />
            </Row>
            <Row label="KV_TOKEN">
              <span className="min-w-0 flex-1 text-fg-subtle">Read and write · never shown</span>
              <CopyButton text={token("token")} what="KV_TOKEN" />
            </Row>
            <Row label="KV_READ_TOKEN">
              <span className="min-w-0 flex-1 text-fg-subtle">Read only · never shown</span>
              <CopyButton text={token("readToken")} what="KV_READ_TOKEN" />
            </Row>
            <div className="flex h-8 items-center gap-2">
              <span className="flex-1 text-2xs text-pretty text-fg-subtle">
                Copying a token needs manage permission and is audited. Token generation <span className="font-mono tabular">{v.tokenGeneration}</span>.
              </span>
              <Tip content="Revokes every token of this store at once">
                <Button size="xs" variant="secondary" icon={KeyRound} onClick={() => openKVDialog({ kind: "rotate", kvId })}>
                  Rotate tokens…
                </Button>
              </Tip>
            </div>
          </>
        ) : q.isPending ? (
          <Skeleton className="my-1 h-[126px]" />
        ) : (
          <p className="py-1.5 text-xs text-fg-subtle">{q.isError && !notFound(q.error) ? "Couldn't load the store's address." : "Its address and tokens exist once the store is deployed."}</p>
        )}
      </section>

      <section className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between">
          <span className="text-xs font-medium text-fg-muted">Variables</span>
          <Button size="xs" variant="secondary" icon={Cable} onClick={(e) => {
              const m = connectServiceMenu(envId, kvId);
              openContextMenu(e, m.kind === "submenu" && !m.disabled ? m.items : [{ kind: "label", label: (m.kind === "submenu" && m.disabled) || "Nothing to connect" }]);
            }}>
            Connect a service…
          </Button>
        </div>
        <p className="text-2xs text-pretty text-fg-subtle">
          Connect to key-value on a service's card stages these two as references: they resolve on deploy and draw a wire to this store. Or paste a reference into its Variables yourself.
        </p>
        <ul className="mt-1 flex flex-col">
          {[
            { name: names.url, key: "KV_URL", what: "The data API address" },
            { name: names.token, key: "KV_TOKEN", what: "Read and write, secret" },
            { name: `${names.token.slice(0, -"TOKEN".length)}READ_TOKEN`, key: "KV_READ_TOKEN", what: "Read only, secret; add it by hand" },
            ...(compatOn(r) ? [{ name: "REDIS_URL", key: "REDIS_URL", what: "The connection string for Redis clients, secret" }] : []),
          ].map((x) => (
            <li key={x.key} className="flex h-8 items-center gap-2 border-b border-line/60 last:border-0" title={x.what}>
              <span className="w-44 shrink-0 truncate font-mono text-[11px] text-fg-muted">{x.name}</span>
              <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-fg">{reference(r.name, x.key)}</span>
              <CopyButton text={reference(r.name, x.key)} what={`${x.key} reference`} />
            </li>
          ))}
        </ul>
        <p className="text-2xs text-pretty text-fg-subtle">
          {compatOn(r) ? "Redis clients use REDIS_URL. Its keys and snippets are in " : "Using a Redis client? Turn on the connection string in "}
          <button type="button" className="text-accent hover:underline" onClick={() => canvasHandle.get()?.openResource(kvId, "settings")}>
            Settings
          </button>
          .
        </p>
      </section>

      {caps && (
        <section className="flex flex-col gap-1.5">
          <span className="text-xs font-medium text-fg-muted">This store ({v!.store})</span>
          <ul className="grid grid-cols-2 gap-x-4 gap-y-1 text-2xs">
            {[
              { on: caps.orderedList, yes: "Lists sorted by key", no: "Lists in no order; a key may repeat" },
              { on: caps.watch, yes: "Watch streams changes (GET /watch)", no: "No watch: GET /watch answers 501, poll instead" },
              { on: caps.cas, yes: "Versions checked (If-Match, If-None-Match)", no: "Versions not checked: writes always win" },
              { on: caps.snapshotExport, yes: "Export is one consistent snapshot", no: "Export reads keys as it goes" },
            ].map((c) => (
              <li key={c.yes} className={cn("flex items-center gap-1.5", c.on ? "text-fg-muted" : "text-warning")}>
                <span className={cn("size-1.5 shrink-0 rounded-full", c.on ? "bg-live" : "bg-warning")} aria-hidden />
                {c.on ? c.yes : c.no}
              </li>
            ))}
          </ul>
        </section>
      )}

      <section className="flex flex-col gap-2">
        <span className="text-xs font-medium text-fg-muted">Snippets</span>
        <Tabs<SnippetLang> aria-label="Client" value={lang} onChange={setLang} items={langs} className="overflow-x-auto [scrollbar-width:none]" />
        <div className="relative">
          <pre className="max-h-80 overflow-auto rounded-md bg-canvas p-3 pr-10 font-mono text-2xs leading-5 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] [scrollbar-width:thin]">{code}</pre>
          <CopyButton text={code} what="snippet" className="absolute top-2 right-2" />
        </div>
      </section>
    </div>
  );
}
