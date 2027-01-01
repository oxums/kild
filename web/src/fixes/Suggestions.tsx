// "How to fix" on a failed deployment (D399): the card Kild knows for this
// failure, and at its end "Suggest fixes", which asks the assistant's model
// once. It answers with up to three rows: a change that one press puts in the
// draft (Undo and Changes stand there afterwards), or commands to run by hand.
// Nothing deploys by itself. The answer is kept, so opening the sheet again
// asks and pays nothing.
//
// The rows' place opens with the press and has their height while the model
// thinks, so the answer moves nothing.
//
// Patterns: Vercel's and Railway's fixes on a failed deploy (a proposal you
// apply, on the page of the failure), GitHub's Copilot Autofix (what it would
// change is shown, a person takes it), Apple's HIG on generative AI (say when
// something is generated, keep the person in control, make undoing easy).
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { Check, ChevronRight, Copy, GitCompareArrows, Info, Plus, RefreshCwOff, RotateCw, Settings2, Stethoscope, TriangleAlert, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useId, useMemo, useState } from "react";
import { runAction } from "@/actions/registry";
import { ApiError, type ResourcePatch } from "@/api/api";
import { envQuery, qk, useResource } from "@/api/queries";
import type { Deployment, EnvironmentView, JsonSchema, StagedChange } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { AgentIcon } from "@/assistant/AgentIcon";
import { builds } from "@/cache/service";
import { openReview } from "@/envs/review";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { pushUndo } from "@/lib/undo";
import { copy, refreshEnv, stage } from "@/panel/ops";
import { closeDeployment } from "@/panel/panel-store";
import { changeDocs } from "@/screens/diff";
import { ChangeDiff } from "@/screens/ReviewSheet";
import { openAiSettings } from "@/settings/ai/add-request";
import { formatHuman } from "@/settings/number-format";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import { Spinner } from "@/ui/spinners";
import { Tip, Truncated } from "@/ui/tooltip";
import { fixesApi, useFixHint, type FixPlace, type FixSuggestions, type FixSuggestionView } from "./api";
import { FixCard, fixCardClass, Steps } from "./FixHint";
import { useKeepFocus } from "./keep-focus";
import { changeWords, FIX_HELP, stepWords, undoPatch } from "./logic";
import { askedWith, suggested, usePrinted, useStopWithCard } from "./runs";

/** What the machine it failed on is called. Without a nodeId, node is this server's name and not where it failed. */
const machineOf = (d: Deployment) => (d.nodeId ? d.node : undefined);

/** The card of a failed deployment: the known fix when there is one, and "Suggest fixes". */
export function DeploymentFix({ d, className }: { d: Deployment; className?: string }) {
  const hint = useFixHint(d.message);
  const failed = d.state === "failed" || d.state === "crashed"; // else a wake that failed: nothing to suggest for
  const at = useMemo(() => ({ deployment: d.id }), [d.id]);
  const s = useSuggest(d, at, failed);
  useStopWithCard(at); // also without a known fix: a suggestion can hold a check
  const menu = useContextMenu(s.menu);
  const service = useResource(d.environmentId, d.resourceId);
  const fresh = hint?.code === "stale_cache" && builds(service);
  const body = failed && (
    <>
      {fresh && (
        <Button size="sm" variant="primary" icon={RefreshCwOff} className="self-start" onClick={() => runAction("deployment.redeploy_fresh", { subject: { resourceId: d.resourceId, deploymentId: d.id } }) as Promise<unknown>}>
          Redeploy without the cache
        </Button>
      )}
      <Suggestions d={d} at={at} s={s} />
    </>
  );
  if (!hint)
    return (
      body && (
        // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- the menu repeats what the buttons do
        <section aria-label="How to fix" onContextMenu={menu} className={cn(fixCardClass, className)}>
          {body}
        </section>
      )
    );
  return (
    <FixCard hint={hint} at={at} name={machineOf(d)} className={className} more={failed ? s.menu : undefined}>
      {body}
    </FixCard>
  );
}

const keyOf = (id: string) => ["fixes", "suggestions", id];

