// What a component needs from its host (D114), in the add form and on a
// degraded instance: each missing program with the COMPLETE install command
// for that host (one line: repository, key, update, install) in a code block
// with Copy, a switcher for the other recipes, and Run when Kild may run it
// (no root, on the server's host; the server decides and says why not).
// Run asks first, showing the exact command, then streams the output into a
// small log and checks again; Check again re-detects at any time.
//
// Patterns: VS Code's "missing tools: Install All" prompt with its output
// channel (golang/vscode-go wiki "Tools"), Homebrew Bundle's `brew bundle
// check` (declare, detect, install what is missing), mise backends (one tool,
// several install sources, the first that fits the host) and Coolify's server
// validation (checks, then installs over the wire showing the log).
import { useQueryClient } from "@tanstack/react-query";
import { BookOpen, Check, ChevronDown, Copy, Lock, Play, RefreshCw, Square, TerminalSquare, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef, useState, type MouseEvent } from "react";
import { qk } from "@/api/queries";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy, errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Select } from "@/ui/select";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip } from "@/ui/tooltip";
import { endText, hostLabel, needsLabel, shownRecipe, sortRequirements, switcherRecipes, type InstallEnd, type RequirementReport, type RequirementStatus } from "./requirements";
import { requirementsApi } from "./requirements-api";

/** The panel; renders nothing when the component needs nothing that is missing. */
export function RequirementsPanel({ report: initial, className }: { report: RequirementReport; className?: string }) {
  const [report, setReport] = useState(initial);
  // A newer report from the parent (a refetch) replaces ours.
  const [seen, setSeen] = useState(initial);
  if (initial !== seen) {
    setSeen(initial);
    setReport(initial);
  }
  const qc = useQueryClient();
  const list = sortRequirements(report.requirements ?? []);
  const missing = list.filter((s) => !s.met);
  const needed = missing.filter((s) => !s.optional);
  const required = needed.length;
  if (!missing.length) return null;

  const refresh = (r: RequirementReport | null) => {
    if (r) setReport(r);
    void qc.invalidateQueries({ queryKey: qk.components }); // the catalog and the lists
    void qc.invalidateQueries({ queryKey: ["component"] });
  };
  const checkAgain = async () => {
    try {
      const r = await requirementsApi.check(report.component, true);
      refresh(r);
      return !r || r.missing === 0;
    } catch {
      return false;
    }
  };
  const replace = (st: RequirementStatus) => {
    const next = (report.requirements ?? []).map((s) => (s.name === st.name ? st : s));
    refresh({ ...report, requirements: next, missing: next.filter((s) => !s.met && !s.optional).length });
  };

  return (
    <section
      aria-label="What this component needs"
      className={cn(
        "flex flex-col gap-2 rounded-xl px-3 py-2.5",
        required ? "bg-warning/[0.07] shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_22%,transparent)]" : "bg-surface shadow-[0_0_0_1px_var(--color-line)]",
        className,
      )}
    >
      <header className="flex items-center gap-2">
        <Wrench size={14} className={cn("shrink-0", required ? "text-warning" : "text-fg-subtle")} aria-hidden />
        <span className="min-w-0 flex-1">
          <span className="block text-xs font-medium text-fg">
            {required ? needsLabel(needed) : "Optional programs"} on {hostLabel(report)}
          </span>
          <span className="block text-2xs text-pretty text-fg-subtle">
            {required ? `You can add it now: it starts working once ${required === 1 ? "that is" : "they are"} there. ${report.host === "agent" ? "Kild tries again by itself every few minutes." : "Restart it then."}` : "Only some settings use them."}
          </span>
        </span>
        <CheckButton icon={RefreshCw} size="xs" run={checkAgain}>
          Check again
        </CheckButton>
      </header>
      {missing.map((st) => (
        <RequirementCard key={st.name} st={st} component={report.component} onStatus={replace} onCheck={checkAgain} />
      ))}
    </section>
  );
}

