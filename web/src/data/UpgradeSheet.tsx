// The guided Postgres upgrade (D364): check, copy, upgrade, compare, then the
// switch. The work is the server's: this shows where it stands and can be
// closed and opened again at any moment.
//
// Everything has its place from the first frame: the headline, the bar and all
// five steps are always drawn, and only the area under them changes. What is
// measured is said as a number and a range (van der Bles 2020: ranges keep
// trust); a bar only fills while there is something to measure it by, and
// sweeps when there is not (Harrison 2007: a bar that stalls near its end
// feels slowest). Only step changes are announced, never seconds (ARIA22).
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle, ArrowRight, Ban, CircleCheck, Copy, Info, RotateCw, ScrollText, type LucideIcon } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { lazy, Suspense, useState, type ReactNode } from "react";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { problemOf } from "@/backups/logic";
import { ProblemCard, Stepper, useNow } from "@/backups/parts";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { settingNode } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { Disclosure } from "@/ui/disclosure";
import { Field, Input } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { validImage } from "./image-switch";
import { dk } from "./queries";
import { setUpgradeUi, useUpgradeUi } from "./store";
import {
  STEP_NAMES,
  byLevel,
  canGoBack,
  comparedText,
  fromName,
  imageAt,
  imagesIn,
  isBusy,
  keeperOf,
  methodName,
  newerMajors,
  newestRun,
  pgMajor,
  stageOf,
  stageText,
  stepsOf,
  stepText,
  toName,
  upgradeApi,
  writesClock,
  type Finding,
  type Stage,
  type UpgradeMethod,
  type UpgradePlan,
  type UpgradeRun,
  type UpgradeState,
} from "./upgrade-logic";
import { UpgradeHelp, act, goBack, keepLabel, keepVersion, stopUpgrade, upgradeNow, upgradeUnrehearsed, useUpgrade, useUpgradesOn } from "./upgrade-ops";

const UpgradeLog = lazy(() => import("./UpgradeLog").then((m) => ({ default: m.UpgradeLog })));

const said = { pending: "waiting", running: "in progress", done: "done", failed: "failed", skipped: "skipped" };

interface Foot {
  primary: { label: string; run(): unknown; variant?: "primary" | "danger"; disabled?: boolean };
  second?: { label: string; run(): unknown; icon?: LucideIcon; disabled?: boolean };
}

