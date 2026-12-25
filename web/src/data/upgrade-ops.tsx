// What the upgrade sheet, the card, the menus and the palette do, and the live
// state they share. An action that is refused opens the sheet and says why
// there, wherever it came from.
import { queryOptions, useQuery } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { queryClient } from "@/app/queryClient";
import { DocsLink } from "@/forms/widgets/common";
import type { Event } from "@/gen/kild/live/v1/live_pb";
import { bytes } from "@/lib/format";
import { parseJsonBytes } from "@/live/frames";
import { useLiveStatus, useTopic } from "@/live/LiveProvider";
import { ensureAllDefs, resolvedSetting, useResolvedSetting, useSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { dk } from "./queries";
import { getUpgradeUi, openUpgrade, setUpgradeUi } from "./store";
import { fromName, isBusy, keeperOf, leftWords, losesData, lossText, newestRun, rangeWords, sidesOf, span, toName, upgradeApi, type UpgradeInput, type UpgradeMethod, type UpgradePlan, type UpgradeRun, type UpgradeState, type Written } from "./upgrade-logic";

/** The guide's troubleshooting section, left of a problem's buttons. */
export const UpgradeHelp = ({ className = "mr-auto self-center pl-[22px]" }: { className?: string }) => (
  <span className={className}>
    <DocsLink href="../site/src/content/docs/guides/upgrade-postgres.mdx#troubleshooting" className="text-xs">
      Troubleshooting
    </DocsLink>
  </span>
);

export interface Target {
  envId: string;
  id: string;
}

const FRESH = 30_000;
export const upgradeQuery = (id: string) => queryOptions({ queryKey: dk.upgrade(id), queryFn: () => upgradeApi.state(id), staleTime: FRESH, retry: false });
export const cachedUpgrade = (id: string) => queryClient.getQueryData<UpgradeState>(dk.upgrade(id));

/** For menus, which nothing keeps live: reads the state again unless that was just done. Resolves once it is worth drawing the menu again. */
export function freshenUpgrade(id: string): Promise<void> | null {
  const q = queryClient.getQueryState(dk.upgrade(id));
  if (q?.fetchStatus === "fetching" || Date.now() - Math.max(q?.dataUpdatedAt ?? 0, q?.errorUpdatedAt ?? 0) < FRESH) return null;
  return queryClient.prefetchQuery({ ...upgradeQuery(id), staleTime: 0 });
}

const readAgain = (id: string) => queryClient.invalidateQueries({ queryKey: dk.upgrade(id), exact: true });

/** One restore.* event: rehearsals and upgrades are restore records of purpose "upgrade". */
export function applyUpgradeEvent(id: string, ev: Event) {
  if ((ev.kind !== "restore.created" && ev.kind !== "restore.updated") || ev.payload.case !== "json") return;
  const r = parseJsonBytes<{ purpose?: string; targetResourceId?: string; state?: string }>(ev.payload.value);
  if (r.purpose !== "upgrade" || r.targetResourceId !== id) return;
  // Swapped: another image runs now, so everything known of the database is old.
  if (r.state === "swapped") void queryClient.invalidateQueries({ queryKey: dk.all(id) });
  else void readAgain(id);
}

/** Where a database stands with its upgrades, live while mounted. */
export function useUpgrade({ envId, id }: Target, enabled = true) {
  const status = useLiveStatus();
  const every = useSetting("ui.backups.poll_interval");
  const was = useRef(status);
  useEffect(() => {
    // Events of the time without a socket may be lost.
    if (enabled && status === "open" && was.current !== "open" && was.current !== "connecting") void readAgain(id);
    was.current = status;
  }, [status, enabled, id]);
  useTopic(enabled ? `env.${envId}` : null, (ev) => applyUpgradeEvent(id, ev));
  return useQuery({ ...upgradeQuery(id), enabled, refetchInterval: (q) => (status !== "open" && isBusy(q.state.data) ? every : false) });
}

/** The setting pgupgrade.enabled. Off: nothing new starts, and going back still works. */
export function useUpgradesOn(): boolean {
  useEffect(() => void ensureAllDefs(), []);
  return useResolvedSetting("pgupgrade.enabled")?.value !== false;
}
export const upgradesOn = () => resolvedSetting("pgupgrade.enabled")?.value !== false;

/** Opens the sheet with the server's answer on the way: what was cached may be old. */
export function showUpgrade(t: Target, image?: string) {
  openUpgrade(t.envId, t.id, image);
  void readAgain(t.id);
}

function refused(t: Target, problem: unknown) {
  if (getUpgradeUi().open?.id !== t.id) openUpgrade(t.envId, t.id);
  setUpgradeUi({ problem });
  void readAgain(t.id);
}

/** Sends an action and puts its answer in the cache. False when it was refused: the sheet says why. */
export async function act(t: Target, input: UpgradeInput): Promise<boolean> {
  setUpgradeUi({ problem: null });
  try {
    const { state } = await upgradeApi.act(t.id, input);
    await queryClient.cancelQueries({ queryKey: dk.upgrade(t.id), exact: true }); // one on its way could be older
    queryClient.setQueryData(dk.upgrade(t.id), state);
    return true;
  } catch (err) {
    refused(t, err);
    return false;
  }
}

/** The real thing, after a typed confirmation that says what it costs. */
export async function upgradeNow(t: Target, s: UpgradeState, rehearsal: UpgradeRun) {
  const to = toName(rehearsal);
  const ok = await confirm({
    title: `Upgrade ${s.name} to ${to}?`,
    body: (
      <div className="flex flex-col gap-2">
        <p>
          Writes to {s.name} stop for about <b className="font-medium text-fg">{rangeWords(rehearsal.estimateMs, rehearsal.estimateMaxMs)}</b>, and open connections drop: apps have to connect again.
        </p>
        <p>
          You can go back to {fromName(rehearsal)} for {leftWords(new Date(s.revertWindowMs).toISOString(), 0)}. What is written after the upgrade would be missing then.
        </p>
      </div>
    ),
    confirmLabel: `Upgrade to ${to}`,
    danger: true,
    typeToConfirm: s.name,
  });
  if (ok) await act(t, { action: "run", confirm: s.name });
}

/** The same without a rehearsal: what nobody knows then comes first. */
export async function upgradeUnrehearsed(t: Target, s: UpgradeState, plan: UpgradePlan, method?: UpgradeMethod) {
  const from = `Postgres ${plan.fromMajor}`;
  const to = plan.toMajor ? `Postgres ${plan.toMajor}` : plan.image;
  const ok = await confirm({
    title: `Upgrade ${s.name} without a rehearsal?`,
    body: (
      <div className="flex flex-col gap-2">
        <p>Nobody knows then:</p>
        <ul className="flex list-disc flex-col gap-1 pl-4">
          <li>
            <b className="font-medium text-fg">how long writes stop.</b> {bytes(plan.sizeBytes)} are copied, upgraded and compared while the database is stopped and apps can't reach it.
          </li>
          <li>
            <b className="font-medium text-fg">whether it works.</b> Extensions or data that {to} refuses show only while it is stopped.
          </li>
        </ul>
        <p>
          If it fails, or takes longer than {span(plan.skipLimitMs)}, {from} starts again with all its data. A rehearsal finds both out while the database runs.
        </p>
      </div>
    ),
    confirmLabel: "Upgrade without a rehearsal",
    danger: true,
    typeToConfirm: s.name,
  });
  return ok && (await act(t, { action: "run", image: plan.image, method, skipRehearsal: true, confirm: s.name }));
}

function SaveFirst({ version, onChange }: { version: string; onChange(on: boolean): void }) {
  const [on, setOn] = useState(true);
  return (
    <label htmlFor="upgrade-save-first" className="flex items-start gap-3 rounded-md bg-surface-2 p-2.5">
      <span className="min-w-0 flex-1">
        <span className="block text-xs font-medium text-fg">Save a backup first</span>
        <span className="block text-2xs text-pretty text-fg-subtle">Of the data as it is now. It comes from Postgres {version}, so some of it may need changes to load into an older version.</span>
      </span>
      <Switch
        id="upgrade-save-first"
        aria-label="Save a backup first"
        checked={on}
        onCheckedChange={(v) => {
          setOn(v);
          onChange(v);
        }}
      />
    </label>
  );
}

async function confirmBack(t: Target, s: UpgradeState, run: UpgradeRun, writes: Written | null) {
  const loses = losesData(writes);
  let saveFirst = loses;
  const ok = await confirm({
    title: `Go back to ${fromName(run)}?`,
    body: (
      <div className="flex flex-col gap-2.5">
        <p className={loses ? "font-medium text-fg" : undefined}>{lossText(writes, toName(run))}</p>
        <p>Writes stop while {fromName(run)} starts on its own data, and open connections drop.</p>
        {loses && <SaveFirst version={toName(run)} onChange={(v) => (saveFirst = v)} />}
      </div>
    ),
    confirmLabel: `Go back to ${fromName(run)}`,
    danger: true,
    typeToConfirm: loses ? s.name : undefined,
  });
  if (!ok) return;
  if (getUpgradeUi().open?.id !== t.id) openUpgrade(t.envId, t.id);
  await act(t, { action: "revert", confirm: s.name, saveFirst: saveFirst || undefined });
}

/** Asks the database what would be lost, then the person. Resolves once the question is open. */
export async function goBack(t: Target) {
  let s: UpgradeState;
  try {
    s = await upgradeApi.state(t.id, true);
  } catch (err) {
    return refused(t, err);
  }
  queryClient.setQueryData(dk.upgrade(t.id), s);
  if (!s.run?.canRevert) return refused(t, new ApiError(422, "There is no way back any more", "The volume with the old version's data was deleted, or its time was over. Restore a backup from before the upgrade: open Backups.", "no_way_back"));
  void confirmBack(t, s, s.run, s.writes);
}

export const keepLabel = (r: UpgradeRun) => `Keep ${sidesOf(r).runs} and free ${r.sizeBytes ? bytes(r.sizeBytes) : "the space"}…`;

/** Gives up the way back for its disk space. */
export async function keepVersion(t: Target) {
  const s = cachedUpgrade(t.id);
  const r = keeperOf(s);
  if (!s || !r) return;
  const { runs, kept } = sidesOf(r);
  const ok = await confirm({
    title: `Keep ${runs} and delete the data of ${kept}?`,
    body: `The volume with ${kept}'s data is deleted now${r.sizeBytes ? `, about ${bytes(r.sizeBytes)}` : ""}. After that there is no way back to it. ${s.name} keeps running on ${runs}.`,
    confirmLabel: "Delete it",
    danger: true,
    typeToConfirm: s.name,
  });
  if (ok && (await act(t, { action: "keep", confirm: s.name }))) toast({ title: `${s.name} stays on ${runs}`, description: `The volume with ${kept}'s data is deleted.`, tone: "success" });
}

/** A rehearsal just ends; stopping the real thing first asks. */
export async function stopUpgrade(t: Target, s: UpgradeState) {
  const n = newestRun(s);
  if (n && n.mode !== "rehearsal") {
    const ok = await confirm({
      title: n.mode === "run" ? "Stop the upgrade?" : "Stop going back?",
      body: `${fromName(n)} starts again with all its data, and takes writes as soon as it runs. Nothing is lost.`,
      confirmLabel: "Stop it",
      danger: true,
    });
    if (!ok) return;
  }
  await act(t, { action: "stop" });
}