function useSuggest(d: Deployment, at: FixPlace, on: boolean) {
  // Every edit of the draft can make a change fit or not: it is read again then, and shown as it was meanwhile.
  const draft = useQuery({
    ...envQuery(d.environmentId),
    select: (v) => `${v.environment.headRevision} ${JSON.stringify(v.changeset?.changes.filter((c) => c.resourceId === d.resourceId).map((c) => [c.path, c.after]) ?? [])}`,
  }).data;
  const poll = useSetting("ui.fixes.poll_interval");
  const q = useQuery({
    queryKey: [...keyOf(d.id), draft],
    queryFn: () => fixesApi.suggestions(d.id),
    enabled: on && draft !== undefined,
    placeholderData: keepPreviousData,
    refetchInterval: (x) => (x.state.data?.asking ? poll : false),
  });
  const [asking, setAsking] = useState(false);
  const [failed, setFailed] = useState<{ e: ApiError; after?: string }>();
  const thinking = asking || !!q.data?.asking;
  // A proxy can give up on a long answer while the model goes on: the answer that comes then takes the error away.
  const error = !thinking && failed?.after === q.data?.askedAt ? failed?.e : undefined;
  const no = q.data?.canAsk === false && "You can't change this service, so you can't ask for fixes";
  const has = !!q.data && (q.data.suggestions.length > 0 || !!q.data.none);
  const ask = async () => {
    if (thinking || no) return;
    setAsking(true);
    setFailed(undefined);
    try {
      const v = await fixesApi.suggest(d.id, askedWith(at));
      queryClient.setQueriesData({ queryKey: keyOf(d.id) }, v);
      suggested.add(d.id);
    } catch (e) {
      setFailed({ e: e instanceof ApiError ? e : new ApiError(0, "The question did not get through", e instanceof Error ? e.message : String(e)), after: q.data?.askedAt });
      await queryClient.invalidateQueries({ queryKey: keyOf(d.id) }); // is it still being written?
    }
    setAsking(false);
    void queryClient.invalidateQueries({ queryKey: keyOf(d.id) });
  };
  const menu = (): MenuEntry[] => [
    { kind: "item", label: has ? "Ask again for fixes" : "Suggest fixes", icon: AgentIcon, disabled: thinking ? "The model is thinking" : no, onSelect: () => void ask() },
    { kind: "item", label: "Diagnose with the assistant", icon: Stethoscope, onSelect: () => void runAction("deployment.diagnose", { subject: { resourceId: d.resourceId, deploymentId: d.id } }) },
  ];
  /** Shows what a press did before the server's word for it is here. */
  const mark = (i: number, state: FixSuggestionView["state"]) =>
    queryClient.setQueriesData<FixSuggestions>({ queryKey: keyOf(d.id) }, (v) => v && { ...v, suggestions: v.suggestions.map((x, n) => (n === i ? { ...x, state } : x)) });
  return { data: q.data, waiting: q.isPending && suggested.has(d.id), thinking, no, has, error, ask, menu, mark };
}

type Suggest = ReturnType<typeof useSuggest>;