export function UpgradeSheet({ envId, id, image: asked, open, onClose }: { envId: string; id: string; image?: string; open: boolean; onClose(): void }) {
  const t = { envId, id };
  const q = useUpgrade(t);
  const on = useUpgradesOn();
  const { problem } = useUpgradeUi();
  const listed = useSetting("ui.add.versions.postgres");
  const reduce = useReduce();
  const spring = useSpring("snappy");
  // null: decided by what was asked for. A version other than the newest try's starts with the choice.
  const [edit, setEdit] = useState<boolean | null>(null);
  const [picked, setPicked] = useState<{ draft?: string; image?: string }>({});
  const [method, setMethod] = useState<UpgradeMethod | undefined>();
  const [log, setLog] = useState<{ run: string; open: boolean } | null>(null);

  const s = q.data;
  const n = s ? newestRun(s) : null;
  const planning = edit ?? (!!asked && asked !== n?.toImage);
  const stage: Stage | null = s ? stageOf(s, planning, on) : null;
  const majors = s ? newerMajors(pgMajor(s.image) || s.major, listed) : [];
  const tried = n && n.mode !== "revert" ? n.toImage : undefined;
  const image = picked.image ?? asked ?? tried ?? (s && majors.length ? imageAt(s.image, majors.at(-1)!) : "");
  const pick = (img: string) => setPicked({ draft: img, image: img.trim() });

  const plan = useQuery({
    queryKey: dk.upgradePlan(id, image, method ?? ""),
    queryFn: async () => (await upgradeApi.act(id, { action: "plan", image, method })).plan,
    enabled: open && stage === "plan" && validImage(image),
    retry: false,
    gcTime: 0,
    meta: { asks: true },
    // Another method, same image: what was found stays on screen meanwhile. Another image: it says nothing about that one.
    placeholderData: (prev, old) => (old?.queryKey[4] === image ? prev : undefined),
  });
  const blocked = !!plan.data?.findings.some((f) => f.level === "block");

  const rehearse = async (img = image) => {
    if (await act(t, { action: "rehearse", image: img, method })) setEdit(false);
  };
  const skip = async () => {
    if (s && plan.data && (await upgradeUnrehearsed(t, s, plan.data, method))) setEdit(false);
  };
  const choose = () => {
    setUpgradeUi({ problem: null });
    setEdit(true);
  };

  const close = { label: "Close", run: onClose };
  const again = { label: "Rehearse again", run: () => rehearse(s?.rehearsal?.toImage ?? tried) };
  const foot = ((): Foot => {
    if (!s || !stage) return { primary: close };
    switch (stage) {
      case "plan":
        return { primary: { label: "Rehearse on a copy", run: () => rehearse(), disabled: !plan.data || plan.isPlaceholderData || blocked }, second: { label: "Check again", icon: RotateCw, run: () => plan.refetch(), disabled: !validImage(image) } };
      case "rehearsing":
        return { primary: close, second: { label: "Stop rehearsal", run: () => stopUpgrade(t, s) } };
      case "running":
        return { primary: close, second: { label: "Stop the upgrade…", run: () => void stopUpgrade(t, s) } };
      case "switching":
        return { primary: close, second: { label: "Stop the upgrade…", run: () => {}, disabled: true } };
      case "reverting":
        return { primary: close, second: n?.steps.at(-1)?.state === "pending" ? { label: "Stop…", run: () => void stopUpgrade(t, s) } : undefined };
      case "rehearsed":
        return { primary: { label: `Upgrade to ${n ? toName(n) : ""}…`, variant: "danger", run: () => void upgradeNow(t, s, n!) }, second: again };
      case "stale":
        return { primary: again, second: { label: "Other version…", run: choose } };
      case "upgraded":
        return { primary: { label: "Done", run: onClose }, second: { label: `Go back to ${fromName(s.run!)}…`, run: () => goBack(t) } };
      case "back":
        return { primary: close, second: { label: "Upgrade again…", run: choose } };
      case "failed":
        if (n?.mode === "revert" || !n?.noHarm) return { primary: canGoBack(s) ? { label: `Go back to ${fromName(s.run!)}…`, run: () => goBack(t) } : close };
        return { primary: again, second: { label: "Other version or method…", run: choose } };
      case "stopped":
        return n?.mode === "revert" && canGoBack(s) ? { primary: close, second: { label: `Go back to ${fromName(s.run!)}…`, run: () => goBack(t) } } : { primary: again, second: { label: "Other version or method…", run: choose } };
      default:
        return { primary: close };
    }
  })();

  // store-read-ok: only a stand-in until the upgrade's own state, which has the name, is here
  const cachedName = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === id)?.name;
  const name = s?.name ?? cachedName ?? "Postgres";
  const showsRun = stage !== "plan" && stage !== "off" && stage !== "unsupported" ? n : null;
  const size = showsRun?.sizeBytes || plan.data?.sizeBytes || 0;
  // Worded as of the moment it happened, so passing minutes are not announced as news.
  const announced = s && stage ? stageText(stage, s, Date.parse(n?.endedAt ?? n?.startedAt ?? "") || 0).title : "";

  return (
    <>
      <Sheet
        open={open}
        onOpenChange={(o) => !o && onClose()}
        title={`Upgrade ${name}`}
        description={
          <span className="flex h-5 min-w-0 items-center gap-1.5 font-mono text-2xs text-fg-subtle">
            <span className="max-w-1/2 shrink-0 truncate" title={showsRun?.fromImage ?? s?.image}>{showsRun?.fromImage ?? s?.image ?? ""}</span>
            <ArrowRight size={11} className="shrink-0" aria-label="to" />
            <span className="truncate text-fg-muted" title={showsRun?.toImage ?? image}>{(showsRun?.toImage ?? image) || "a newer version"}</span>
            {size > 0 && <span className="shrink-0">· {bytes(size)}</span>}
          </span>
        }
        footer={
          <>
            <Button variant="ghost" icon={ScrollText} className={cn("mr-auto", !n && "invisible max-sm:hidden")} onClick={() => setLog(n && { run: n.id, open: true })}>
              Log
            </Button>
            {/* The same two buttons in every stage: the focus stays where it is when a step ticks. */}
            <Button variant="ghost" icon={foot.second?.icon} disabled={foot.second?.disabled} className={foot.second ? undefined : "hidden"} onClick={() => foot.second?.run() as Promise<unknown>}>
              {foot.second?.label}
            </Button>
            <Button variant={foot.primary.variant ?? "primary"} disabled={foot.primary.disabled} onClick={() => foot.primary.run() as Promise<unknown>}>
              {foot.primary.label}
            </Button>
          </>
        }
      >
        <output aria-atomic="true" className="sr-only">
          {[announced, n?.writesStoppedAt && !n.writesResumedAt && "Writes are stopped", isBusy(s) && stepText(n)].filter(Boolean).join(". ")}
        </output>
        {q.isError && !s ? (
          <ProblemCard
            problem={problemOf(q.error)}
            actions={
              <>
                <UpgradeHelp />
                <Button size="sm" icon={RotateCw} onClick={() => q.refetch()}>
                  Try again
                </Button>
              </>
            }
          />
        ) : (
          <div className="flex flex-col gap-4">
            <Headline s={s} n={n} stage={stage} />
            <div className="min-h-[254px]">
              <Stepper steps={stepsOf(showsRun)} labels={{ list: showsRun?.mode === "revert" ? "Steps of going back" : "Upgrade steps", steps: stepLabels(showsRun) }} />
            </div>
            <div className="min-h-[220px]">
              <AnimatePresence initial={false} mode="popLayout">
                {problem ? (
                  <motion.div key="problem" initial={{ opacity: 0, y: reduce ? 0 : 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, transition: { duration: 0.1 } }} transition={spring} className="pb-3">
                    <ProblemCard
                      problem={problemOf(problem)}
                      actions={
                        <>
                          <UpgradeHelp />
                          <Button size="xs" variant="ghost" onClick={() => setUpgradeUi({ problem: null })}>
                            Dismiss
                          </Button>
                        </>
                      }
                    />
                  </motion.div>
                ) : null}
                {s && stage && (
                  <motion.div
                    key={stage}
                    initial={{ opacity: 0, y: reduce ? 0 : 4, filter: reduce ? "none" : "blur(2px)" }}
                    animate={{ opacity: 1, y: 0, filter: reduce ? "none" : "blur(0px)" }}
                    exit={{ opacity: 0, filter: reduce ? "none" : "blur(2px)", transition: { duration: 0.12 } }}
                    transition={spring}
                    className="flex flex-col gap-3"
                  >
                    {stage === "plan" ? (
                      <PlanBody
                        from={s.image}
                        majors={majors}
                        image={image}
                        draft={picked.draft ?? image}
                        onDraft={(draft) => setPicked((p) => ({ ...p, draft }))}
                        onPick={pick}
                        method={method}
                        onMethod={setMethod}
                        plan={plan.data ?? undefined}
                        pending={plan.isFetching}
                        error={plan.error}
                        onSkip={plan.data && !plan.isPlaceholderData && !blocked ? skip : undefined}
                      />
                    ) : stage === "unsupported" ? (
                      <UpgradeHelp className="" />
                    ) : (
                      showsRun && (
                        <RunBody
                          r={showsRun}
                          stage={stage}
                          keeper={keeperOf(s)}
                          onKeep={() => void keepVersion(t)}
                          onChoose={choose}
                          onUse={(img) => {
                            pick(img);
                            choose();
                          }}
                        />
                      )
                    )}
                  </motion.div>
                )}
              </AnimatePresence>
            </div>
          </div>
        )}
      </Sheet>
      {log && (
        <Suspense fallback={null}>
          <UpgradeLog key={log.run} runId={log.run} resourceId={id} name={name} open={log.open} onClose={() => setLog({ ...log, open: false })} />
        </Suspense>
      )}
    </>
  );
}