function RequirementCard({ st, component, onStatus, onCheck }: { st: RequirementStatus; component: string; onStatus(st: RequirementStatus): void; onCheck(): Promise<boolean> }) {
  const [open, setOpen] = useState(!st.optional);
  const [picked, setPicked] = useState<string>();
  const [log, setLog] = useState<{ text: string; err?: boolean }[]>([]);
  const [run, setRun] = useState<"idle" | "running" | "done">("idle");
  const [end, setEnd] = useState<{ ok: boolean; text: string }>();
  const abort = useRef<AbortController>(null);
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  useEffect(() => () => abort.current?.abort(), []);
  const recipe = shownRecipe(st, picked);
  const recipes = switcherRecipes(st);
  const docs = recipe?.docsUrl || st.docsUrl;

  const start = async () => {
    if (!recipe) return;
    const ok = await confirm({
      title: `Run this on the server?`,
      body: (
        <div className="flex flex-col gap-2">
          <span>Kild runs it with sh as its own user (not root), for {st.name}. You'll see the output as it goes.</span>
          <code className="block max-h-40 overflow-auto rounded-md bg-surface-2 px-2.5 py-2 font-mono text-2xs break-all whitespace-pre-wrap text-fg">{recipe.command}</code>
        </div>
      ),
      confirmLabel: "Run",
    });
    if (!ok) return;
    abort.current = new AbortController();
    setLog([]);
    setEnd(undefined);
    setRun("running");
    let result: InstallEnd | undefined;
    try {
      result = await requirementsApi.install(
        { component, requirement: st.name, recipe: recipe.id },
        (l) => setLog((prev) => [...prev, "stdout" in l ? { text: l.stdout } : { text: (l as { stderr: string }).stderr, err: true }]),
        abort.current.signal,
      );
    } catch (e) {
      setEnd({ ok: false, text: (e as Error).name === "AbortError" ? "Stopped. Check again to see what got installed." : errorText(e) });
    }
    setRun("done");
    if (result) {
      setEnd(endText(result, st.name));
      if (result.status) onStatus(result.status);
    }
  };

  const menu = (e: MouseEvent) =>
    openContextMenu(e, [
      { kind: "item", label: "Copy command", icon: Copy, disabled: recipe ? false : "No install command for this host", onSelect: () => recipe && void copy(recipe.command, "command") },
      {
        kind: "item",
        label: "Run…",
        icon: Play,
        disabled: run === "running" ? "Already running" : recipe?.runnable ? false : (recipe?.notRunnable ?? "Nothing to run"),
        onSelect: () => void start(),
      },
      { kind: "item", label: "Check again", icon: RefreshCw, onSelect: () => void onCheck() },
      { kind: "item", label: "Open install docs", icon: BookOpen, disabled: docs ? false : "No docs linked", onSelect: () => void window.open(docs, "_blank", "noopener") },
      ...(recipes.length > 1
        ? [{ kind: "separator" as const }, { kind: "label" as const, label: "Install with" }, ...recipes.map((r) => ({ kind: "item" as const, label: r.label, checked: r.id === recipe?.id, onSelect: () => setPicked(r.id) }))]
        : []),
      { kind: "separator" },
      { kind: "item", label: "Copy program name", icon: Copy, onSelect: () => void copy(st.binaries?.[0] ?? st.name, "name") },
    ]);

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- context menu; every entry is also a visible control
    <div onContextMenu={menu} className="rounded-lg bg-surface px-2.5 py-2 shadow-[0_0_0_1px_var(--color-line)]">
      <button type="button" onClick={() => setOpen((o) => !o)} aria-expanded={open} className="k-ring flex w-full items-center gap-2 rounded-sm text-left outline-none">
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate text-[13px] font-medium text-fg">{st.name}</span>
            <span className={cn("shrink-0 rounded-full px-1.5 text-2xs leading-4", st.optional ? "bg-tint/[0.06] text-fg-muted" : st.checked ? "bg-warning/15 text-warning" : "bg-tint/[0.06] text-fg-muted")}>
              {st.optional ? "Optional" : st.checked ? "Missing" : "Not checked"}
            </span>
          </span>
          {st.why && <span className="block text-2xs text-pretty text-fg-subtle">{st.why}</span>}
        </span>
        <motion.span animate={{ rotate: open ? 180 : 0 }} transition={spring} className="shrink-0 text-fg-faint">
          <ChevronDown size={14} aria-hidden />
        </motion.span>
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="body"
            initial={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            animate={reduce ? { opacity: 1 } : { height: "auto", opacity: 1 }}
            exit={reduce ? { opacity: 0 } : { height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-2 pt-2">
              {st.problem && <p className="text-2xs text-pretty break-words text-fg-muted">{st.problem}</p>}
              {recipe ? (
                <>
                  <div className="flex items-center gap-2">
                    {recipes.length > 1 ? (
                      <Select
                        aria-label="Install with"
                        variant="bare"
                        value={recipe.id}
                        onChange={setPicked}
                        className="h-6 min-w-0 rounded-full bg-tint/[0.05] px-2 text-2xs"
                        items={recipes.map((r) => ({
                          value: r.id,
                          label: r.label,
                          description: r.applies ? (r.needsRoot ? "Needs root" : "No root needed") : "For another system",
                          badge: r.id === st.recipe ? "This host" : undefined,
                          badgeTone: "accent" as const,
                        }))}
                      />
                    ) : (
                      <span className="truncate text-2xs text-fg-subtle">{recipe.label}</span>
                    )}
                    <span className="flex-1" />
                    {docs && <DocsLink href={docs} className="shrink-0 text-2xs" />}
                  </div>
                  <div className="group relative">
                    <AnimatePresence initial={false} mode="popLayout">
                      <motion.pre
                        key={recipe.id}
                        initial={{ opacity: 0, filter: reduce ? "none" : "blur(2px)" }}
                        animate={{ opacity: 1, filter: "blur(0px)" }}
                        exit={{ opacity: 0, filter: reduce ? "none" : "blur(2px)" }}
                        transition={spring}
                        className="max-h-32 overflow-auto rounded-md bg-surface-2 py-2 pr-9 pl-2.5 font-mono text-2xs leading-relaxed break-all whitespace-pre-wrap text-fg select-all"
                      >
                        {recipe.command}
                      </motion.pre>
                    </AnimatePresence>
                    <IconButton label="Copy command" icon={Copy} size="icon-sm" variant="ghost" className="absolute top-1 right-1" onClick={() => void copy(recipe.command, "command")} />
                  </div>
                  <div className="flex min-h-7 items-center gap-2">
                    {recipe.runnable ? (
                      <>
                        <span className="flex-1 text-2xs text-pretty text-fg-subtle">No root needed: Kild can run it for you, as its own user.</span>
                        {run === "running" ? (
                          <Button size="xs" icon={Square} onClick={() => abort.current?.abort()}>
                            Stop
                          </Button>
                        ) : (
                          <Button size="xs" variant="primary" icon={Play} onClick={start}>
                            {run === "done" ? "Run again" : "Run"}
                          </Button>
                        )}
                      </>
                    ) : (
                      <span className="flex flex-1 items-start gap-1.5 text-2xs text-pretty text-fg-subtle">
                        <Lock size={12} className="mt-px shrink-0" aria-hidden />
                        {recipe.needsRoot ? "Needs root: copy it and run it on the server as root, then Check again." : recipe.notRunnable}
                      </span>
                    )}
                  </div>
                </>
              ) : (
                <p className="text-2xs text-pretty text-fg-subtle">
                  No install command fits this host. {st.docsUrl ? "The install page lists the other ways." : "Install it with your system's package manager."} {st.docsUrl && <DocsLink href={st.docsUrl} />}
                </p>
              )}
              <AnimatePresence initial={false}>
                {run !== "idle" && (
                  <motion.div key="log" initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={bouncy} className="flex flex-col gap-1.5">
                    <InstallLog lines={log} running={run === "running"} />
                    {end && (
                      <output className={cn("flex items-start gap-1.5 text-2xs text-pretty", end.ok ? "text-live" : "text-danger")}>
                        {end.ok ? <Check size={12} className="mt-px shrink-0" aria-hidden /> : <TerminalSquare size={12} className="mt-px shrink-0" aria-hidden />}
                        {end.text}
                      </output>
                    )}
                  </motion.div>
                )}
              </AnimatePresence>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** The live output: follows the end unless you scrolled up to read. */
function InstallLog({ lines, running }: { lines: { text: string; err?: boolean }[]; running: boolean }) {
  const ref = useRef<HTMLPreElement>(null);
  const stick = useRef(true);
  useEffect(() => {
    const el = ref.current;
    if (el && stick.current) el.scrollTop = el.scrollHeight;
    // oxlint-disable-next-line react-hooks/exhaustive-deps, react/exhaustive-effect-dependencies -- runs on every new line, to follow the end
  }, [lines]);
  return (
    <div className="relative">
      <pre
        ref={ref}
        aria-live="polite"
        aria-label="Install output"
        onScroll={(e) => {
          const el = e.currentTarget;
          stick.current = el.scrollHeight - el.scrollTop - el.clientHeight < 16;
        }}
        className="h-32 overflow-auto rounded-md bg-[color-mix(in_oklab,var(--color-bg),black_25%)] px-2.5 py-2 font-mono text-2xs leading-relaxed break-all whitespace-pre-wrap text-fg-muted"
      >
        {lines.map((l, i) => (
          <span key={i} className={l.err ? "text-fg-subtle" : undefined}>
            {l.text}
          </span>
        ))}
        {!lines.length && <span className="text-fg-faint">{running ? "Starting…" : "No output."}</span>}
      </pre>
      {running && (
        <Tip content="Running">
          <span className="absolute top-2 right-2 text-fg-subtle">
            <SpinnerClassic size={12} />
          </span>
        </Tip>
      )}
    </div>
  );
}