function Suggestions({ d, at, s }: { d: Deployment; at: FixPlace; s: Suggest }) {
  const spring = useSpring("gentle");
  const snappy = useSpring("snappy");
  const reduce = useReduce();
  const outputs = usePrinted(at).length;
  const { data, thinking, has, error } = s;
  const open = thinking || has || !!error || s.waiting;
  const reads = s.no ? `${s.no}.` : `The model reads the failure, log${outputs ? `, settings and ${outputs === 1 ? "output" : `${outputs} outputs`} above` : " and settings"}. Secrets Kild recognises are masked.`;
  const phase = thinking ? "thinking" : has || error ? "done" : "idle";
  const keep = useKeepFocus(phase, true); // on "Ask again" a second Enter would ask, and pay, again
  return (
    <div className="@container flex flex-col not-first:mt-1 not-first:border-t not-first:border-line not-first:pt-2.5">
      <div {...keep} tabIndex={-1} aria-live="polite" className="relative h-7 text-xs outline-none">
        <AnimatePresence initial={false}>
          <motion.div
            key={phase}
            data-phase={phase}
            initial={{ opacity: 0, y: reduce ? 0 : 6 }}
            animate={{ opacity: 1, y: 0 }}
            exit={{ opacity: 0, y: reduce ? 0 : -6, transition: { duration: 0.12 } }}
            transition={snappy}
            className="absolute inset-0 flex items-center gap-2"
          >
            {phase === "idle" && (
              <Button size="sm" icon={AgentIcon} disabled={!!s.no} onClick={() => void s.ask()}>
                Suggest fixes
              </Button>
            )}
            {phase === "thinking" && (
              <>
                <Spinner kind="stencil" size={16} className="shrink-0 text-accent" />
                <span className="k-glimmer k-glimmer-accent shrink-0">Thinking</span>
              </>
            )}
            {phase !== "done" ? (
              <Truncated className="min-w-0 text-2xs text-fg-subtle @max-[39rem]:hidden">{reads}</Truncated>
            ) : (
              <>
                <AgentIcon size={13} aria-hidden className="shrink-0 text-accent" />
                <span className="shrink-0 text-2xs font-medium tracking-wide text-fg-subtle uppercase">Suggested fixes</span>
                <span className="min-w-0 flex-1 truncate text-right text-2xs text-fg-subtle">
                  {data?.model && (
                    <Tip content={data.usage ? `${formatHuman(data.usage.inputTokens, "tokens")} tokens read, ${formatHuman(data.usage.outputTokens, "tokens")} written` : undefined}>
                      <span>
                        {data.model}
                        {data.askedAt && `, ${ago(data.askedAt)}`}
                      </span>
                    </Tip>
                  )}
                </span>
                <Button size="xs" variant="ghost" icon={RotateCw} onClick={() => void s.ask()}>
                  {error ? "Try again" : "Ask again"}
                </Button>
              </>
            )}
          </motion.div>
        </AnimatePresence>
      </div>
      {/* Where it doesn't fit beside the button. It says what is sent, so it is never cut, and it stays, so nothing moves. */}
      <p className="mt-1.5 text-2xs text-pretty text-fg-subtle @[39rem]:hidden">{reads}</p>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div key="rows" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={reduce ? { duration: 0 } : spring} className="-mx-1 overflow-hidden">
            {/* The height of three rows, from the press on. */}
            <div className="flex min-h-[154px] flex-col gap-1.5 px-1 pt-2 pb-1">
              {error && <Failed e={error} />}
              {has ? (
                <ul inert={thinking} className={cn("flex flex-col gap-1.5 transition-opacity duration-[calc(200ms*var(--k-dur,1))]", thinking && "opacity-45")}>
                  {data!.suggestions.map((x, i) => {
                    const key = `${d.id} ${data!.askedAt} ${i}`;
                    return <Suggestion key={key} id={key} s={x} index={i} d={d} at={at} mark={(st) => s.mark(i, st)} />;
                  })}
                  {!data!.suggestions.length && (
                    <li className="k-rise flex gap-2 rounded-md bg-canvas/70 px-2.5 py-2 text-xs text-pretty text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)] select-text">
                      <Info size={13} aria-hidden className="mt-0.5 shrink-0 text-fg-subtle" />
                      <span className="min-w-0 [overflow-wrap:anywhere]">
                        <span className="block text-fg">The model found no fix it is sure of</span>
                        <SettingText text={data!.none} />
                      </span>
                    </li>
                  )}
                </ul>
              ) : (
                !error && [0, 1, 2].map((i) => <span key={i} aria-hidden className="k-skeleton block h-11 rounded-md" />)
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function Failed({ e }: { e: ApiError }) {
  const add = e.code === "no_provider";
  return (
    <div role="alert" className="k-rise flex flex-wrap items-start gap-x-2 gap-y-1.5 rounded-md bg-danger/8 px-2.5 py-2 text-xs text-pretty">
      <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0 text-danger" />
      <p className="min-w-0 flex-1 basis-56 text-fg-muted select-text">
        <span className="block text-fg">{e.message}</span>
        <SettingText text={e.detail} /> <DocsLink href={FIX_HELP}>Troubleshooting</DocsLink>
      </p>
      {(add || e.code === "assistant_off") && (
        <Button size="xs" icon={add ? Plus : Settings2} onClick={() => openAiSettings(add)}>
          {add ? "Add provider" : "Open AI settings"}
        </Button>
      )}
    </div>
  );
}

/** Stages on top of what the service is now: the shared stage() shows the config it is given. */
function stageFix(d: Deployment, patch: ResourcePatch) {
  const now = queryClient.getQueryData<EnvironmentView>(qk.env(d.environmentId))?.resources.find((r) => r.id === d.resourceId);
  return stage(d.environmentId, d.resourceId, { ...patch, ...(patch.config && { config: { ...now?.config, ...patch.config } }) }, "fix").then((cs) => {
    if (cs) void refreshEnv(d.environmentId);
    return !!cs; // a refusal was said by stage()
  });
}

/**
 * A yes to the command a model wrote and Kild would run. It shows what would be
 * staged to the letter, with Kild's words and nothing the model says about it.
 */
function approve(s: FixSuggestionView, changes: StagedChange[], schema?: JsonSchema) {
  const c = changes.find((x) => x.path === "config.startCommand");
  if (!c) return Promise.resolve(true); // it is staged like this already
  const command = s.change?.config?.startCommand;
  const rest = changes.filter((x) => x !== c);
  return confirm({
    approve: true,
    title: `Change how ${c.resourceName} starts?`,
    confirmLabel: "Approve and stage",
    body: (
      <div className="flex flex-col gap-3">
        <StartCommand label="Now" command={c.before} />
        <StartCommand label="Suggested" command={command} fresh />
        <p>{command ? "A model wrote this command. Once you deploy, it runs in the service and can read its variables and secrets." : "Once you deploy, the image decides what runs."}</p>
        {rest.length > 0 && <p className="text-xs [overflow-wrap:anywhere]">Also staged: {changeWords(rest, schema)}</p>}
      </div>
    ),
  });
}

/** The suggested one is never cut: what it does can stand at its end. */
function StartCommand({ label, command, fresh }: { label: string; command: unknown; fresh?: boolean }) {
  return (
    <div className="flex flex-col gap-1">
      <span className={cn("text-2xs font-medium", fresh ? "text-accent" : "text-fg-subtle")}>{label}</span>
      {typeof command === "string" && command ? (
        <code className={cn("block rounded-md bg-canvas px-2.5 py-2 font-mono text-xs [overflow-wrap:anywhere] whitespace-pre-wrap select-text", fresh ? "text-fg shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-accent)_45%,transparent)]" : "max-h-40 overflow-y-auto text-fg-muted shadow-[inset_0_0_0_1px_var(--color-line)]")}>{command}</code>
      ) : (
        <span className="px-2.5 py-1.5 text-xs shadow-[inset_0_0_0_1px_var(--color-line)] rounded-md">The image&apos;s own command</span>
      )}
    </div>
  );
}

/**
 * The draft as it was before a suggestion was staged from this page, for Undo.
 * A staged one's `changes` tell what is live instead, and writing that back
 * would lose what the person had staged there before.
 */
const undos = new Map<string, StagedChange[]>();

function Suggestion({ s, id: key, index, d, at, mark }: { s: FixSuggestionView; id: string; index: number; d: Deployment; at: FixPlace; mark(state: FixSuggestionView["state"]): void }) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  const id = useId();
  const schema = useResource(d.environmentId, d.resourceId)?.configSchema as JsonSchema | undefined;
  const [before, setBefore] = useState(() => undos.get(key));
  const keep = useKeepFocus(s.state ?? "");
  const changes = (s.changes ?? []) as StagedChange[];
  const steps = s.steps ?? [];
  const commands = steps.filter((x) => x.command);

  const put = async () => {
    if (!(await stageFix(d, s.change as ResourcePatch))) return false;
    mark("staged");
    return true;
  };
  const back = async (was: StagedChange[]) => {
    if (await stageFix(d, undoPatch(was))) mark("ready");
  };
  const take = async () => {
    if (s.approve && !(await approve(s, changes, schema))) return;
    undos.set(key, changes);
    setBefore(changes);
    setOpen(true); // all of what was staged, with Undo beside it
    if (await put()) pushUndo({ label: `Staged “${s.title}”`, undo: () => back(changes), redo: put });
  };
  const review = () => {
    closeDeployment(); // the sheet would cover it
    openReview(d.environmentId);
  };
  const done = s.state === "staged" || s.state === "applied";
  const line =
    s.state === "outdated"
      ? { key: "problem", text: s.problem }
      : s.state === "staged"
        ? { key: "staged", text: "Staged in your draft. Deploy it to use it." }
        : s.state === "applied"
          ? { key: "applied", text: "The service is set like this now." }
          : { key: "what", text: s.change ? changeWords(changes, schema) : stepWords(steps) };
  const text = [s.title, s.why, ...steps.flatMap((x) => [x.text, x.command]), ...changes.map((c) => c.summary)].filter(Boolean).join("\n");
  const menu = useContextMenu((): MenuEntry[] => [
    ...(s.change
      ? ([
          s.state === "staged"
            ? { kind: "item", label: "Take it back", icon: Undo2, disabled: !before && "What was there before is not known any more. Discard it in Changes", onSelect: () => void back(before!) }
            : { kind: "item", label: s.approve ? "Stage this change…" : "Stage this change", icon: Check, disabled: s.state === "ready" ? false : s.state === "applied" ? "The service is set like this now" : (s.problem ?? "It no longer fits"), onSelect: () => void take() },
          { kind: "item", label: "Open Changes", icon: GitCompareArrows, disabled: s.state !== "staged" && "Nothing of it is staged", onSelect: review },
        ] satisfies MenuEntry[])
      : []),
    { kind: "item", label: open ? "Hide the details" : "Show the details", onSelect: () => setOpen(!open) },
    { kind: "separator" },
    { kind: "item", label: "Copy the suggestion", icon: Copy, onSelect: () => void copy(text, "the suggestion") },
    { kind: "item", label: "Copy its commands", disabled: !commands.length && "It has no commands", onSelect: () => void copy(commands.map((x) => x.command).join("\n"), "the commands") },
  ]);
  const docs = () => {
    const all = changes.map((c) => ({ before: changeDocs(c, schema, { reveal: false, human: true }).before, after: changeDocs(c, schema, { reveal: true, human: true }).after }));
    const join = (k: "before" | "after") => all.flatMap((x) => x[k] ?? []).join("\n") || null;
    return { before: join("before"), after: join("after") };
  };
  return (
    <motion.li
      initial={{ opacity: 0, y: reduce ? 0 : 8, scale: reduce ? 1 : 0.985 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      transition={{ ...bouncy, delay: index * 0.05 }}
      onContextMenu={menu}
      className={cn(
        "rounded-md bg-canvas/70 transition-shadow duration-[calc(240ms*var(--k-dur,1))]",
        s.state === "staged" ? "shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-live)_38%,transparent)]" : "shadow-[inset_0_0_0_1px_var(--color-line)]",
      )}
    >
      <div className="flex min-h-11 items-center gap-1 pr-2">
        <button
          type="button"
          aria-expanded={open}
          aria-controls={id}
          onClick={() => setOpen(!open)}
          className="k-ring group/s flex min-h-11 min-w-0 flex-1 cursor-default items-center gap-2 self-stretch rounded-md pl-2 text-left"
        >
          <motion.span aria-hidden animate={{ rotate: open ? 90 : 0 }} transition={bouncy} initial={false} className="grid shrink-0 place-items-center text-fg-subtle transition-colors duration-150 group-hover/s:text-fg">
            <ChevronRight size={12} strokeWidth={2.2} />
          </motion.span>
          <span className="min-w-0 flex-1 py-1">
            <span className={cn("block text-[13px] leading-[18px] font-medium text-fg", open ? "[overflow-wrap:anywhere] text-pretty" : "truncate")}>{s.title}</span>
            <span id={`${id}-line`} className="relative block h-4 text-2xs leading-4 text-fg-muted">
              <AnimatePresence initial={false}>
                <motion.span
                  key={line.key}
                  initial={{ opacity: 0, y: reduce ? 0 : 5 }}
                  animate={{ opacity: 1, y: 0 }}
                  exit={{ opacity: 0, y: reduce ? 0 : -5, transition: { duration: 0.1 } }}
                  transition={spring}
                  className={cn("absolute inset-0 flex items-center gap-1", s.state === "outdated" && "text-warning")}
                >
                  {done && <Check size={11} strokeWidth={2.6} aria-hidden className="shrink-0 text-live" />}
                  <Truncated>{line.text}</Truncated>
                </motion.span>
              </AnimatePresence>
            </span>
          </span>
        </button>
        <div {...keep} className="shrink-0">
          {s.state === "ready" && (
            <span data-phase="ready">
              <Button size="xs" aria-label={`Stage: ${s.title}`} aria-describedby={`${id}-line`} onClick={take}>
                {s.approve ? "Stage…" : "Stage"}
              </Button>
            </span>
          )}
          {s.state === "staged" && (
            <motion.span data-phase="staged" initial={{ opacity: 0, x: reduce ? 0 : 6 }} animate={{ opacity: 1, x: 0 }} transition={bouncy} className="flex items-center gap-0.5">
              {before && (
                <Button size="xs" variant="ghost" icon={Undo2} onClick={() => back(before)}>
                  Undo
                </Button>
              )}
              <Button size="xs" icon={GitCompareArrows} onClick={review}>
                Changes
              </Button>
            </motion.span>
          )}
        </div>
      </div>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div id={id} initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={reduce ? { duration: 0 } : spring} className="overflow-hidden">
            <div className="flex flex-col gap-2 px-2.5 pb-2.5 pl-[30px]">
              <p className="text-xs [overflow-wrap:anywhere] text-pretty text-fg-muted select-text">
                <SettingText text={s.why} />
              </p>
              {changes.length > 0 && <ChangeDiff {...docs()} name="fix.yaml" />}
              {steps.length > 0 && <Steps steps={steps} at={at} name={machineOf(d)} />}
              {steps.some((x) => !x.check) && (
                <p className="flex gap-1.5 text-2xs text-pretty text-fg-subtle">
                  <Info size={11} aria-hidden className="mt-0.5 shrink-0" />
                  Kild never runs a command the model wrote. Read it before you run it yourself.
                </p>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </motion.li>
  );
}
