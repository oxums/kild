// "Make highly available" (D360): what you get, what a dead machine means, and
// what happens now. The same three pages arrange a group again.
//
// Say what a failover loses before it happens and leave the choice open. Two
// machines can't outvote each other, so they are never called automatic (etcd's
// quorum rule). Check everything that could stop it before anything stops (Azure
// flexible server does). The last page is the confirmation, so nothing is typed:
// the database keeps its data, and there is a way back.
import { useQuery } from "@tanstack/react-query";
import { Archive, AlertTriangle, Ban, Clock, HardDrive, RotateCw, Undo2, type LucideIcon } from "lucide-react";
import { useState, type ReactNode } from "react";
import { problemOf } from "@/backups/logic";
import { cn } from "@/lib/cn";
import { Stepper } from "@/nodes/Placement";
import { usePlacementOptions } from "@/nodes/placement-queries";
import { CopyButton } from "@/panel/CopyButton";
import { settingNode } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { Choice } from "@/ui/choice";
import { Sheet } from "@/ui/dialog";
import { Pages } from "@/ui/pages";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { dk } from "../queries";
import { AddMachine, HaProblem, Levels, TroubleLink } from "./bits";
import { cannotArrange, choices, haApi, LEVELS, levelWith, list, size, type HaPlan, type HaState } from "./ha-logic";
import { act, nameOf, showAvailability, useHa, type Target } from "./ha-ops";

const PAGES = ["get", "dies", "happens"] as const;
type Page = (typeof PAGES)[number];

