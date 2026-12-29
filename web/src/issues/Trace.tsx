// A stack trace to read: the app's own lines strong, each run of library lines
// folded into one row that opens, chained errors in the order they were
// printed with the cause marked, and all of it as it was printed. Every
// character was printed by the app, so it is text and never a link.
//
// The app's own frames first and the rest a click away: Sentry's "Most
// relevant" and "Full stack trace" (https://docs.sentry.io/product/issues/issue-details/).
//
// With an SDK's error the code stands under each line, with the one that failed
// marked. Where a source map gave the original place, the built one is a click
// away, as Sentry's "Minified"; where none did, a note says why and what helps.
import { ChevronRight, FileCode2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Chip } from "@/team/parts";
import { Button } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { exceptionTitle, foldFrames } from "./logic";
import { copy } from "./ops";
import { HELP, Note } from "./parts";
import { canUpload, hasBuilt, mapNotes, openFrames } from "./sdk";
import type { IssueException, IssueFrame, IssueReport, IssueTrace } from "./types";

type View = "read" | "built" | "raw";

/** report: of an error that an SDK sent, where nothing was printed. onMaps: opens the source maps of its deployment. */
export function Trace({ projectId, trace, text, report, onMaps }: { projectId: string; trace: IssueTrace | undefined; text: string; report?: IssueReport; onMaps?: () => void }) {
  const [view, setView] = useState<View>("read");
  const start = openFrames(trace, useSetting("ui.issues.code_open"));
  const built = hasBuilt(trace);
  const raw = view === "raw";
  const plain = report ? "As text" : "As printed";
  const chain = trace?.exceptions ?? [];
  const parsed = chain.some((e) => e.frames.length);
  return (
    <section aria-label="Stack trace" className="flex flex-col gap-2">
      <div className="flex h-7 items-center gap-2">
        <h3 className="flex-1 text-xs font-medium text-fg-muted">{parsed ? "Stack trace" : plain}</h3>
        {parsed && (
          <Segmented<View>
            size="sm"
            aria-label="Show the stack trace"
            value={view}
            onChange={setView}
            items={[
              { value: "read", label: built ? "Your code" : "Your code first" },
              ...(built ? [{ value: "built" as const, label: "Built" }] : []),
              { value: "raw", label: plain },
            ]}
          />
        )}
        <CopyButton text={text} what="the stack trace" />
      </div>
      {mapNotes(trace, !!report?.fromBrowser).map((n) => (
        <Note
          key={n.why}
          action={
            canUpload(n.why) &&
            onMaps && (
              <Button size="xs" variant="ghost" icon={FileCode2} onClick={onMaps}>
                Source maps
              </Button>
            )
          }
        >
          <span className="font-medium text-fg">{n.title}</span> <SettingText text={n.text} scope={`project:${projectId}`} /> <DocsLink href={HELP.noMap}>Why</DocsLink>
        </Note>
      ))}
      {parsed && !raw ? (
        <ol className="flex flex-col gap-2">
          {chain.map((e, i) => (
            // oxlint-disable-next-line react/no-array-index-key -- the printed order is the identity
            <li key={i}>
              <Exception e={e} cause={chain.length > 1 && i === trace!.cause} built={view === "built"} open={(k) => start.has(`${i}:${k}`)} />
            </li>
          ))}
        </ol>
      ) : (
        <Printed text={text} />
      )}
    </section>
  );
}

export const Printed = ({ text, className }: { text: string; className?: string }) => (
  // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1)
  <pre tabIndex={0} className={cn("max-h-96 overflow-y-auto rounded-md bg-surface-2 px-3 py-2 font-mono text-2xs leading-[18px] whitespace-pre-wrap text-fg-muted outline-none select-text wrap-anywhere k-ring", className)}>
    {text}
  </pre>
);

function Exception({ e, cause, built, open }: { e: IssueException; cause: boolean; built: boolean; open(frame: number): boolean }) {
  const own = e.frames.some((f) => f.app);
  return (
    <div className="overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-2 bg-surface-2 px-3 py-2">
        <p className="max-h-28 min-w-0 flex-1 overflow-y-auto text-xs leading-[18px] whitespace-pre-wrap text-fg select-text wrap-anywhere">{exceptionTitle(e) || "Error"}</p>
        {cause && <Chip tone="accent" className="mt-px">Cause</Chip>}
      </div>
      <ol className="py-1 font-mono text-2xs leading-[18px]">
        {foldFrames(e.frames).map((r) => (r.kind === "frame" ? <Frame key={r.at} f={r.frame} built={built} start={open(r.at)} /> : <Libraries key={r.at} label={r.label} frames={r.frames} built={built} start={!own} />))}
        {!e.frames.length && <li className="px-3 text-fg-subtle">It came without a stack trace.</li>}
      </ol>
    </div>
  );
}

