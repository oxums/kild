// Attachment chips (D131): the files waiting in the composer, and the files
// a sent message carried. A chip is a compact pill (thumbnail or type icon,
// name, size or state, remove): the pattern of chat SDKs and design systems
// (Stream's composer attachment previews, MUI X Chat, Siemens iX chat
// attachments). While uploading it shows a ring that fills with the
// progress and its ✕ cancels the upload; a file that can't go shows why
// next to it, in words and not by colour alone (NN/g, error message
// guidelines). Right-click carries Open, Copy name and Remove.
import { AlertCircle, Copy, ExternalLink, FileText, Image as ImageIcon, Settings2, Trash2, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import type { ReactNode } from "react";
import { router } from "@/app/router";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/sandboxes/actions";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { attachmentUrl, blockedReason, formatSize, type Attachment, type Draft } from "./attachments";
import { removeDraft } from "./store";

const open = (id: string) => window.open(attachmentUrl(id), "_blank", "noopener");

function KindIcon({ kind, className }: { kind: Draft["kind"]; className?: string }) {
  const Icon = kind === "image" ? ImageIcon : FileText;
  return <Icon size={15} className={cn(kind === "pdf" ? "text-crashed" : "text-fg-muted", className)} aria-hidden />;
}

/** A ring that fills with the upload's progress. */
function Ring({ value }: { value: number }) {
  const r = 9;
  const c = 2 * Math.PI * r;
  return (
    <svg viewBox="0 0 24 24" className="size-5 -rotate-90" aria-hidden>
      <circle cx="12" cy="12" r={r} fill="none" strokeWidth="2.5" className="stroke-fg/15" />
      <circle
        cx="12"
        cy="12"
        r={r}
        fill="none"
        strokeWidth="2.5"
        strokeLinecap="round"
        strokeDasharray={c}
        strokeDashoffset={c * (1 - Math.max(0.04, value))}
        className="stroke-accent transition-[stroke-dashoffset] duration-200 ease-out"
      />
    </svg>
  );
}

function Thumb({ kind, src, children }: { kind: Draft["kind"]; src?: string; children?: ReactNode }) {
  return (
    <span className="relative grid size-7 shrink-0 place-items-center overflow-hidden rounded-[7px] bg-surface-2 shadow-[inset_0_0_0_1px_var(--color-line)]">
      {kind === "image" && src ? <img src={src} alt="" draggable={false} className="size-full object-cover" /> : <KindIcon kind={kind} />}
      {children}
    </span>
  );
}

function DraftChip({ d, blocked }: { d: Draft; blocked: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const problem = d.status === "error" ? d.error ?? "The upload failed." : blocked;
  const entries = (): MenuEntry[] => [
    { kind: "item", label: "Open", icon: ExternalLink, disabled: d.att ? false : "Not uploaded yet", onSelect: () => d.att && open(d.att.id) },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => copy(d.name, "File name") },
    { kind: "separator" },
    { kind: "item", label: d.status === "uploading" ? "Cancel upload" : "Remove", icon: Trash2, danger: true, onSelect: () => removeDraft(d.key) },
  ];
  const menu = useContextMenu(entries);
  const long = d.att?.kind === "text" && !d.att.inline; // the model reads it with read_attachment
  const sub =
    d.status === "uploading" ? `${Math.round(d.progress * 100)}%` : d.status === "error" ? "Couldn't attach" : blocked ? "Can't send" : `${formatSize(d.size)}${long ? " · read in parts" : ""}`;
  const chip = (
    <motion.div
      layout
      initial={{ opacity: 0, scale: reduce ? 1 : 0.92 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.92, transition: { duration: 0.12 } }}
      transition={spring}
      onContextMenu={menu}
      className={cn(
        "group/chip flex h-10 shrink-0 items-center gap-2 rounded-[10px] py-1.5 pr-1 pl-1.5 shadow-[inset_0_0_0_1px_var(--color-line)]",
        problem ? (d.status === "error" ? "bg-crashed/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_35%,transparent)]" : "bg-warning/[0.08] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-warning)_35%,transparent)]") : "bg-surface-3",
      )}
    >
      <button
        type="button"
        disabled={!d.att}
        onClick={() => d.att && open(d.att.id)}
        aria-label={d.att ? `Open ${d.name}` : d.name}
        className="flex min-w-0 items-center gap-2 rounded-[7px] text-left outline-none focus-visible:ring-2 focus-visible:ring-accent/50 disabled:cursor-default"
      >
        <Thumb kind={d.kind} src={d.preview}>
          {d.status === "uploading" && (
            <span className="absolute inset-0 grid place-items-center bg-surface/70 backdrop-blur-[1px]">
              <Ring value={d.progress} />
            </span>
          )}
          {problem && (
            <span className="absolute inset-0 grid place-items-center bg-surface/70">
              <AlertCircle size={14} className={d.status === "error" ? "text-crashed" : "text-warning"} aria-hidden />
            </span>
          )}
        </Thumb>
        <span className="flex min-w-0 flex-col leading-[15px]">
          <span className="max-w-36 truncate text-[12px] font-medium text-fg">{d.name}</span>
          <span className={cn("text-[11px] tabular-nums", d.status === "error" ? "text-crashed" : blocked ? "text-warning" : "text-fg-subtle")}>{sub}</span>
        </span>
      </button>
      <button
        type="button"
        onClick={() => removeDraft(d.key)}
        aria-label={d.status === "uploading" ? `Cancel upload of ${d.name}` : `Remove ${d.name}`}
        className="grid size-5 shrink-0 place-items-center rounded-full text-fg-subtle transition-[background-color,color,scale] duration-150 ease-out outline-none hover:bg-tint/[0.08] hover:text-fg focus-visible:ring-2 focus-visible:ring-accent/50 active:scale-90"
      >
        <X size={12} aria-hidden />
      </button>
    </motion.div>
  );
  const tip = problem || (long ? "Too long to include whole: the assistant searches and reads it in parts (assistant.attachments.inline_max_chars)." : "");
  return tip ? <Tip content={tip}>{chip}</Tip> : chip;
}

/** The composer's chips, with the first problem spelled out under them. */
export function DraftChips({ drafts, inputs, model }: { drafts: Draft[]; inputs?: readonly string[] | null; model?: string }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const blocked = (d: Draft) => (d.status === "ready" || d.status === "uploading" ? blockedReason(d.att?.kind ?? d.kind, inputs, model) : "");
  const first = drafts.find((d) => d.status === "error") ?? drafts.find((d) => blocked(d));
  const problem = first ? (first.status === "error" ? first.error : blocked(first)) : "";
  return (
    <AnimatePresence initial={false}>
      {drafts.length > 0 && (
        // Height is the one property here with no transform equivalent: the row opens like an accordion, so the textarea slides down instead of jumping.
        <motion.div key="chips" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={reduce ? { duration: 0.12 } : spring} className="overflow-hidden">
          <div className="flex gap-1.5 overflow-x-auto overscroll-x-contain px-2 pt-2 [scrollbar-width:none]">
            <AnimatePresence initial={false}>
              {drafts.map((d) => (
                <DraftChip key={d.key} d={d} blocked={blocked(d)} />
              ))}
            </AnimatePresence>
          </div>
          <AnimatePresence initial={false}>
            {problem && (
              <motion.div
                key="problem"
                role="alert"
                initial={{ opacity: 0, height: 0 }}
                animate={{ opacity: 1, height: "auto" }}
                exit={{ opacity: 0, height: 0 }}
                transition={reduce ? { duration: 0.12 } : spring}
                className="overflow-hidden"
              >
                <div className="flex items-start gap-2 px-3 pt-1.5 text-[11.5px] leading-[1.45] text-fg-muted">
                  <span className="min-w-0 flex-1">
                    <span className="font-medium text-fg">{first?.name}: </span>
                    {problem}
                  </span>
                  {first?.status !== "error" && (
                    <Button size="xs" variant="ghost" icon={Settings2} className="-my-0.5 shrink-0" onClick={() => void router.navigate({ to: "/settings", search: { section: "AI" } })}>
                      Models
                    </Button>
                  )}
                </div>
              </motion.div>
            )}
          </AnimatePresence>
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** The files a sent message carried: image thumbnails and file pills, fixed sizes so nothing moves as they load. */
export function SentFiles({ files }: { files: Attachment[] }) {
  const fileMenu = (a: Attachment): MenuEntry[] => [
    { kind: "item", label: "Open", icon: ExternalLink, onSelect: () => open(a.id) },
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => copy(a.name, "File name") },
  ];
  return (
    <div className="flex max-w-[85%] flex-wrap justify-end gap-1.5">
      {files.map((a) => (
        <FileLink key={a.id} a={a} menu={fileMenu(a)} />
      ))}
    </div>
  );
}

function FileLink({ a, menu }: { a: Attachment; menu: MenuEntry[] }) {
  const onMenu = useContextMenu(() => menu);
  const label = `${a.name}, ${formatSize(a.size)}${a.kind === "text" && a.lines ? `, ${a.lines} lines` : ""}`;
  if (a.kind === "image") {
    return (
      <Tip content={label}>
        <button
          type="button"
          onClick={() => open(a.id)}
          onContextMenu={onMenu}
          aria-label={`Open ${a.name}`}
          className="size-16 overflow-hidden rounded-[10px] bg-surface-3 shadow-[inset_0_0_0_1px_var(--color-line)] transition-[scale] duration-150 ease-out outline-none focus-visible:ring-2 focus-visible:ring-accent/50 active:scale-[0.97]"
        >
          <img src={attachmentUrl(a.id)} alt={a.name} loading="lazy" draggable={false} className="size-full object-cover" />
        </button>
      </Tip>
    );
  }
  return (
    <button
      type="button"
      onClick={() => open(a.id)}
      onContextMenu={onMenu}
      title={label}
      className="flex h-9 max-w-56 items-center gap-2 rounded-[10px] bg-surface-3 py-1 pr-2.5 pl-1 shadow-[inset_0_0_0_1px_var(--color-line)] transition-[scale] duration-150 ease-out outline-none focus-visible:ring-2 focus-visible:ring-accent/50 active:scale-[0.97]"
    >
      <Thumb kind={a.kind} />
      <span className="flex min-w-0 flex-col text-left leading-[14px]">
        <span className="truncate text-[12px] font-medium text-fg">{a.name}</span>
        <span className="text-[11px] text-fg-subtle tabular-nums">{a.kind === "text" && a.lines ? `${a.lines} lines · ${formatSize(a.size)}` : formatSize(a.size)}</span>
      </span>
    </button>
  );
}
