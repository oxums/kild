// A language's toolchain as a row (D363): its logo, name and version, what it
// costs or takes, and one button that never changes size: Get, then a ring with
// a stop square in the same place, then Ready, or Retry with the reason below.
// The button is the one Kild's Get buttons have, after the App
// Store's and Xcode's list of components. Get is for everyone; stopping and
// removing one is for admins, because others may be waiting for it.
// The ring is a progressbar without a value while nothing can be known (WAI-ARIA,
// https://developer.mozilla.org/docs/Web/Accessibility/ARIA/Reference/Roles/progressbar_role),
// beside the button and not in it, because a button hides what it holds.
import { Check, CircleX, Copy, Download, Ellipsis, PencilLine, RotateCw, Trash2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useState } from "react";
import { NodeIcon } from "@/canvas/NodeIcon";
import { Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { useIsAdmin } from "@/nodes/queries";
import { copy, errorText } from "@/panel/ops";
import { settingNode } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { rovingKeys } from "@/ui/roving";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { toolchainAction, useToolchains } from "./compile";
import { toolchainLook, wasmLanguages, type Toolchain } from "./compile-logic";

/** How far something is, or with no progress a broken ring that turns. */
export function Ring({ size, progress }: { size: number; progress?: number }) {
  const reduce = useReduce();
  const spring = useSpring("snappy");
  const circle = { cx: size / 2, cy: size / 2, r: size / 2 - 1, strokeWidth: 2 };
  return (
    <svg aria-hidden width={size} height={size} viewBox={`0 0 ${size} ${size}`} fill="none" stroke="currentColor" strokeLinecap="round" className={cn("shrink-0", progress !== undefined ? "-rotate-90" : reduce ? "animate-pulse" : "animate-spin")}>
      <circle {...circle} opacity={0.2} />
      {progress === undefined ? <circle {...circle} pathLength={100} strokeDasharray="30 100" /> : <motion.circle {...circle} initial={{ pathLength: 0 }} animate={{ pathLength: Math.max(0.02, progress) }} transition={spring} />}
    </svg>
  );
}

const ADMINS = "Only admins can: others may be waiting for it";

function ToolchainButton({ tool, admin }: { tool: Toolchain; admin: boolean }) {
  const look = toolchainLook(tool);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const getting = tool.state === "getting";
  const off = { opacity: 0, scale: reduce ? 1 : 0.8, filter: reduce ? "none" : "blur(2px)" };
  const face = getting ? "ring" : (look.action ?? "ready");
  const act = getting ? (admin ? () => void toolchainAction(tool, "toolchainCancel") : undefined) : look.action ? () => void toolchainAction(tool, "toolchainGet") : undefined;
  const label = getting ? `Stop getting ${tool.label}` : `${look.action} ${tool.label}`;
  const tip = getting ? (admin ? "Stop the download" : ADMINS) : look.action === "Retry" ? "Try again" : `Downloads it to the server once, for everyone${tool.sizeBytes ? `: about ${bytes(tool.sizeBytes, 1)}` : ""}`;
  const content = (
    <AnimatePresence initial={false}>
      <motion.span
        key={face}
        aria-hidden
        initial={off}
        animate={{ opacity: 1, scale: 1, filter: reduce ? "none" : "blur(0px)" }}
        exit={{ ...off, transition: { duration: 0.12 } }}
        transition={spring}
        className={cn("absolute inset-0 flex items-center justify-center gap-1", getting && "text-fg-muted", face === "ready" && "text-live")}
      >
        {getting ? (
          <span className="relative grid size-7 place-items-center">
            <Ring size={24} progress={look.progress} />
            {admin && <span className="absolute size-2 rounded-[2px] bg-current" />}
          </span>
        ) : face === "ready" ? (
          <>
            <Check size={13} strokeWidth={2.4} />
            Ready
          </>
        ) : (
          look.action
        )}
      </motion.span>
    </AnimatePresence>
  );
  const box = "relative isolate block h-7 w-[76px] shrink-0 rounded-full text-[13px] font-medium select-none";
  return (
    <span className="relative shrink-0">
      {act ? (
        <Tip content={tip}>
          <button
            type="button"
            aria-label={label}
            onClick={act}
            className={cn(
              box,
              "k-ring transition-[scale,background-color] duration-[calc(160ms*var(--k-dur,1))] ease-out outline-none active:scale-[0.95]",
              getting ? "bg-transparent" : look.action === "Retry" ? "bg-danger/12 text-danger hover:bg-danger/20" : "bg-tint/[0.09] text-fg hover:bg-tint/[0.14]",
            )}
          >
            {content}
          </button>
        </Tip>
      ) : (
        <Tip content={getting ? tip : undefined}>
          <span className={box}>{content}</span>
        </Tip>
      )}
      {getting && (
        <span
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the ring is drawn in the button; <progress> can't be
          role="progressbar"
          aria-label={`Getting ${tool.label}`}
          aria-valuemin={0}
          aria-valuemax={100}
          aria-valuenow={look.progress === undefined ? undefined : Math.round(look.progress * 100)}
          aria-valuetext={look.spoken}
          className="sr-only"
        />
      )}
      <output className="sr-only">{tool.state === "ready" ? `${tool.label} is ready` : tool.state === "failed" ? `${tool.label} didn't arrive. ${tool.error ?? ""}` : ""}</output>
    </span>
  );
}

function removeToolchain(tool: Toolchain) {
  void confirm({
    title: `Remove ${tool.label}?`,
    body: `Its toolchain (${bytes(tool.sizeBytes, 1)}) is deleted from the server. Functions that run keep running. The next compile or deploy of one in ${tool.label} downloads it again, which needs internet.`,
    confirmLabel: "Remove",
    danger: true,
  }).then((ok) => (ok ? toolchainAction(tool, "toolchainRemove") : undefined));
}

function entries(tool: Toolchain, admin: boolean, pick?: () => void): MenuEntry[] {
  const getting = tool.state === "getting";
  return [
    ...(pick ? [{ kind: "item" as const, label: `Write it in ${tool.label}`, icon: PencilLine, onSelect: pick }, { kind: "separator" as const }] : []),
    { kind: "item", label: tool.state === "failed" ? "Try again" : "Get", icon: tool.state === "failed" ? RotateCw : Download, disabled: getting ? "It is on its way" : tool.state === "ready" && "It is here already", onSelect: () => void toolchainAction(tool, "toolchainGet") },
    { kind: "item", label: "Stop the download", icon: CircleX, disabled: !getting ? "Nothing is downloading" : !admin && ADMINS, onSelect: () => void toolchainAction(tool, "toolchainCancel") },
    ...(tool.error ? [{ kind: "item" as const, label: "Copy the reason", icon: Copy, onSelect: () => void copy(tool.error!, "reason") }] : []),
    { kind: "separator" },
    { kind: "item", label: "Remove…", icon: Trash2, danger: true, disabled: tool.state !== "ready" ? "It is not here" : !admin && ADMINS, onSelect: () => removeToolchain(tool) },
  ];
}

/** One toolchain. pick: the row also chooses the language. compact: the one line of the Code tab. */
export function ToolchainRow({ language, tool, admin, pick, compact }: { language: string; tool: Toolchain | undefined; admin: boolean; pick?: { on: boolean; first: boolean; mark: string; onPick(): void }; compact?: boolean }) {
  const label = tool?.label ?? wasmLanguages[language] ?? language;
  const menu = useContextMenu(() => (tool ? entries(tool, admin, pick?.onPick) : []));
  const spring = useSpring("snappy");
  const status = tool && `${toolchainLook(tool).status}${compact && tool.state === "missing" ? ". Compiling gets it too" : ""}`;
  const body = (
    <>
      <NodeIcon icon={{ kind: "svgl", value: language }} name={label} size={compact ? 16 : 22} />
      <span className="min-w-0 flex-1">
        <span className="flex min-w-0 items-baseline gap-1.5">
          <span className="max-w-full shrink-0 truncate text-[13px] font-medium text-fg">{label}</span>
          <span title={tool?.runtime} className="min-w-0 truncate font-mono text-2xs text-fg-subtle">
            {tool?.runtime}
          </span>
        </span>
        <span title={status} className={cn("block h-4 truncate text-2xs tabular", tool?.state === "failed" ? "text-danger" : "text-fg-subtle")}>
          {status}
        </span>
      </span>
    </>
  );
  return (
    <div onContextMenu={menu}>
      <div className={cn("relative isolate flex items-center gap-1 pr-1.5", compact ? "h-11 pl-3" : "h-12")}>
        {pick ? (
          <button
            type="button"
            // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- the APG radio-group pattern on buttons, like Segmented
            role="radio"
            aria-checked={pick.on}
            tabIndex={pick.on || pick.first ? 0 : -1}
            onClick={pick.onPick}
            className="k-ring flex h-full min-w-0 flex-1 items-center gap-3 rounded-md px-2.5 text-left outline-none"
          >
            {body}
          </button>
        ) : (
          <div className="flex min-w-0 flex-1 items-center gap-3">{body}</div>
        )}
        {pick?.on && <motion.span layoutId={pick.mark} transition={spring} className="absolute inset-0 -z-10 rounded-md bg-surface-3" />}
        {tool ? <ToolchainButton tool={tool} admin={admin} /> : <span className="h-7 w-[76px] shrink-0" />}
        {tool && <DropdownMenu align="end" trigger={<IconButton label={`More actions for ${label}`} icon={Ellipsis} size="icon-sm" />} entries={entries(tool, admin, pick?.onPick)} />}
      </div>
      <Reveal show={tool?.state === "failed" && !!tool.error}>
        <p className={cn("px-3 pb-2.5 text-xs text-pretty break-words text-fg-muted select-text", !compact && "pl-[42px]")}>{settingNode(tool?.error)}</p>
      </Reveal>
    </div>
  );
}

/** The languages a runner compiles: a click picks one, Get fetches its toolchain ahead of the first compile. */
export function LanguageRows({ languages, value, onChange }: { languages: readonly string[]; value: string; onChange(v: string): void }) {
  const { data, isPending, error, refetch } = useToolchains();
  const admin = useIsAdmin() === true;
  const mark = `language-${useId()}`;
  return (
    <div className="flex flex-col gap-1.5">
      <div
        role="radiogroup"
        aria-label="Language"
        tabIndex={-1}
        onKeyDown={(e) => (e.target as HTMLElement).role === "radio" && rovingKeys(e, languages.map((l) => ({ value: l })), value, onChange)}
        className="relative rounded-lg bg-surface p-0.5 shadow-[0_0_0_1px_var(--color-line)]"
      >
        {languages.map((l, i) => (
          <ToolchainRow key={l} language={l} tool={data?.find((t) => t.language === l)} admin={admin} pick={{ on: l === value, first: i === 0 && !languages.includes(value), mark, onPick: () => l !== value && onChange(l) }} />
        ))}
        {isPending && (
          <div aria-hidden className="pointer-events-none absolute inset-y-0.5 right-10 flex flex-col">
            {languages.map((l) => (
              <span key={l} className="flex h-12 items-center">
                <Skeleton className="h-7 w-[72px] rounded-full" />
              </span>
            ))}
          </div>
        )}
      </div>
      {error && (
        <p role="alert" className="flex items-center gap-2 text-2xs text-pretty text-fg-subtle">
          <span className="min-w-0 flex-1">Couldn't look up which toolchains are here: {errorText(error)}. You can still pick a language, and the first compile gets what it needs.</span>
          <Button size="xs" onClick={() => refetch()}>
            Try again
          </Button>
        </p>
      )}
    </div>
  );
}

/** In the Code tab: only the function's own language, and only while it is not here. */
export function ToolchainNotice({ language }: { language: string }) {
  const tool = useToolchains().data?.find((t) => t.language === language);
  const admin = useIsAdmin() === true;
  // The row closes with what it last said, not with nothing in it.
  const [last, setLast] = useState(tool);
  if (tool && tool !== last) setLast(tool);
  return (
    <Reveal show={!!tool && tool.state !== "ready"}>
      <div className="border-t border-line">
        <ToolchainRow language={language} tool={tool ?? last} admin={admin} compact />
      </div>
    </Reveal>
  );
}
