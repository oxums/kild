// What a compile says (D363): one line that never changes height (what runs,
// with its seconds and Cancel; then the result), and under it the problems by
// file. A result with errors is not an alert: the line says it, politely.
//
// Patterns: nothing for the first moments, then that work goes on, then a way
// to stop it (Nielsen, response times,
// https://www.nngroup.com/articles/response-times-3-important-limits/); the
// problems as a list that jumps to the code (VS Code's Problems view).
import { ArrowRight, ChevronRight, CircleAlert, CircleCheck, Copy, CornerDownRight, Ellipsis, ExternalLink, FileText, Hammer, ScrollText, TriangleAlert, Upload, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { useNow } from "@/backups/parts";
import { DocsLink, Reveal, useDocsHref } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { copy } from "@/panel/ops";
import { settingNode } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { SpinnerClassic } from "@/ui/spinners";
import { cancelCompile, type CompileRun, type CompileState } from "./compile";
import { firstProblem, groupProblems, hasPlace, progressOf } from "./compile-logic";
import { diagnosticText, resultLine, type Diagnostic, type ResultTone } from "./compile-stream";
import { Ring } from "./Toolchain";

/** What can be done from here; the same everywhere it is offered. */
export interface CompileActions {
  compile(): void;
  deploy(): void;
  /** Why it can't deploy now. */
  noDeploy?: string;
  jump(d: Diagnostic): void;
}

/** True once something runs for longer than ui.feedback.spinner_delay: a quick compile never flickers. */
function useLate(run: CompileRun | undefined): boolean {
  const delay = useSetting("ui.feedback.spinner_delay");
  const on = !!run;
  const [late, setLate] = useState(false);
  if (!on && late) setLate(false);
  useEffect(() => {
    if (!on) return;
    const t = setTimeout(() => setLate(true), delay);
    return () => clearTimeout(t);
  }, [on, delay]);
  return on && late;
}

/** Seconds since start, in the width of the longest it has been. Not read out: it would never stop. */
function Elapsed({ since }: { since: number }) {
  const s = Math.max(0, Math.floor((useNow(1000) - since) / 1000));
  return (
    <span aria-hidden className="shrink-0 text-fg-subtle tabular">
      {s < 60 ? `${s} s` : `${Math.floor(s / 60)} min ${String(s % 60).padStart(2, "0")} s`}
    </span>
  );
}

const PHASE = { waiting: "Waiting for its turn", toolchain: "Getting the toolchain", building: "Compiling", reading: "Reading the result" } as const;

function Running({ run }: { run: CompileRun }) {
  const part = progressOf(run.doneBytes, run.totalBytes);
  const tool = run.phase === "toolchain";
  return (
    <>
      <span className="grid size-3.5 shrink-0 place-items-center text-fg-muted">{tool ? <Ring size={14} progress={part} /> : <SpinnerClassic size={13} />}</span>
      {tool && (
        // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- drawn as a ring beside it
        <span role="progressbar" aria-label="Getting the toolchain" aria-valuemin={0} aria-valuemax={100} aria-valuenow={part === undefined ? undefined : Math.round(part * 100)} className="sr-only" />
      )}
      <span className="min-w-0 truncate text-fg-muted tabular">
        {run.text || PHASE[run.phase ?? "building"]}
        {tool && part !== undefined && ` · ${Math.round(part * 100)}%`}
      </span>
      <Elapsed since={run.startedAt} />
      <span className="flex-1" />
    </>
  );
}

/** What each message means and how to fix it. */
const HELP = "../site/src/content/docs/guides/webassembly-functions.mdx#troubleshooting";

const TONE: Record<ResultTone, string> = { ok: "text-fg-muted", warning: "text-warning", error: "text-danger", quiet: "text-fg-subtle" };

export function CompileBar({ id, state, keys, actions }: { id: string; state: CompileState | undefined; keys: string; actions: CompileActions }) {
  const late = useLate(state?.run);
  const help = useDocsHref(HELP);
  const [open, setOpen] = useState(false);
  const [output, setOutput] = useState(false);
  const shown = state?.shown;
  // One that was stopped says nothing about the code: what was known before stays.
  const result = state?.quiet && (state.quiet.outcome === "superseded" || !shown) ? state.quiet : shown?.result;
  const line = result ? resultLine(result, (n) => bytes(n, 1)) : undefined;
  const failed = result?.outcome === "failed";
  const first = result && firstProblem(result.diagnostics);
  const problems = shown?.diagnostics ?? [];
  // Not shown!.log in a handler: the React Compiler takes that for a promise that shown is there, and reads it at every render.
  const log = shown?.log ?? "";
  // Another result: its reason starts folded.
  const [seen, setSeen] = useState(state?.seq);
  if (seen !== state?.seq) {
    setSeen(state?.seq);
    setOpen(false);
  }
  const entries = (): MenuEntry[] => [
    { kind: "item", label: result ? "Compile again" : "Compile", icon: Hammer, onSelect: actions.compile },
    { kind: "item", label: "Deploy", icon: Upload, disabled: actions.noDeploy ?? false, onSelect: actions.deploy },
    { kind: "separator" },
    { kind: "item", label: "Go to the first problem", icon: CornerDownRight, disabled: !first && "No problem has a place in your files", onSelect: () => first && actions.jump(first) },
    { kind: "item", label: problems.length === 1 ? "Copy the problem" : "Copy all problems", icon: Copy, disabled: !problems.length && "There are none", onSelect: () => void copy(problems.map(diagnosticText).join("\n"), "problems") },
    ...(failed ? [{ kind: "item" as const, label: "Copy the reason", icon: Copy, onSelect: () => void copy(line!.text, "reason") }] : []),
    { kind: "item", label: output && log ? "Hide the compiler's output" : "Show the compiler's output", icon: ScrollText, disabled: !log && "It printed nothing", onSelect: () => setOutput((o) => !o) },
    { kind: "item", label: "Copy the compiler's output", icon: FileText, disabled: !log && "It printed nothing", onSelect: () => void copy(log, "output") },
    ...(help ? [{ kind: "separator" as const }, { kind: "item" as const, label: "Troubleshooting in the docs", icon: ExternalLink, onSelect: () => void window.open(help, "_blank", "noopener,noreferrer") }] : []),
  ];
  const menu = useContextMenu(entries);
  const Icon = line?.tone === "error" ? CircleAlert : line?.tone === "warning" ? TriangleAlert : line?.tone === "ok" ? CircleCheck : Hammer;
  const text = line?.text ?? (keys ? `Not compiled yet. ${keys} compiles it, saved or not` : "Not compiled yet");
  const content = (
    <>
      <Icon size={13} aria-hidden className={cn("shrink-0", line?.tone === "ok" && "text-live", !line && "text-fg-faint")} />
      <span title={text} className="min-w-0 truncate tabular">
        {text}
      </span>
    </>
  );
  const button = "k-ring -mx-1 flex h-6 min-w-0 items-center gap-2 rounded-xs px-1 text-left transition-colors hover:bg-tint/[0.05]";
  return (
    <div onContextMenu={menu} className="border-t border-line text-xs">
      <div className="flex h-9 items-center gap-1 pr-1.5 pl-3">
        <div className="relative h-6 min-w-0 flex-1">
          <AnimatePresence initial={false}>
            {/* Often started from the keyboard, so it only fades. */}
            <motion.div key={late ? "run" : "result"} initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={{ duration: 0.12 }} className={cn("absolute inset-0 flex items-center gap-2", !late && TONE[line?.tone ?? "quiet"])}>
              {late && state?.run ? (
                <Running run={state.run} />
              ) : failed ? (
                <button type="button" aria-expanded={open} onClick={() => setOpen((o) => !o)} className={button}>
                  {content}
                  <ChevronRight size={12} aria-hidden className={cn("shrink-0 transition-transform duration-150", open && "rotate-90")} />
                </button>
              ) : first ? (
                <button type="button" onClick={() => actions.jump(first)} className={button}>
                  {content}
                  <ArrowRight size={12} aria-hidden className="shrink-0 text-fg-subtle" />
                </button>
              ) : (
                content
              )}
            </motion.div>
          </AnimatePresence>
        </div>
        {late && (
          <Button size="xs" variant="ghost" icon={X} onClick={() => cancelCompile(id)}>
            Cancel
          </Button>
        )}
        <DropdownMenu align="end" trigger={<IconButton label="More about this compile" icon={Ellipsis} size="icon-sm" />} entries={entries()} />
      </div>
      <output aria-live="polite" className="sr-only">
        {late ? PHASE[state?.run?.phase ?? "building"] : line?.tone === "quiet" ? "" : line?.text}
      </output>
      <Reveal show={failed && open}>
        <div className="flex items-start gap-2 bg-danger/[0.06] px-3 py-2.5">
          <p className="min-w-0 flex-1 text-pretty break-words whitespace-pre-wrap text-fg select-text">
            {settingNode(line?.text)} <DocsLink href={HELP}>Troubleshooting</DocsLink>
          </p>
          <div className="flex shrink-0 flex-col items-stretch gap-1">
            <Button size="xs" onClick={actions.compile}>
              Compile again
            </Button>
            {log && (
              <Button size="xs" variant="ghost" aria-expanded={output} onClick={() => setOutput((o) => !o)}>
                {output ? "Hide output" : "Show output"}
              </Button>
            )}
          </div>
        </div>
      </Reveal>
      <Reveal show={output && !!log}>
        <section aria-label="The compiler's output" className="border-t border-line">
          <div className="flex h-8 items-center gap-1 pr-1.5 pl-3">
            <h4 className="min-w-0 flex-1 truncate text-2xs text-fg-subtle">The compiler's output</h4>
            <IconButton label="Copy the output" icon={Copy} size="icon-sm" onClick={() => void copy(log, "output")} />
            <IconButton label="Hide the output" icon={X} size="icon-sm" onClick={() => setOutput(false)} />
          </div>
          {/* oxlint-disable-next-line jsx-a11y/no-noninteractive-tabindex -- it scrolls, so the keyboard has to reach it */}
          <pre tabIndex={0} className="k-ring max-h-64 overflow-auto px-3 pb-2.5 font-mono text-2xs leading-4 text-fg-muted select-text">
            {log}
          </pre>
        </section>
      </Reveal>
    </div>
  );
}

/** Every problem of the last result, by file. dimmed: the code is newer than they are. */
export function Problems({ state, paths, dimmed, actions }: { state: CompileState | undefined; paths: readonly string[]; dimmed: boolean; actions: CompileActions }) {
  const result = state?.shown?.result;
  // What it closes with is what it had, not an empty box.
  const [last, setLast] = useState(result);
  if (result?.diagnostics.length && result !== last) setLast(result);
  const more = last?.more ?? 0;
  return (
    <Reveal show={!!result?.diagnostics.length}>
      <div className={cn("max-h-64 overflow-y-auto border-t border-line py-1 transition-opacity duration-150", dimmed && "opacity-60")}>
        {groupProblems(last?.diagnostics ?? [], paths).map((g) => (
          <section key={g.title} aria-label={`Problems: ${g.title}`} className="px-1 pb-1">
            <h4 className={cn("sticky top-0 bg-surface px-2 py-1 text-2xs text-fg-subtle", g.file && "font-mono")}>
              {g.title} <span className="tabular">({g.items.length})</span>
            </h4>
            <ul>
              {g.items.map((d, i) => (
                <Problem key={i} d={d} here={hasPlace(d) && paths.includes(d.file!)} actions={actions} />
              ))}
            </ul>
          </section>
        ))}
        {more > 0 && (
          <p className="px-3 pb-1 text-2xs text-fg-subtle tabular">
            {more} more {more === 1 ? "is" : "are"} not shown. Fix these first: the rest often goes with them.
          </p>
        )}
      </div>
    </Reveal>
  );
}

function Problem({ d, here, actions }: { d: Diagnostic; here: boolean; actions: CompileActions }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Go to it", icon: CornerDownRight, disabled: here ? false : d.generated ? "It is in code that Kild or a tool generated" : "It has no place in your files", onSelect: () => actions.jump(d) },
    { kind: "item", label: "Copy the problem", icon: Copy, onSelect: () => void copy(diagnosticText(d), "problem") },
    ...(d.hint ? [{ kind: "item" as const, label: "Copy the hint", icon: Copy, onSelect: () => void copy(d.hint!, "hint") }] : []),
    { kind: "separator" },
    { kind: "item", label: "Compile again", icon: Hammer, onSelect: actions.compile },
  ]);
  const Icon = d.severity === "error" ? CircleAlert : TriangleAlert;
  const body = (
    <>
      <Icon size={13} aria-label={d.severity} className={cn("mt-0.5 shrink-0", d.severity === "error" ? "text-danger" : "text-warning")} />
      <span className="min-w-0 flex-1">
        <span className="block break-words whitespace-pre-wrap text-fg">{d.message}</span>
        {d.hint && <span className="mt-0.5 block break-words whitespace-pre-wrap text-fg-muted">{d.hint}</span>}
      </span>
      <span className="shrink-0 pt-px font-mono text-2xs text-fg-subtle tabular">
        {d.code}
        {d.line ? `${d.code ? " · " : ""}${d.line}${d.column ? `:${d.column}` : ""}` : ""}
      </span>
    </>
  );
  const box = "flex w-full items-start gap-2 rounded-sm px-2 py-1.5 text-left text-xs";
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu repeats what the row and the bar do
    <li onContextMenu={menu}>
      {here ? (
        <button type="button" onClick={() => actions.jump(d)} className={cn(box, "k-ring transition-colors hover:bg-tint/[0.05]")}>
          {body}
        </button>
      ) : (
        <div className={box}>{body}</div>
      )}
    </li>
  );
}
