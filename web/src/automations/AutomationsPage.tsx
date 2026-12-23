// /p/$projectId/automations (D354): a trigger, a prompt, a pull request. Every
// automation is a sentence whose blue parts edit in place, with its last runs
// as dots, this month's cost against its budget, and a switch. Empty, the page
// offers starting points; what is missing before anything can run is on top,
// with its fix. ?automation= and &run= open one, ?new= the editor.
//
// Research: Linear's filters (a formula read as a sentence, each part clickable
// where it stands: https://linear.app/docs/filters), Huang and Cakmak, UbiComp
// 2015 (word triggers as moments and say "or": people misread states and
// combined triggers), Apple's personal automations in Shortcuts, and GitHub's
// "Run workflow" button above the list of runs.
import { CircleArrowUp, Hammer, PencilLine, Plus, ScanSearch, ShieldAlert, Sparkles, Workflow, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, type MouseEvent, type Ref } from "react";
import { setAppContext } from "@/app/context";
import { automationsRoute } from "@/app/router";
import { until } from "@/backups/logic";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { useNow, useProjectEnv } from "@/traces/parts";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Automation, AutomationStart } from "./api";
import { AutomationSheet } from "./AutomationSheet";
import { Editor } from "./Editor";
import { draftOf, patchOf, plain, sentenceOf, statusLine } from "./logic";
import { automationMenu, type PageActions } from "./menus";
import * as ops from "./ops";
import { BudgetMeter, GuideLink, MoreButton, Problems, RunDots } from "./parts";
import { useAutomations, useAutomationsLive, useOptions, useShown } from "./queries";
import { SecretDialog } from "./SecretDialog";
import { Sentence, type PickCtx } from "./Sentence";
import { visitSecrets } from "./store";

const START_ICON: Record<string, LucideIcon> = { "fix-deployment": Hammer, "look-at-errors": ScanSearch, "update-dependencies": CircleArrowUp, "triage-vulnerability": ShieldAlert };
const iconOf = (id: string) => START_ICON[id] ?? Sparkles;

export function AutomationsPage() {
  const { projectId } = automationsRoute.useParams();
  const search = automationsRoute.useSearch();
  const navigate = automationsRoute.useNavigate();
  useEffect(() => setAppContext({ projectId, view: "other", selection: [] }), [projectId]);
  useEffect(() => visitSecrets(projectId), [projectId]);
  useAutomationsLive(projectId);
  const { envs, envId, loaded } = useProjectEnv(projectId, undefined);
  const q = useAutomations(projectId);
  const o = useOptions(projectId, envId);
  const now = useNow();
  const list = useShown(q.data);
  const options = o.data;
  // Together, so neither pushes the other down when it comes.
  const ready = !!list && loaded && (!!options || o.isError);

  /** Opening is a step back can undo; closing is not one of its own. */
  const set = (s: typeof search) => void navigate({ search: s, replace: Object.keys(s).length === 0 });
  const page: PageActions = {
    open: (a, run) => set({ automation: a.id, run }),
    edit: (a) => set({ automation: a.id, new: true }),
  };
  const ctx: PickCtx = { events: options?.events ?? [], envs, repos: [...new Set((list ?? []).map((a) => a.workspace.repository))] };
  const editing = search.new && search.automation ? list?.find((a) => a.id === search.automation) : undefined;
  const editor = !!search.new && (!search.automation || !!editing);
  const names = (but?: string) => (list ?? []).filter((a) => a.id !== but).map((a) => a.name);

  return (
    <div className="mx-auto h-full max-w-5xl overflow-y-auto px-2 pt-5 pb-24" style={{ scrollbarGutter: "stable" }}>
      <header className="flex items-start justify-between gap-4 pb-4">
        <div className="min-w-0">
          <h1 className="font-display text-2xl font-semibold">Automations</h1>
          <p className="mt-1 max-w-2xl text-xs text-pretty text-fg-subtle">Something happens, an agent works on it in a sandbox, and you get a pull request to read. Click a blue part to change it. <GuideLink /></p>
        </div>
        {/* The empty page has the starting points themselves. */}
        {!!list?.length && options && (
          <DropdownMenu
            align="end"
            trigger={
              <Button size="sm" variant="primary" icon={Plus}>
                New automation
              </Button>
            }
            entries={[
              ...options.starts.map((s) => ({ kind: "item" as const, label: s.name, icon: iconOf(s.id), onSelect: () => set({ new: s.id }) })),
              { kind: "separator" },
              { kind: "item", label: "Start empty", icon: PencilLine, onSelect: () => set({ new: true }) },
            ]}
          />
        )}
      </header>

      {q.isError && !list ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : !ready ? (
        <div className="flex flex-col gap-2" aria-busy aria-label="Loading automations">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} className="h-[76px] rounded-lg" />
          ))}
        </div>
      ) : (
        <div className="flex flex-col gap-2">
          {o.isError && !options && <Problem error={o.error} onRetry={() => o.refetch()} />}
          {options && <Problems problems={options.problems} projectId={projectId} />}
          {list.length ? (
            <ul className="flex flex-col gap-2" aria-label="Automations">
              <AnimatePresence initial={false} mode="popLayout">
                {list.map((a) => (
                  <Row key={a.id} a={a} ctx={ctx} taken={names(a.id)} now={now} page={page} />
                ))}
              </AnimatePresence>
            </ul>
          ) : (
            options && <Starts starts={options.starts} onStart={(id) => set({ new: id ?? true })} />
          )}
        </div>
      )}

      {ready && (
        <AutomationSheet id={editor ? undefined : search.automation} run={search.run} list={list} problems={options?.problems ?? []} ctx={ctx} now={now} page={page} onRun={(run) => set({ automation: search.automation, run })} onClose={() => set({})} />
      )}
      {ready && options && (
        <Editor
          open={editor}
          projectId={projectId}
          automation={editing}
          start={typeof search.new === "string" ? search.new : undefined}
          options={options}
          ctx={ctx}
          taken={names(editing?.id)}
          envId={envId ?? ""}
          onClose={() => set(editing ? { automation: editing.id } : {})}
          onSaved={(a, run) => set({ automation: a.id, run: run?.id })}
        />
      )}
      {/* Portals stack in the order they open: mounted again with each sheet, and after it, the dialog is always the top one. */}
      <SecretDialog key={search.automation ?? ""} wait={editor} />
    </div>
  );
}

