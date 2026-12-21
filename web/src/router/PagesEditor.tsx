// Custom error, building and maintenance pages: one HTML page per situation, a live
// preview (a sandboxed iframe, scripts off) with sample placeholder values,
// "Start from Kild's page", and a size meter against router.pages.max_bytes.
// Used for a service's own pages (staged as config.errorPages) and for a
// project's defaults (saved directly, audited).
import { FileCode2, Upload } from "lucide-react";
import { useRef, useState } from "react";
import { toast } from "@/ui/toast";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { Button } from "@/ui/button";
import { Segmented } from "@/ui/segmented";
import type { Pages } from "./api";

type Kind = keyof Pages;
const kinds: { value: Kind; label: string; status: string }[] = [
  { value: "upstreamError", label: "App error", status: "502" },
  { value: "building", label: "Building", status: "503" },
  { value: "deploying", label: "Starting", status: "503" },
  { value: "failed", label: "Deploy failed", status: "503" },
  { value: "crashed", label: "Crashed", status: "503" },
  { value: "paused", label: "Paused", status: "503" },
  { value: "waking", label: "Waking up", status: "503" },
  { value: "maintenance", label: "Maintenance", status: "503" },
  { value: "offline", label: "Offline", status: "503" },
];

/** What {{state}} reads on each page (core/router.StateTitle). */
const stateOf: Partial<Record<Kind, string>> = { deploying: "Starting", failed: "Deploy failed", crashed: "Crashed", paused: "Paused" };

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
  const file = useRef<HTMLInputElement>(null);
  // An .html file becomes this page's draft; too big is said with the limit, not cut.
  const upload = async (f: File | undefined) => {
    if (!f) return;
    const text = await f.text();
    const n = new TextEncoder().encode(text).length;
    if (maxBytes !== undefined && n > maxBytes)
      return toast({ tone: "danger", title: `${f.name} is too big`, description: `It is ${bytes(n, 1)}; a page may be at most ${bytes(maxBytes)} (router.pages.max_bytes). Inline less, or link to assets instead.` });
    setDraft({ ...draft, [kind]: text });
  };

  return (
    // A container: side by side only when the panel is wide enough, stacked otherwise.
    <section aria-label={title} className="@container flex flex-col gap-2">
      <header className="flex flex-col gap-2 @2xl:flex-row @2xl:items-end @2xl:justify-between">
        <div className="min-w-0">
          <h3 className="text-sm font-semibold">{title}</h3>
          <p className="text-xs text-fg-muted">{description}</p>
        </div>
        <div className="-mx-1 max-w-full overflow-x-auto px-1 [scrollbar-width:none]">
          <Segmented size="sm" aria-label="Page" value={kind} onChange={setKind} items={kinds.map((k) => ({ value: k.value, label: k.label }))} />
        </div>
      </header>
      <div className="grid grid-cols-1 gap-2 @xl:grid-cols-2">
        <div className="relative">
          <textarea
            aria-label={`${kinds.find((k) => k.value === kind)!.label} page HTML`}
            spellCheck={false}
            value={html}
            placeholder={`Empty: the default page (shown on the right). Placeholders: {{service}}, {{retry_after}}, {{request_id}}, {{status}}, {{state}} (${kind === "building" ? "Waiting, Building or Deploying" : (stateOf[kind] ?? "Building")}), {{accent}}.`}
            onChange={(e) => setDraft({ ...draft, [kind]: e.target.value })}
            className="block h-56 w-full resize-none rounded-[10px] bg-surface-2 p-2.5 pb-7 font-mono text-2xs leading-4 shadow-[0_0_0_1px_var(--color-line)] outline-none focus-visible:shadow-[0_0_0_2px_var(--color-accent)]"
          />
          {/* In the editor's corner, not the button row: the row has no width to spare at the panel's default size. */}
          {maxBytes !== undefined && (
            <span className={cn("pointer-events-none absolute right-2 bottom-1.5 rounded-[6px] bg-surface-2 px-1 text-2xs whitespace-nowrap tabular-nums", over ? "text-danger" : "text-fg-subtle")}>
              {bytes(size, 1)} / {bytes(maxBytes)}
            </span>
          )}
        </div>
        {/* sandbox with no tokens: no scripts, no same-origin access; the page is the user's own HTML. */}
        {/* Drawn at twice the size and scaled down: a thumbnail of the real page, not a page squeezed into a narrow column. */}
        <div className="relative h-56 overflow-hidden rounded-[10px] bg-white shadow-[0_0_0_1px_var(--color-line)]">
          <iframe
            title="Preview"
            sandbox=""
            srcDoc={sample(shown, status, kind === "maintenance" ? 300 : (building?.retryAfter ?? 5), building?.accent ?? "#8f86f7", stateOf[kind] ?? "Building")}
            className="pointer-events-none absolute top-0 left-0 h-[200%] w-[200%] origin-top-left scale-50"
          />
        </div>
      </div>
      <div className="flex items-center gap-2">
        <Button size="xs" variant="ghost" icon={FileCode2} disabled={!builtin?.[kind]} onClick={() => setDraft({ ...draft, [kind]: builtin?.[kind] ?? "" })}>
          Start from Kild's page
        </Button>
        <Button size="xs" variant="ghost" icon={Upload} onClick={() => file.current?.click()}>
          Upload
        </Button>
        <input
          ref={file}
          type="file"
          accept=".html,.htm,text/html"
          hidden
          onChange={(e) => {
            void upload(e.target.files?.[0]);
            e.target.value = "";
          }}
        />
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