export function HaSheet({ envId, id, open, onClose }: Target & { open: boolean; onClose(): void }) {
  const t = { envId, id };
  const q = useHa(t);
  const s = q.data;
  const [{ page, dir }, setAt] = useState<{ page: Page; dir: 1 | -1 }>({ page: "get", dir: 1 });
  const [count, setCount] = useState<number>();
  const [wait, setWait] = useState<boolean>();
  const [error, setError] = useState<unknown>(null);

  // store-read-ok: the name when it opened, which people also type to confirm
  const name = nameOf(t);
  const machines = useMachines(s);
  const have = s?.group ? Math.max(1, s.members.length - 1) : 0;
  const most = s?.offer?.most ?? Math.max(1, machines - 1, have);
  const replicas = Math.min(count ?? s?.offer?.replicas ?? have, most);
  const sync = wait ?? s?.offer?.synchronous ?? s?.synchronous ?? false;
  const level = s?.offer?.level ?? levelWith(machines);

  const plan = useQuery({
    queryKey: dk.haPlan(id, replicas, sync),
    queryFn: async () => (await haApi.act(id, { action: "plan", replicas, synchronous: sync })).plan,
    enabled: open && !!s && page === "happens",
    retry: false,
    staleTime: 0,
    gcTime: 0,
    meta: { asks: true },
  });
  const p = plan.data ?? undefined;
  const no = cannotArrange(s);
  // Only how a write is confirmed changes: that needs no restart. The same as before: there is nothing to do.
  const same = !!s?.group && !!p && !p.restarts && sync === s.synchronous;
  const blocked = !p || plan.isFetching || !!no || same || p.findings.some((f) => f.blocks);

  const go = (to: Page) => {
    setError(null);
    setAt({ page: to, dir: PAGES.indexOf(to) >= PAGES.indexOf(page) ? 1 : -1 });
  };
  const i = PAGES.indexOf(page);
  const run = async () => {
    setError(null);
    try {
      await act(t, { action: "convert", replicas, synchronous: sync });
      onClose();
      showAvailability(t);
    } catch (err) {
      setError(err);
    }
  };
  const c = choices(level, s?.maxLagBytes ?? null);

  return (
    <Sheet
      open={open}
      onOpenChange={(v) => !v && onClose()}
      title={s?.group ? `Arrange ${name} again` : `Make ${name} highly available`}
      description="Copies of the data on other machines, and one of them takes over when it has to."
      footer={
        <>
          <Button variant="ghost" className={cn("mr-auto", i === 0 && "invisible")} onClick={() => go(PAGES[i - 1] ?? "get")}>
            Back
          </Button>
          {page === "happens" ? (
            <Button variant="primary" disabled={blocked} onClick={run}>
              {!s?.group ? "Make it highly available" : p && !p.restarts ? "Change how writes wait" : "Arrange it again"}
            </Button>
          ) : (
            <Button variant="primary" disabled={!s} onClick={() => go(PAGES[i + 1]!)}>
              Next
            </Button>
          )}
        </>
      }
    >
      {q.isError && !s ? (
        <HaProblem
          problem={problemOf(q.error)}
          actions={
            <Button size="sm" icon={RotateCw} onClick={() => q.refetch()}>
              Try again
            </Button>
          }
        />
      ) : (
        <div className="flex h-full flex-col gap-4">
          <Segmented<Page>
            size="sm"
            className="self-start"
            aria-label="Steps"
            value={page}
            onChange={go}
            items={[
              { value: "get", label: "What you get" },
              { value: "dies", label: "If a machine dies" },
              { value: "happens", label: "What happens" },
            ]}
          />
          <div className="min-h-0 flex-1">
            <Pages page={page} dir={dir} focus="[data-ha-title]" className="k-ha-pages">
              <div className="-mx-1 flex min-h-0 flex-1 flex-col gap-4 overflow-y-auto overscroll-contain px-1 pb-2">
                {!s ? (
                  <Loading />
                ) : page === "get" ? (
                  <>
                    <Title sub={s.offer?.why ?? s.improve ?? `${LEVELS.find((l) => l.level === level)!.label} with ${machines === 1 ? "one machine" : `${machines} machines`}.`}>{level === "automatic" ? "Another machine takes over" : level === "manual" ? "A second machine has your data" : "A second copy, on the same machine"}</Title>
                    <div className="rounded-md p-1 shadow-[0_0_0_1px_var(--color-line)]">
                      <Levels level={level} />
                    </div>
                    {machines < 3 && <AddMachine />}
                    <div className="flex items-center gap-3 rounded-md px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
                      <div className="min-w-0 flex-1">
                        <p className="text-[13px] text-fg">Copies besides the primary</p>
                        <p className="text-xs text-pretty text-fg-muted">
                          {most === 1 ? "There is room for one." : `There is room for ${most}. More copies survive more dead machines, and each takes the full disk space.`}
                        </p>
                      </div>
                      <Stepper label="Copies besides the primary" value={replicas} min={1} max={most} onChange={setCount} />
                    </div>
                  </>
                ) : page === "dies" ? (
                  <>
                    <Title sub="You can change this later without a restart.">{level === "process" ? "When the primary stops" : "When the primary's machine dies"}</Title>
                    <fieldset className="flex flex-col gap-2">
                      <legend className="sr-only">What matters more</legend>
                      <Choice group="ha-sync" on={!sync} title={c.keep.title} text={settingNode(c.keep.text)} onPick={() => setWait(false)} />
                      <Choice group="ha-sync" on={sync} title={c.wait.title} text={settingNode(c.wait.text)} onPick={() => setWait(true)} />
                    </fieldset>
                  </>
                ) : (
                  <>
                    <Title sub={s.group ? "The primary's data stays as it is." : `${name} keeps its data and its address.`}>{s.group && p && !p.restarts ? "Nothing restarts" : "It restarts once"}</Title>
                    {error ? <HaProblem problem={problemOf(error)} /> : null}
                    {no && !error && <p className="text-xs text-pretty text-warning">{settingNode(`${no}.`)}</p>}
                    {plan.isError ? (
                      <HaProblem
                        problem={problemOf(plan.error)}
                        actions={
                          <Button size="xs" icon={RotateCw} onClick={() => plan.refetch()}>
                            Check again
                          </Button>
                        }
                      />
                    ) : !p ? (
                      <Loading />
                    ) : (
                      <Happens p={p} s={s} same={same} again={() => plan.refetch()} />
                    )}
                  </>
                )}
              </div>
            </Pages>
          </div>
        </div>
      )}
    </Sheet>
  );
}

/** How many machines can take part: the server says it for a single Postgres, and for a group it is counted here. */
function useMachines(s: HaState | undefined): number {
  const nodes = usePlacementOptions().data?.nodes;
  if (s?.offer) return s.offer.machines;
  const used = new Set([...(s?.members ?? []), ...(s?.voters ?? [])].map((x) => x.node)).size;
  return nodes?.filter((n) => n.usable).length || Math.max(1, used);
}

const Title = ({ children, sub }: { children: ReactNode; sub: string }) => (
  <div>
    <h3 data-ha-title tabIndex={-1} className="k-no-ring font-display text-xl leading-7 text-balance text-fg outline-none">
      {children}
    </h3>
    <p className="mt-0.5 min-h-5 text-[13px] text-pretty text-fg-muted">{settingNode(sub)}</p>
  </div>
);

const Loading = () => (
  <div className="flex flex-col gap-3" aria-busy aria-label="Looking at the machines and the database">
    <Skeleton className="h-16 w-full rounded-md" />
    <Skeleton className="h-24 w-full rounded-md" />
    <Skeleton className="h-4 w-3/4" />
    <Skeleton className="h-4 w-2/3" />
  </div>
);