const stepLabels = (r: UpgradeRun | null): Record<string, ReactNode> =>
  Object.fromEntries(
    stepsOf(r).map((x) => [
      x.name,
      <>
        {r?.mode === "revert" && x.name === "switch" ? "Switch back" : (STEP_NAMES[x.name] ?? x.name)}
        <span className="sr-only">, {said[x.state]}</span>
      </>,
    ]),
  );

/** What is going on in one line, what it means under it, and the bar. As tall in every stage. */
function Headline({ s, n, stage }: { s: UpgradeState | undefined; n: UpgradeRun | null; stage: Stage | null }) {
  const busy = isBusy(s);
  const now = useNow(busy ? 1000 : 30_000);
  const bouncy = useSpring("bouncy");
  const reduce = useReduce();
  if (!s || !stage)
    return (
      <div className="flex min-h-[100px] flex-col gap-2 pt-1" aria-busy>
        <Skeleton className="h-6 w-64" />
        <Skeleton className="h-4 w-full" />
        <Skeleton className="h-4 w-48" />
      </div>
    );
  const text = stageText(stage, s, now);
  const clock = busy && n ? writesClock(s, n, now) : null;
  const Mark = stage === "upgraded" || stage === "back" ? CircleCheck : stage === "failed" ? AlertTriangle : null;
  return (
    <div className="flex min-h-[100px] flex-col">
      <div className="flex items-center gap-2">
        {Mark && (
          <motion.span key={stage} initial={{ opacity: 0, scale: reduce ? 1 : 0.5 }} animate={{ opacity: 1, scale: 1 }} transition={bouncy} className={stage === "failed" ? "text-crashed" : "text-live"}>
            <Mark size={20} aria-hidden />
          </motion.span>
        )}
        <h3 className="font-display text-xl leading-7 text-balance text-fg">{text.title}</h3>
      </div>
      {clock && <p className="tabular text-[13px] text-pretty text-fg">{clock.text}</p>}
      <p className="text-[13px] text-pretty text-fg-muted">{settingNode(text.sub)}</p>
      <div className="mt-auto pt-2">
        {busy ? (
          // oxlint-disable-next-line jsx-a11y/prefer-tag-over-role -- a bar that fills by itself, or sweeps
          <div role="progressbar" aria-label="Progress" aria-valuetext={stepText(n) || "Working"} className="relative h-1 overflow-hidden rounded-full bg-surface-3 text-building">
            {clock?.part == null ? (
              <span className="k-indeterminate" />
            ) : (
              <motion.span className="block h-full w-full origin-left rounded-full bg-current" initial={false} animate={{ scaleX: clock.part }} transition={reduce ? { duration: 0 } : { duration: 1, ease: "linear" }} />
            )}
          </div>
        ) : (
          <div className="h-1" />
        )}
      </div>
    </div>
  );
}

