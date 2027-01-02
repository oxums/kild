// Connect: the endpoint, region and bucket name, the variables a service
// references to use it (`${{ Media.ACCESS_KEY_ID }}`, which also draws the
// wire), and ready-made snippets for the usual clients, either with those
// references (for a Kild service) or with the values (for your laptop).
import { useState } from "react";
import { useResource } from "@/api/queries";
import { useChoice } from "@/lib/choice";
import { CopyButton } from "@/panel/CopyButton";
import { Segmented } from "@/ui/segmented";
import { Hold } from "@/ui/skeleton";
import { Tabs } from "@/ui/tabs";
import { useBucket, useKeys } from "./queries";
import { bucketVariables, reference, referenced, snippet, snippetTabs, type SnippetId } from "./snippets";

function Row({ label, value }: { label: string; value: string }) {
  return (
    <div className="flex h-8 items-center gap-3">
      <span className="w-20 shrink-0 text-xs text-fg-subtle">{label}</span>
      <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg select-all">{value}</span>
      <CopyButton text={value} what={label.toLowerCase()} />
    </div>
  );
}

export function ConnectTab({ envId, bucketId }: { envId: string; bucketId: string }) {
  const r = useResource(envId, bucketId);
  const b = useBucket(envId, bucketId).data;
  const { data: keys, isPending } = useKeys(envId, bucketId);
  const [mode, setMode] = useState<"refs" | "values">("refs");
  const [tab, setTab] = useChoice<SnippetId>("bucket-client", snippetTabs.map((s) => s.id), "aws-js");
  if (!r || !b) return null;
  const key = keys?.find((k) => k.current) ?? keys?.[0];
  const creds = mode === "refs" ? referenced(r.name) : { endpoint: b.endpoint, region: b.region, bucket: b.s3Name, accessKeyId: key?.accessKeyId ?? "<access key id>" };
  const code = snippet(tab, creds, b.name.toLowerCase().replace(/[^a-z0-9]+/g, "-") || "kild");

  return (
    <div className="flex flex-col gap-5">
      <section className="rounded-lg bg-surface px-3 py-1.5 shadow-[0_0_0_1px_var(--color-line)]">
        <Row label="Endpoint" value={b.endpoint} />
        <Row label="Region" value={b.region} />
        <Row label="Bucket" value={b.s3Name} />
        {isPending ? <Hold /> : key && <Row label="Key id" value={key.accessKeyId} />}
      </section>

      <section className="flex flex-col gap-1.5">
        <span className="text-xs font-medium text-fg-muted">Variables</span>
        <p className="text-2xs text-pretty text-fg-subtle">Paste a reference into a service's Variables: it resolves on deploy and draws a wire to this bucket. Secrets stay sealed.</p>
        <ul className="mt-1 flex flex-col">
          {bucketVariables.map((v) => {
            const ref = reference(r.name, v.key);
            return (
              <li key={v.key} className="flex h-8 items-center gap-2 border-b border-line/60 last:border-0" title={v.description}>
                <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg">{ref}</span>
                <span className="hidden truncate text-2xs text-fg-subtle sm:block">{v.description}</span>
                <CopyButton text={ref} what={`${v.key} reference`} />
              </li>
            );
          })}
        </ul>
      </section>

      <section className="flex flex-col gap-2">
        <div className="flex items-center justify-between">
          <span className="text-xs font-medium text-fg-muted">Snippets</span>
          <Segmented
            size="sm"
            aria-label="Snippet values"
            value={mode}
            onChange={setMode}
            items={[
              { value: "refs", label: "For a service", title: "Uses ${{ … }} references" },
              { value: "values", label: "For your machine", title: "Uses the values; the secret is shown once when a key is made" },
            ]}
          />
        </div>
        <Tabs<SnippetId> aria-label="Client" value={tab} onChange={setTab} items={snippetTabs.map((s) => ({ value: s.id, label: s.label }))} className="overflow-x-auto [scrollbar-width:none]" />
        <div className="relative">
          <pre className="max-h-80 overflow-auto rounded-md bg-canvas p-3 pr-10 font-mono text-2xs leading-5 text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]">{code}</pre>
          <CopyButton text={code} what="snippet" className="absolute top-2 right-2" />
        </div>
      </section>
    </div>
  );
}