function Row({ a, ctx, taken, now, page, ref }: { a: Automation; ctx: PickCtx; taken: readonly string[]; now: number; page: PageActions; ref?: Ref<HTMLLIElement> }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const entries = automationMenu(a, page);
  const menu = useContextMenu(() => entries);
  const status = statusLine(a);
  // The whole row opens it; its own buttons and what they open do not.
  const open = (e: MouseEvent<HTMLLIElement>) => {
    const t = e.target as Element;
    if (e.currentTarget.contains(t) && !t.closest("button, a, [role=switch]")) page.open(a);
  };
  return (
    // oxlint-disable-next-line jsx-a11y/click-events-have-key-events, jsx-a11y/no-noninteractive-element-interactions -- the status line below the sentence is the button, and every menu entry is also in "more"
    <motion.li
      ref={ref}
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.97 }}
      transition={spring}
      onClick={open}
      onContextMenu={menu}
      className="flex items-start gap-3.5 rounded-lg bg-surface py-3 pr-2.5 pl-4 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-[calc(160ms*var(--k-dur,1))] hover:shadow-[0_0_0_1px_var(--color-line-strong)]"
    >
      <Switch checked={a.enabled} onCheckedChange={(on) => void ops.setEnabled(a, on)} aria-label={`${plain(sentenceOf(a, ctx))}: on`} className="mt-1" />
      <div className="min-w-0 flex-1">
        <Sentence d={draftOf(a)} ctx={ctx} taken={taken} version={a.version} onSave={(d, seen) => void ops.edit(a, patchOf(a, d), seen)} className={cn("block text-sm leading-6 transition-opacity duration-[calc(200ms*var(--k-dur,1))]", !a.enabled && "opacity-70")} />
        <button type="button" aria-label={`Open ${a.name}`} onClick={() => page.open(a)} className="flex h-5 w-full min-w-0 items-center rounded-xs text-left outline-none k-ring">
          <Truncated className={cn("text-2xs", status.tone === "warn" ? "text-warning" : "text-fg-subtle")}>
            {status.text}
          </Truncated>
        </button>
      </div>
      <div className="flex shrink-0 flex-col items-end gap-1 pt-0.5">
        <RunDots a={a} now={now} onOpen={(run) => page.open(a, run)} />
        <BudgetMeter a={a} now={now} />
      </div>
      <Tip content={a.nextRun && `Next: ${new Date(a.nextRun).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}`} disabled={!a.nextRun}>
        <span className="tabular mt-0.5 w-20 shrink-0 text-right text-2xs leading-5 text-fg-subtle">{a.nextRun ? until(Date.parse(a.nextRun) - now) : ""}</span>
      </Tip>
      <MoreButton name={a.name} entries={entries} />
    </motion.li>
  );
}

/** The empty page: starting points, one click from a filled-in editor. */
function Starts({ starts, onStart }: { starts: AutomationStart[]; onStart(id?: string): void }) {
  const cards = [...starts.map((s) => ({ id: s.id as string | undefined, name: s.name, text: s.description, icon: iconOf(s.id) })), { id: undefined, name: "Start empty", text: "Choose what starts it and say what to do.", icon: PencilLine }];
  return (
    <div className="flex flex-col items-center pb-6">
      <EmptyState icon={Workflow} title="No automations yet" body="Pick a starting point. You see all of it, and can change it, before anything runs." />
      <ul className="grid w-full max-w-3xl gap-2.5 sm:grid-cols-2" aria-label="Starting points">
        {cards.map((c) => (
          <li key={c.name}>
            <button
              type="button"
              aria-label={`${c.name}. ${c.text}`}
              onClick={() => onStart(c.id)}
              className="flex h-full w-full items-start gap-3 rounded-lg bg-surface p-4 text-left shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[box-shadow,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:shadow-[0_0_0_1px_var(--color-line-strong)] active:scale-[0.98] k-ring"
            >
              <span className="grid size-8 shrink-0 place-items-center rounded-md bg-accent/12 text-accent">
                <c.icon size={16} strokeWidth={1.75} aria-hidden />
              </span>
              <span className="min-w-0">
                <span className="block text-[13px] font-medium text-fg">{c.name}</span>
                <span className="mt-0.5 block text-xs text-pretty text-fg-subtle">{c.text}</span>
              </span>
            </button>
          </li>
        ))}
      </ul>
    </div>
  );
}
