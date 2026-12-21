// Pieces the hub and the Save as template wizard share: a read-only YAML view
// with line numbers, highlighted search hits, a copy button whose icon morphs
// into a check, and the View source dialog (Copy, Download).
import { useQuery } from "@tanstack/react-query";
import { Check, Copy, Download } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { highlightRuns } from "@/panel/vars/fuzzy";
import { getSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { fetchSource, hk, sourceOf } from "./ops";
import type { HubEntry } from "./types";

/** Text with its matched characters marked. */
export function Highlight({ text, hits }: { text: string; hits: number[] }) {
  if (!hits.length) return <>{text}</>;
  return (
    <>
      {highlightRuns(text, hits).map((r, k) =>
        r.hit ? (
          <mark key={k} className="rounded-[2px] bg-accent/20 text-fg">
            {r.text}
          </mark>
        ) : (
          <span key={k}>{r.text}</span>
        ),
      )}
    </>
  );
}

/** Read-only YAML with a line-number gutter. `dim` while a newer copy loads (it stays readable, nothing moves). */
export function YamlView({ text, dim, className, label }: { text: string; dim?: boolean; className?: string; label: string }) {
  const lines = text.replace(/\n$/, "").split("\n");
  const width = `${String(lines.length).length + 1}ch`;
  return (
    <section
      aria-label={label}
      aria-busy={dim || undefined}
      // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- the region scrolls; the keyboard must reach it
      tabIndex={0}
      className={cn("k-ring overflow-auto overscroll-contain rounded-md bg-canvas/60 py-2 font-mono text-xs leading-5 shadow-[0_0_0_1px_var(--color-line)] transition-opacity duration-150 ease-out", dim && "opacity-60", className)}
    >
      <table className="border-collapse">
        <tbody>
          {lines.map((l, i) => (
            <tr key={i}>
              <td aria-hidden className="pr-3 pl-3 text-right align-top text-fg-subtle/60 tabular select-none" style={{ minWidth: width }}>
                {i + 1}
              </td>
              <td className="pr-4 whitespace-pre text-fg">{l || " "}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

/** "Copy" whose icon morphs into a check for ui.feedback.copied_duration. `text` may be a promise (the action waits for it). */
export function CopyAction({ text, what, size = "sm" }: { text: string | (() => Promise<string>); what: string; size?: "xs" | "sm" | "md" }) {
  const [ok, setOk] = useState(0);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => {
    if (!ok) return;
    const t = setTimeout(() => setOk(0), getSetting("ui.feedback.copied_duration"));
    return () => clearTimeout(t);
  }, [ok]);
  const hide = { opacity: 0, scale: reduce ? 1 : 0.5, filter: reduce ? "none" : "blur(2px)" };
  return (
    <Button size={size} variant="secondary" onClick={async () => (await copyText(text, what)) && setOk((n) => n + 1)} aria-live="polite">
      <span className="grid size-3.5 place-items-center">
        <AnimatePresence initial={false} mode="popLayout">
          <motion.span key={ok ? "ok" : "idle"} initial={hide} animate={{ opacity: 1, scale: 1, filter: "blur(0px)" }} exit={hide} transition={spring} className={cn("grid place-items-center", ok > 0 && "text-live")}>
            {ok ? <Check size={14} strokeWidth={2.6} aria-hidden /> : <Copy size={14} strokeWidth={1.9} aria-hidden />}
          </motion.span>
        </AnimatePresence>
      </span>
      {/* Both labels share one cell, so the button keeps its width. */}
      <span className="grid">
        <span className={cn("col-start-1 row-start-1", ok > 0 && "invisible")}>Copy</span>
        <span className={cn("col-start-1 row-start-1", !ok && "invisible")}>Copied</span>
      </span>
    </Button>
  );
}

/** Saves text as a file. */
export function download(name: string, text: string) {
  const url = URL.createObjectURL(new Blob([text], { type: "application/yaml" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = name;
  a.click();
  setTimeout(() => URL.revokeObjectURL(url));
}

/** View source: the template file, read-only, with Copy and Download. */
export function SourceDialog({ entry, open, onClose }: { entry: HubEntry | null; open: boolean; onClose(): void }) {
  const q = useQuery({ queryKey: entry ? hk.source(entry) : ["templates", "source", "-"], queryFn: () => sourceOf(entry!), enabled: !!entry && open, staleTime: 60_000, retry: false });
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && onClose()}
      size="lg"
      title={entry ? `${entry.title} source` : "Source"}
      description={entry?.private ? `Saved in ${entry.workspaceName ?? "your workspace"}. Edit it in a file and save it again to change it.` : "The bundled template file: Compose with x-kild for the form, the icon and the inputs."}
      footer={
        entry && (
          <>
            <Button size="sm" variant="ghost" icon={Download} onClick={() => fetchSource(entry).then((t) => download(`${entry.id}.yaml`, t), (err: unknown) => toast({ title: `Couldn't download ${entry.title}`, description: errorText(err), tone: "danger" }))}>
              Download
            </Button>
            <CopyAction text={() => fetchSource(entry)} what="the template file" />
          </>
        )
      }
    >
      {q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : q.data ? (
        <YamlView text={q.data} label={`${entry?.title ?? "Template"} file`} className="max-h-[60vh]" />
      ) : (
        <div className="flex flex-col gap-1.5 py-2">
          {Array.from({ length: 12 }, (_, i) => (
            <Skeleton key={i} className="h-3.5 rounded-xs" />
          ))}
        </div>
      )}
    </Dialog>
  );
}