const placeAt = (f: IssueFrame) => (f.file ? `${f.file}${f.line ? `:${f.line}` : ""}` : "");
function frameMenu(f: IssueFrame): MenuEntry[] {
  const item = (label: string, text: string | undefined, what: string): MenuEntry[] => (text ? [{ kind: "item", label, onSelect: () => void copy(text, what) }] : []);
  return [...item("Copy place", placeAt(f) || f.text, "the place"), ...item("Copy code", f.code?.join("\n"), "the code"), ...item("Copy built place", f.built, "the built place")];
}

/** start: with its code, when it has any. */
function Frame({ f, built, start = false }: { f: IssueFrame; built: boolean; start?: boolean }) {
  const [open, setOpen] = useState(start);
  const spring = useSpring("snappy");
  const at = (built && f.built) || placeAt(f);
  const code = !!f.code?.length && !built;
  const words: ReactNode =
    f.function || at ? (
      <>
        {f.function && <span className={cn("min-w-0 wrap-anywhere", f.app ? "font-medium text-fg" : "text-fg-subtle")}>{f.function}</span>}
        {at && <span className={cn("min-w-0 wrap-anywhere", f.app ? "text-fg-muted" : "text-fg-subtle")}>{at}</span>}
      </>
    ) : (
      <span className="min-w-0 text-fg-subtle wrap-anywhere">{f.text}</span>
    );
  const row = "flex min-w-0 flex-1 flex-wrap items-baseline gap-x-2 py-0.5 select-text";
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the text can be selected and copied
    <li className={cn(f.app && "bg-accent/[0.07] shadow-[inset_2px_0_0_var(--color-accent)]")} onContextMenu={(e) => openContextMenu(e, () => frameMenu(f))}>
      {code ? (
        <button type="button" aria-expanded={open} onClick={(e) => (!e.detail || !getSelection()?.toString()) && setOpen(!open)} className="flex w-full items-start pr-3 pl-1 text-left outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.04] k-ring">
          <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="grid h-[22px] w-3 shrink-0 place-items-center text-fg-subtle">
            <ChevronRight size={10} aria-hidden />
          </motion.span>
          <span className={cn(row, "pl-0")}>{words}</span>
        </button>
      ) : (
        <div className={cn(row, "pr-3 pl-4")}>{words}</div>
      )}
      <Fold open={open && code}>
        <Code f={f} />
      </Fold>
    </li>
  );
}

function Code({ f }: { f: IssueFrame }) {
  const first = f.codeLine ?? 1;
  const width = String(first + f.code!.length - 1).length;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- a scroll area must be reachable by keyboard (WCAG 2.1.1)
    <div tabIndex={0} className="overflow-x-auto bg-canvas py-1.5 outline-none [scrollbar-width:thin] k-ring">
      <code className="block w-max min-w-full">
        {f.code!.map((text, k) => {
          const n = first + k;
          const failed = n === f.line;
          return (
            <span key={n} aria-current={failed || undefined} className={cn("block pr-3 whitespace-pre select-text", failed ? "bg-crashed/12 text-fg" : "text-fg-muted")}>
              <span aria-hidden className={cn("tabular mr-3 inline-block pl-4 text-right select-none", failed ? "text-crashed" : "text-fg-faint")} style={{ width: `calc(${width}ch + 16px)` }}>
                {n}
              </span>
              {text || " "}
            </span>
          );
        })}
      </code>
    </div>
  );
}

/** Opens downwards, without its own state. */
export function Fold({ open, children, className }: { open: boolean; children: ReactNode; className?: string }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <AnimatePresence initial={false}>
      {open && (
        <motion.div initial={{ height: reduce ? "auto" : 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: reduce ? "auto" : 0, opacity: 0 }} transition={spring} className={cn("overflow-hidden", className)}>
          {children}
        </motion.div>
      )}
    </AnimatePresence>
  );
}

/** start: open, when the app's own code is nowhere in it. */
function Libraries({ label, frames, built, start }: { label: string; frames: IssueFrame[]; built: boolean; start: boolean }) {
  const [open, setOpen] = useState(start);
  const spring = useSpring("snappy");
  return (
    <li>
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen(!open)}
        className="flex w-full items-center gap-1 px-2 py-0.5 text-left text-fg-subtle outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.04] hover:text-fg-muted k-ring"
      >
        <motion.span animate={{ rotate: open ? 90 : 0 }} transition={spring} className="inline-flex">
          <ChevronRight size={12} aria-hidden />
        </motion.span>
        {label}
      </button>
      <Fold open={open} className="pl-2">
        <ol>
          {frames.map((f, i) => (
            // oxlint-disable-next-line react/no-array-index-key -- the printed order is the identity
            <Frame key={i} f={f} built={built} />
          ))}
        </ol>
      </Fold>
    </li>
  );
}