const methodText: Record<UpgradeMethod | "auto", string> = {
  auto: "Kild takes a dump for small databases and pg_upgrade for large ones, when both images fit together. The rehearsal decides.",
  dump: "Writes everything again. Works between any two images, and takes longer the more data there is.",
  pg_upgrade: "Works on a copy of the files, so it is much faster for large databases. Both images have to be built alike.",
};

function PlanBody({
  from,
  majors,
  image,
  draft,
  onDraft,
  onPick,
  method,
  onMethod,
  plan,
  pending,
  error,
  onSkip,
}: {
  from: string;
  majors: number[];
  image: string;
  draft: string;
  onDraft(v: string): void;
  onPick(v: string): void;
  method: UpgradeMethod | undefined;
  onMethod(m: UpgradeMethod | undefined): void;
  plan: UpgradePlan | undefined;
  pending: boolean;
  error: unknown;
  onSkip: (() => unknown) | undefined;
}) {
  const typed = draft.trim();
  const bad = !!typed && !validImage(typed);
  return (
    <>
      <div className="flex items-end gap-3">
        {majors.length > 0 && (
          <Field label="Version">
            <Segmented aria-label="Version to upgrade to" value={String(pgMajor(image))} onChange={(m) => onPick(imageAt(from, Number(m)))} items={majors.map((m) => ({ value: String(m), label: String(m) }))} />
          </Field>
        )}
        <div className="min-w-0 flex-1">
          <Field label="Image" htmlFor="upgrade-image">
            <Input
              id="upgrade-image"
              mono
              value={draft}
              placeholder="postgres:18"
              spellCheck={false}
              autoComplete="off"
              aria-invalid={bad || undefined}
              onChange={(e) => onDraft(e.target.value)}
              onBlur={() => typed && !bad && typed !== image && onPick(typed)}
              onKeyDown={(e) => e.key === "Enter" && typed && !bad && onPick(typed)}
            />
          </Field>
        </div>
      </div>
      {bad ? (
        <p role="alert" className="text-xs text-danger">
          Write it as repository:tag, like postgres:18 or ghcr.io/owner/image:18.
        </p>
      ) : !typed ? (
        <p className="text-xs text-fg-muted">Type the image of the newer version, then press Enter.</p>
      ) : error && !pending ? (
        <ProblemCard problem={problemOf(error)} actions={<UpgradeHelp />} />
      ) : !plan ? (
        <div className="flex flex-col gap-2" aria-busy aria-label="Looking at the database">
          <Skeleton className="h-4 w-full" />
          <Skeleton className="h-4 w-3/4" />
          <Skeleton className="h-16 w-full rounded-md" />
        </div>
      ) : (
        <>
          <p className="text-xs text-pretty text-fg-muted">
            {bytes(plan.sizeBytes)} to move, by {methodName[plan.method]}. {settingNode(plan.why)} It needs up to {bytes(plan.needBytes)} next to the database while it works
            {plan.freeBytes > 0 ? `, and ${bytes(plan.freeBytes)} is free` : ""}.
          </p>
          <Findings list={plan.findings} onUse={onPick} />
          {!plan.findings.length && (
            <p className="flex items-center gap-1.5 text-xs text-fg-muted">
              <CircleCheck size={14} className="shrink-0 text-live" aria-hidden /> Nothing in the way so far. The rehearsal looks at the new image too.
            </p>
          )}
        </>
      )}
      <Disclosure label="Choose the method yourself">
        <Segmented
          size="sm"
          className="self-start"
          aria-label="Method"
          value={method ?? "auto"}
          onChange={(m) => onMethod(m === "auto" ? undefined : m)}
          items={[
            { value: "auto", label: "Kild chooses" },
            { value: "dump", label: "Dump and restore" },
            { value: "pg_upgrade", label: "pg_upgrade" },
          ]}
        />
        <p className="min-h-8 text-2xs text-pretty text-fg-subtle">{methodText[method ?? "auto"]}</p>
      </Disclosure>
      <div>
        <Button size="sm" variant="ghost" className="-ml-2.5" disabled={!onSkip} onClick={() => void onSkip?.()}>
          Upgrade without a rehearsal…
        </Button>
      </div>
    </>
  );
}

