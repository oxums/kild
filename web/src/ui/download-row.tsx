// One downloadable tool as a row (scanner binaries, their database, GeoIP
// files): its state, a progress bar while it downloads, one primary action,
// a More menu and the same actions in the row's context menu.
// - States: missing, downloading (bytes and phase), installed (version, size,
//   date), update (a newer pinned version), failed (what, why, fix).
// - No layout shift: the status line is one fixed-height slot whose content
//   crossfades (SwapLabel's grid trick); the error details open only when the
//   person asks (an input-driven change, not a shift).
// - Spinners from CLAUDE.md: classic while downloading (building), fill on
//   the buttons only after ui.feedback.spinner_delay (Button does it).
// - Remove asks first (dangerous: it deletes files another feature uses).
import { AnimatePresence, motion } from "motion/react";
import { ChevronRight, Copy, Download, Ellipsis, RefreshCw, RotateCw, Trash2, type LucideIcon } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { ago, bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { Button, IconButton } from "./button";
import { confirm } from "./confirm";
import { useContextMenu } from "./context-menu";
import { DropdownMenu } from "./dropdown";
import type { MenuEntry } from "./menu-types";
import { SpinnerClassic } from "./spinners";
import { Tip } from "./tooltip";

export type DownloadState =
  | { kind: "missing" }
  | { kind: "downloading"; done: number; total?: number; phase?: string }
  | { kind: "installed"; version: string; size?: number; date?: string }
  | { kind: "update"; version: string; latest: string; size?: number; date?: string }
  | { kind: "failed"; what: string; why?: string; fix?: string };

export interface DownloadRowProps {
  name: string;
  description?: string;
  icon?: LucideIcon;
  state: DownloadState;
  /** Where it is (or will be) on the server: Copy path. */
  path?: string;
  /** What the download costs, shown before it is fetched ("62.4mb"). */
  downloadSize?: number;
  onDownload: () => Promise<unknown>;
  onRemove?: () => Promise<unknown>;
  onCheck?: () => Promise<unknown>;
  /** Text of the Remove confirmation (what stops working without it). */
  removeWarning?: ReactNode;
  /** Extra rows for the menus, after the standard ones. */
  extraEntries?: MenuEntry[];
  className?: string;
}

const dot: Record<DownloadState["kind"], string> = {
  missing: "bg-fg-faint",
  downloading: "bg-building",
  installed: "bg-live",
  update: "bg-paused",
  failed: "bg-crashed",
};

export function DownloadRow(p: DownloadRowProps) {
  const { state: s } = p;
  const [open, setOpen] = useState(false);
  const detailsId = useId();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const busy = s.kind === "downloading";

  const remove = async () => {
    const ok = await confirm({
      title: `Remove ${p.name}?`,
      body: p.removeWarning ?? `${p.name} is deleted from the server. Download it again any time.`,
      confirmLabel: "Remove",
      danger: true,
    });
    if (ok) await p.onRemove?.();
  };
  const primaryLabel = { missing: "Download", downloading: "Downloading", installed: "Remove", update: "Update", failed: "Retry" }[s.kind];

  const entries = (): MenuEntry[] => [
    {
      kind: "item",
      label: s.kind === "update" ? "Update" : s.kind === "failed" ? "Retry download" : "Download",
      icon: s.kind === "failed" ? RotateCw : Download,
      disabled: busy ? "Downloading now" : s.kind === "installed" && "Installed and up to date",
      onSelect: () => void p.onDownload(),
    },
    ...(p.onCheck
      ? [{ kind: "item", label: "Check for updates", icon: RefreshCw, disabled: busy && "Downloading now", onSelect: () => void p.onCheck!() } as const]
      : []),
    ...(p.path ? [{ kind: "item", label: "Copy path", icon: Copy, onSelect: () => void copy(p.path!, "path") } as const] : []),
    ...(p.extraEntries ?? []),
    ...(p.onRemove
      ? ([
          { kind: "separator" },
          {
            kind: "item",
            label: "Remove…",
            icon: Trash2,
            danger: true,
            disabled: busy ? "Downloading now" : (s.kind === "missing" || s.kind === "failed") && "Not downloaded",
            onSelect: () => void remove(),
          },
        ] as const)
      : []),
  ];
  const menu = useContextMenu(entries);

  const pct = s.kind === "downloading" && s.total ? Math.min(1, s.done / s.total) : undefined;
  const status: ReactNode = (() => {
    switch (s.kind) {
      case "missing":
        return <span>Not downloaded{p.downloadSize ? ` · ${bytes(p.downloadSize, 1)} download` : ""}</span>;
      case "downloading":
        return (
          <span className="tabular-nums">
            {s.phase && s.phase !== "download" ? phaseLabel(s.phase) : "Downloading"}
            {s.done > 0 && ` · ${bytes(s.done, 1)}${s.total ? ` of ${bytes(s.total, 1)}` : ""}`}
            {pct !== undefined && ` · ${Math.round(pct * 100)}%`}
          </span>
        );
      case "installed":
      case "update":
        return (
          <span className="font-mono">
            {s.version}
            {s.kind === "update" && <span className="font-sans text-paused"> · {s.latest} available</span>}
            {s.size ? ` · ${bytes(s.size, 1)}` : ""}
            {s.date && <span className="font-sans"> · {ago(s.date)}</span>}
          </span>
        );
      case "failed":
        return <span className="text-crashed">{s.what}</span>;
    }
  })();

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- every entry is also in the More menu
    <div
      onContextMenu={menu}
      className={cn(
        "flex flex-col rounded-lg bg-surface px-3.5 py-3 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-150 hover:shadow-[0_0_0_1px_var(--color-line-strong)]",
        p.className,
      )}
    >
      <div className="flex items-center gap-3">
        <span className="relative grid size-8 shrink-0 place-items-center rounded-md bg-tint/[0.05] text-fg-muted">
          {busy ? <SpinnerClassic size={15} /> : p.icon ? <p.icon size={15} strokeWidth={1.9} aria-hidden /> : <Download size={15} aria-hidden />}
          <span className={cn("absolute -right-0.5 -bottom-0.5 size-2 rounded-full ring-2 ring-surface transition-colors", dot[s.kind])} aria-hidden />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <span className="truncate text-[13.5px] font-medium">{p.name}</span>
            {p.description && <span className="hidden truncate text-[12px] text-fg-subtle sm:inline">{p.description}</span>}
          </div>
          {/* One fixed-height slot: the line under the name never changes height. */}
          <div className="relative h-[18px] overflow-hidden text-[12px] text-fg-subtle" aria-live="polite">
            <AnimatePresence initial={false} mode="popLayout">
              <motion.div
                key={s.kind}
                className="absolute inset-0 flex items-center gap-1 truncate"
                initial={{ opacity: 0, y: reduce ? 0 : 6, filter: "blur(2px)" }}
                animate={{ opacity: 1, y: 0, filter: "blur(0px)" }}
                exit={{ opacity: 0, y: reduce ? 0 : -6, filter: "blur(2px)", transition: { duration: 0.12 } }}
                transition={spring}
              >
                {status}
                {s.kind === "failed" && (s.why || s.fix) && (
                  <button
                    type="button"
                    aria-expanded={open}
                    aria-controls={detailsId}
                    onClick={() => setOpen((o) => !o)}
                    className="ml-1 inline-flex shrink-0 cursor-pointer items-center gap-0.5 rounded-xs text-fg-muted hover:text-fg k-ring"
                  >
                    Details
                    <ChevronRight size={12} aria-hidden className={cn("transition-transform duration-150", open && "rotate-90")} />
                  </button>
                )}
              </motion.div>
            </AnimatePresence>
          </div>
        </div>
        <Tip content="Downloading" disabled={!busy}>
          <Button
            size="sm"
            variant={s.kind === "installed" ? "ghost" : s.kind === "missing" ? "primary" : "secondary"}
            icon={s.kind === "installed" ? Trash2 : s.kind === "failed" ? RotateCw : Download}
            disabled={busy}
            onClick={s.kind === "installed" ? remove : p.onDownload}
            className="min-w-[104px]"
          >
            {primaryLabel}
          </Button>
        </Tip>
        <DropdownMenu align="end" trigger={<IconButton label={`More actions for ${p.name}`} icon={Ellipsis} size="icon-sm" />} entries={entries()} />
      </div>
      {/* The bar's track is always there (transparent when idle), so starting a download moves nothing. */}
      <div
        className="relative mt-2.5 h-[3px] overflow-hidden rounded-full text-building transition-colors duration-200"
        style={{ background: busy ? "var(--color-line)" : "transparent" }}
      >
        {busy && pct === undefined ? (
          <span aria-hidden className="k-indeterminate" />
        ) : (
          <div
            className="h-full origin-left rounded-full bg-building transition-transform duration-200 ease-linear"
            style={{ transform: `scaleX(${busy ? (pct ?? 0) : 0})` }}
          />
        )}
      </div>
      <AnimatePresence initial={false}>
        {s.kind === "failed" && open && (
          <motion.div
            id={detailsId}
            key="details"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="mt-1 space-y-1.5 rounded-md bg-crashed/8 px-2.5 py-2 text-[12.5px] leading-relaxed text-fg select-text">
              {s.why && <p>{s.why}</p>}
              {s.fix && (
                <p className="flex items-start gap-1.5">
                  <span className="text-fg-muted">Fix:</span>
                  <code className="min-w-0 flex-1 font-mono text-[12px] break-words">{s.fix}</code>
                  <IconButton label="Copy the fix" icon={Copy} size="icon-sm" onClick={() => copy(s.fix!, "fix")} />
                </p>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function phaseLabel(phase: string): string {
  return (
    { waiting: "Waiting for another download", retry: "Retrying", verify: "Verifying checksum", extract: "Unpacking", import: "Importing", check: "Checking" }[
      phase
    ] ?? "Downloading"
  );
}

/** "Download all": every row that is missing, failed or has an update. */
export function downloadable(states: DownloadState[]): number {
  return states.filter((s) => s.kind === "missing" || s.kind === "failed" || s.kind === "update").length;
}