function Happens({ p, s, same, again }: { p: HaPlan; s: HaState; same: boolean; again(): Promise<unknown> }) {
  const copies = p.members.slice(1).map((m) => m.nodeName);
  return (
    <>
      {same && <p className="text-xs text-pretty text-fg-muted">It is arranged like that already, so there is nothing to do. Change the number of copies or how writes wait, or add a machine first.</p>}
      {p.findings.length > 0 && (
        <div className="flex flex-col gap-2">
          <ul aria-label="What the check found" className="flex flex-col gap-2">
            {[...p.findings]
              .sort((a, c) => Number(c.blocks) - Number(a.blocks))
              .map((f) => (
                <li key={f.code + f.what + f.why}>
                  <Finding f={f} />
                </li>
              ))}
          </ul>
          <div className="flex items-center justify-between gap-2">
            <Button size="sm" variant="ghost" icon={RotateCw} className="-ml-2.5" onClick={again}>
              Check again
            </Button>
            <TroubleLink />
          </div>
        </div>
      )}
      <Machines p={p} />
      <ul className="flex flex-col gap-2.5">
        {!s.group && <Fact icon={Archive}>A backup is made first.</Fact>}
        {p.restarts && <Fact icon={Clock}>{s.group ? "Every member restarts once with new voters. Writes stop for about ten seconds." : "Writes stop for about ten seconds, while it restarts as the primary. Open connections end then."}</Fact>}
        {p.sizeBytes > 0 && copies.length > 0 && <Fact icon={HardDrive}>{`${size(p.sizeBytes)} are copied to ${list(copies)} after that, while it works.`}</Fact>}
        {!s.group && <Fact icon={Undo2}>You can go back to a single Postgres later. Availability says until when. If something does not work before the copying starts, the single one starts again by itself.</Fact>}
      </ul>
    </>
  );
}

const Fact = ({ icon: Icon, children }: { icon: LucideIcon; children: ReactNode }) => (
  <li className="flex gap-2.5 text-[13px] text-pretty text-fg-muted">
    <Icon size={15} aria-hidden className="mt-0.5 shrink-0 text-fg-subtle" />
    <span className="min-w-0">{children}</span>
  </li>
);

/** The machines and what each gets, one row per machine. */
function Machines({ p }: { p: HaPlan }) {
  const rows = new Map<string, { name: string; region?: string; gets: string[] }>();
  const add = (x: HaPlan["members"][number], what: string) => {
    const r = rows.get(x.node) ?? { name: x.nodeName || "This server", region: x.region, gets: [] };
    if (!r.gets.includes(what)) r.gets.push(what);
    rows.set(x.node, r);
  };
  p.members.forEach((m, i) => add(m, i ? "Copy" : "Primary"));
  p.voters.forEach((v) => add(v, "Vote"));
  return (
    <ul aria-label="The machines" className="flex flex-col rounded-md px-3 shadow-[0_0_0_1px_var(--color-line)]">
      {[...rows].map(([node, r]) => (
        <li key={node} className="flex h-10 items-center gap-2 not-first:border-t not-first:border-line/60">
          <span className="min-w-0 truncate text-[13px] text-fg">{r.name}</span>
          {r.region && <span className="shrink-0 text-2xs text-fg-subtle">{r.region}</span>}
          <span className="ml-auto flex shrink-0 gap-1">
            {r.gets.map((g) => (
              <span key={g} className={cn("rounded-full px-2 text-2xs leading-5 font-medium", g === "Primary" ? "bg-accent/12 text-accent" : "bg-tint/[0.07] text-fg-muted")}>
                {g}
              </span>
            ))}
          </span>
        </li>
      ))}
    </ul>
  );
}

function Finding({ f }: { f: HaPlan["findings"][number] }) {
  const Icon = f.blocks ? Ban : AlertTriangle;
  return (
    <div
      className={cn(
        "flex items-start gap-2 rounded-md p-2.5 text-xs",
        f.blocks ? "bg-crashed/8 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_30%,transparent)]" : "bg-warning/8 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_30%,transparent)]",
      )}
    >
      <Icon size={14} className={cn("mt-0.5 shrink-0", f.blocks ? "text-crashed" : "text-warning")} aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="font-medium text-fg">
          <span className="sr-only">{f.blocks ? "In the way: " : "Good to know: "}</span>
          {f.what}
        </p>
        <p className="mt-0.5 text-pretty text-fg-muted">{settingNode(f.why)}</p>
        {f.fix && (
          <p className="mt-1.5 break-words text-pretty text-fg select-text">
            <span className="text-fg-subtle">Fix: </span>
            {settingNode(f.fix)}
          </p>
        )}
      </div>
      {f.fix && <CopyButton text={f.fix} what="the fix" className="-mt-1 -mr-1" />}
    </div>
  );
}