function RunBody({ r, stage, keeper, onKeep, onChoose, onUse }: { r: UpgradeRun; stage: Stage; keeper: UpgradeRun | null; onKeep(): void; onChoose(): void; onUse(image: string): void }) {
  // What it failed with is often a finding: then the finding says it, with its list and the image that helps.
  const cause = stage === "failed" ? r.findings.find((f) => f.code === r.error?.code) : undefined;
  const rest = r.findings.filter((f) => f !== cause);
  const differences = r.compared?.differences ?? [];
  return (
    <>
      {stage === "failed" && r.error && (cause ? <div role="alert"><FindingRow f={cause} onUse={onUse} /></div> : <ProblemCard problem={r.error} actions={<UpgradeHelp />} />)}
      {/* Known from the start, so it stands above what arrives while it runs. */}
      {r.method && r.mode !== "revert" && (
        <p className="text-xs text-pretty text-fg-subtle">
          Method: {methodName[r.method]}. {settingNode(r.why ?? "")}
        </p>
      )}
      {r.compared && (
        <p className="flex gap-1.5 text-xs text-pretty text-fg-muted">
          {differences.length ? <AlertTriangle size={14} className="mt-px shrink-0 text-crashed" aria-hidden /> : <CircleCheck size={14} className="mt-px shrink-0 text-live" aria-hidden />}
          {comparedText(r.compared)}
        </p>
      )}
      {differences.length > 0 && (
        <ul aria-label="What is not the same" className="max-h-40 overflow-y-auto rounded-md bg-surface-2 p-2.5 font-mono text-2xs text-fg-muted select-text">
          {differences.map((d) => (
            <li key={d}>{d}</li>
          ))}
        </ul>
      )}
      <Findings list={rest} onUse={onUse} />
      {stage === "rehearsed" && (
        <div>
          <Button size="sm" variant="ghost" className="-ml-2.5" onClick={onChoose}>
            Other version or method…
          </Button>
        </div>
      )}
      {r.backupId && <p className="text-xs text-fg-muted">The newer data is saved as a backup. It is in this database's Backups.</p>}
      {keeper && (
        <div>
          <Button size="sm" variant="ghost" className="-ml-2.5" onClick={onKeep}>
            {keepLabel(keeper)}
          </Button>
        </div>
      )}
    </>
  );
}

function Findings({ list, onUse }: { list: Finding[]; onUse(image: string): void }) {
  if (!list.length) return null;
  return (
    <ul aria-label="What the check found" className="flex flex-col gap-2">
      {byLevel(list).map((f) => (
        <li key={f.code}>
          <FindingRow f={f} onUse={onUse} />
        </li>
      ))}
    </ul>
  );
}

const levels: Record<Finding["level"], { icon: LucideIcon; said: string; tone: string; box: string }> = {
  block: { icon: Ban, said: "In the way", tone: "text-crashed", box: "bg-crashed/8 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_30%,transparent)]" },
  warn: { icon: AlertTriangle, said: "Warning", tone: "text-warning", box: "bg-warning/8 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]" },
  info: { icon: Info, said: "Good to know", tone: "text-fg-subtle", box: "bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]" },
};

function FindingRow({ f, onUse }: { f: Finding; onUse(image: string): void }) {
  const l = levels[f.level];
  const images = imagesIn(f);
  const all = [f.what + ".", f.why, f.items.join(", "), f.fix && `Fix: ${f.fix}`].filter(Boolean).join("\n");
  const menu = useContextMenu(() => [
    ...images.map((img) => ({ kind: "item" as const, label: `Use ${img}`, icon: ArrowRight, onSelect: () => onUse(img) })),
    { kind: "item", label: "Copy the fix", icon: Copy, disabled: f.fix ? false : "There is nothing to fix", onSelect: () => void copyText(f.fix ?? "", "the fix") },
    { kind: "item", label: "Copy all of it", icon: Copy, onSelect: () => void copyText(all, "it") },
  ]);
  return (
    <div onContextMenu={menu} className={cn("flex items-start gap-2 rounded-md p-2.5 text-xs", l.box)}>
      <l.icon size={14} className={cn("mt-0.5 shrink-0", l.tone)} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="font-medium text-fg">
          <span className="sr-only">{l.said}: </span>
          {f.what}
        </p>
        <p className="mt-0.5 text-pretty text-fg-muted">{settingNode(f.why)}</p>
        {f.items.length > 0 && (
          <ul className="mt-1.5 flex max-h-24 flex-wrap gap-1 overflow-y-auto">
            {f.items.map((x) => (
              <li key={x} className="max-w-full truncate rounded-[4px] bg-tint/[0.07] px-1 font-mono text-[11px] leading-4 text-fg" title={x}>
                {x}
              </li>
            ))}
          </ul>
        )}
        {f.fix && (
          <p className="mt-1.5 break-words text-pretty text-fg select-text">
            <span className="text-fg-subtle">Fix: </span>
            {settingNode(f.fix)}
          </p>
        )}
        {(images.length > 0 || f.level === "block") && (
          <div className="mt-2 flex flex-wrap items-center gap-x-2.5 gap-y-1.5">
            {images.map((img) => (
              <Button key={img} size="xs" variant="secondary" onClick={() => onUse(img)}>
                Use {img}
              </Button>
            ))}
            {f.level === "block" && <UpgradeHelp className="" />}
          </div>
        )}
      </div>
      {f.fix && <CopyButton text={f.fix} what="the fix" className="-mt-1 -mr-1" />}
    </div>
  );
}
