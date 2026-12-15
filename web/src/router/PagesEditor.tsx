// Custom error, building and maintenance pages: one HTML page per situation, a live
// preview (a sandboxed iframe, scripts off) with sample placeholder values,
// "Start from Kild's page", and a size meter against router.pages.max_bytes.
// Used for a service's own pages (staged as config.errorPages) and for a
// project's defaults (saved directly, audited).
import { FileCode2 } from "lucide-react";
import { useState } from "react";
import { cn } from "@/lib/cn";
import { Button } from "@/ui/button";
import { Segmented } from "@/ui/segmented";
import type { Pages } from "./api";

type Kind = keyof Pages;
const kinds: { value: Kind; label: string; status: string }[] = [
  { value: "upstreamError", label: "App error", status: "502" },
  { value: "building", label: "Building", status: "503" },
  { value: "deploying", label: "Starting", status: "503" },
  { value: "failed", label: "Deploy failed", status: "503" },
  { value: "waking", label: "Waking up", status: "503" },
  { value: "maintenance", label: "Maintenance", status: "503" },
];

/** What {{state}} reads on each page (core/router.StateTitle). */
const stateOf: Partial<Record<Kind, string>> = { deploying: "Starting", failed: "Deploy failed" };

const sample = (html: string, status: string, retry: number, accent: string, state: string) =>
  html
    .replaceAll("{{service}}", "Web app")
    .replaceAll("{{retry_after}}", String(retry))
    .replaceAll("{{request_id}}", "7f3c9a2e-…")
    .replaceAll("{{status}}", status)
    .replaceAll("{{state}}", state)
    .replaceAll("{{accent}}", accent);

export function PagesEditor({
  title,
  description,
  pages,
  builtin,
  maxBytes,
  building,
  onSave,
}: {
  title: string;
  description: string;
  pages: Pages;
  builtin?: Pages;
  maxBytes?: number;
  /** The project's building page settings: the preview's countdown and accent. */
  building?: { retryAfter: number; accent: string };
  onSave(p: Pages): Promise<unknown>;
}) {
  const [kind, setKind] = useState<Kind>("upstreamError");
  const [draft, setDraft] = useState<Pages>(pages);
  const key = JSON.stringify(pages);
  const [seen, setSeen] = useState(key);
  if (key !== seen) {
    setSeen(key);
    setDraft(pages);
  }
  const html = draft[kind] ?? "";
  const size = new TextEncoder().encode(html).length;
  const over = maxBytes !== undefined && size > maxBytes;
  const dirty = JSON.stringify(draft) !== key;
  const status = kinds.find((k) => k.value === kind)!.status;
  const shown = html || builtin?.[kind] || "";

  return (
    <section aria-label={title} className="flex flex-col gap-2">
      <header className="flex items-end justify-between gap-3">
        <div>
          <h3 className="text-sm font-semibold">{title}</h3>
          <p className="text-xs text-fg-muted">{description}</p>
        </div>
        <Segmented size="sm" aria-label="Page" value={kind} onChange={setKind} items={kinds.map((k) => ({ value: k.value, label: k.label }))} />
      </header>
      <div className="grid grid-cols-2 gap-2">
        <textarea
          aria-label={`${kinds.find((k) => k.value === kind)!.label} page HTML`}
          spellCheck={false}
          value={html}
          placeholder={`Empty: the default page (shown on the right). Placeholders: {{service}}, {{retry_after}}, {{request_id}}, {{status}}, {{state}} (${kind === "building" ? "Waiting, Building or Deploying" : (stateOf[kind] ?? "Building")}), {{accent}}.`}
          onChange={(e) => setDraft({ ...draft, [kind]: e.target.value })}
          className="h-56 resize-none rounded-[10px] bg-surface-2 p-2.5 font-mono text-2xs leading-4 shadow-[0_0_0_1px_var(--color-line)] outline-none focus-visible:shadow-[0_0_0_2px_var(--color-accent)]"
        />
        {/* sandbox with no tokens: no scripts, no same-origin access; the page is the user's own HTML. */}
        <iframe title="Preview" sandbox="" srcDoc={sample(shown, status, kind === "maintenance" ? 300 : (building?.retryAfter ?? 5), building?.accent ?? "#8f86f7", stateOf[kind] ?? "Building")} className="h-56 w-full rounded-[10px] bg-white shadow-[0_0_0_1px_var(--color-line)]" />
      </div>
      <div className="flex items-center gap-2">
        <Button size="xs" variant="ghost" icon={FileCode2} disabled={!builtin?.[kind]} onClick={() => setDraft({ ...draft, [kind]: builtin?.[kind] ?? "" })}>
          Start from Kild's page
        </Button>
        <span className={cn("text-2xs tabular-nums", over ? "text-danger" : "text-fg-subtle")}>
          {maxBytes !== undefined ? `${size.toLocaleString()} / ${maxBytes.toLocaleString()} bytes` : ""}
        </span>
        <span className="flex-1" />
        <Button size="sm" variant="ghost" disabled={!dirty} onClick={() => setDraft(pages)}>
          Discard
        </Button>
        <Button size="sm" variant="primary" disabled={!dirty || over} onClick={() => onSave(draft)}>
          Save
        </Button>
      </div>
    </section>
  );
}
