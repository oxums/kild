// A service's (or the environment's) share links: host and note, visitors
// n/m, a live countdown in a fixed-width tabular column (so the row never
// moves as digits change), Copy, Extend (presets) and Revoke (confirmed).
// One environment query feeds every list; share.updated refreshes it.
// Every action is a button and also in the row's context menu.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Ban, Copy, ExternalLink, Hourglass, KeyRound, Link2, Plus, Share2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copyText, CopyButton } from "@/panel/CopyButton";
import { errorText } from "@/panel/ops";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { accessApi, accessKey, useAccessLive, useDurationSetting, usePresetSetting, type ShareView } from "./api";
import { countdown, DEFAULT_LIFETIMES, durationWords, extendBlocked, usesLabel, type Preset } from "./logic";
import { openShare } from "./share-store";

/** The current time, ticking once a second while mounted (one timer per list). */
function useNow(ms = 1000) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms]);
  return now;
}

export function useShares(envId: string) {
  useAccessLive(envId);
  return useQuery({ queryKey: accessKey.shares(envId), queryFn: () => accessApi.shares(envId), enabled: !!envId });
}

export function SharesList({ envId, resourceId, canShare = true }: { envId: string; resourceId?: string; canShare?: boolean }) {
  const q = useShares(envId);
  const now = useNow();
  const max = useDurationSetting("share.max_lifetime", 7 * 86_400);
  const presets = usePresetSetting("ui.share.lifetime_presets", DEFAULT_LIFETIMES);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const list = (q.data ?? []).filter((l) => !resourceId || l.resourceId === resourceId);

  return (
    <section aria-labelledby="shares-h" className="flex flex-col gap-2">
      <header className="flex items-center justify-between gap-3">
        <div>
          <h3 id="shares-h" className="text-sm font-semibold">
            Share links
          </h3>
          <p className="text-xs text-fg-muted">Temporary links anyone can open, without signing in.</p>
        </div>
        {resourceId && (
          <Button size="sm" icon={Plus} disabled={!canShare} onClick={() => openShare({ envId, resourceId })}>
            Share…
          </Button>
        )}
      </header>
      {q.isPending ? (
        <Skeleton className="h-11 w-full rounded-sm" />
      ) : q.isError ? (
        <p role="alert" className="rounded-md bg-danger/10 px-2.5 py-2 text-xs text-danger">
          Couldn't load the share links: {errorText(q.error)}
        </p>
      ) : list.length === 0 ? (
        <div className="flex h-11 items-center gap-2 rounded-sm px-3 text-xs text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">
          <Share2 size={13} aria-hidden />
          No share links yet.{resourceId ? " Share… makes one that expires by itself." : ""}
        </div>
      ) : (
        <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {list.map((l) => (
              <motion.li
                key={l.id}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
              >
                <ShareRow link={l} now={now} max={max} presets={presets} envId={envId} showService={!resourceId} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
    </section>
  );
}

function ShareRow({ link: l, now, max, presets, envId, showService }: { link: ShareView; now: number; max: number; presets: Preset[]; envId: string; showService: boolean }) {
  const qc = useQueryClient();
  const left = Date.parse(l.expiresAt) - now;
  const usedUp = !!l.maxUses && l.uses >= l.maxUses;
  const dead = !l.live || left <= 0;
  const state = left <= 0 ? "Expired" : usedUp ? "Used up" : countdown(left);

  const put = (n: ShareView) => qc.setQueryData<ShareView[]>(accessKey.shares(envId), (list) => list?.map((x) => (x.id === n.id ? { ...x, ...n } : x)));
  const extend = async (by: number) => {
    try {
      put(await accessApi.extend(l.id, by, l.version));
      toast({ tone: "success", title: `Extended by ${durationWords(by)}`, description: l.host });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't extend the link", description: errorText(e) });
      void qc.invalidateQueries({ queryKey: accessKey.shares(envId) });
    }
  };
  const revoke = async () => {
    if (!(await confirm({ title: "Revoke this link?", body: `${l.host} stops working for everyone at once, including visitors who already opened it.`, confirmLabel: "Revoke", danger: true }))) return;
    try {
      await accessApi.revoke(l.id, l.version);
      qc.setQueryData<ShareView[]>(accessKey.shares(envId), (list) => list?.filter((x) => x.id !== l.id));
      toast({ tone: "success", title: "Link revoked", description: l.host });
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't revoke the link", description: errorText(e) });
      void qc.invalidateQueries({ queryKey: accessKey.shares(envId) });
    }
  };
  const extendItems: MenuEntry[] = presets.map((p) => ({
    kind: "item",
    label: `+ ${durationWords(p.seconds)}`,
    disabled: extendBlocked(l.expiresAt, p.seconds, max, now),
    onSelect: () => void extend(p.seconds),
  }));
  const menu: MenuEntry[] = [
    { kind: "item", label: "Copy link", icon: Copy, onSelect: () => void copyText(l.url, "share link").then((ok) => ok && toast({ title: "Link copied", tone: "success", duration: 1800 })) },
    { kind: "item", label: "Open", icon: ExternalLink, disabled: dead ? "The link no longer works" : false, onSelect: () => window.open(l.url, "_blank", "noreferrer") },
    { kind: "submenu", label: "Extend", icon: Hourglass, items: extendItems },
    { kind: "separator" },
    { kind: "item", label: "Revoke…", icon: Ban, danger: true, onSelect: () => void revoke() },
  ];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the row's buttons
    <div className={cn("group/row flex h-11 items-center gap-2 pr-1.5 pl-3 transition-opacity", dead && "opacity-60")} onContextMenu={(e) => openContextMenu(e, menu)}>
      <Link2 size={13} className="shrink-0 text-fg-subtle" aria-hidden />
      <div className="flex min-w-0 flex-1 flex-col">
        <span className="truncate font-mono text-xs text-fg" title={l.url}>
          {l.host}
        </span>
        <span className="truncate text-2xs text-fg-subtle">
          {[showService && l.service, l.port ? `port ${l.port}` : null, l.note].filter(Boolean).join(" · ") || "No note"}
        </span>
      </div>
      {!l.serving && !dead && (
        <Tip content="Not serving: the service has no running deployment on its router, so the link answers with an error. Deploy it from the Deployments tab.">
          <span className="inline-flex shrink-0 items-center gap-1 rounded-full bg-warning/12 px-1.5 py-0.5 text-2xs text-warning">
            <TriangleAlert size={11} aria-hidden />
            Not serving
          </span>
        </Tip>
      )}
      {l.hasPassword && (
        <Tip content="Visitors type a password">
          <KeyRound size={12} className="shrink-0 text-fg-subtle" aria-label="Password" />
        </Tip>
      )}
      <Tip content={l.maxUses ? `${l.uses} of ${l.maxUses} visitors` : `${l.uses} ${l.uses === 1 ? "visitor" : "visitors"}, no limit`}>
        <span className="w-[5ch] shrink-0 text-right font-mono text-2xs text-fg-muted tabular-nums">{usesLabel(l.uses, l.maxUses)}</span>
      </Tip>
      <Tip content={`Until ${new Date(l.expiresAt).toLocaleString()}`}>
        <span className={cn("w-[8ch] shrink-0 text-right font-mono text-xs tabular-nums", dead ? "text-fg-subtle" : left < 5 * 60_000 ? "text-warning" : "text-fg")}>{state}</span>
      </Tip>
      <CopyButton text={l.url} what="share link" />
      <DropdownMenu align="end" entries={extendItems} trigger={<IconButton size="icon-sm" label="Extend" icon={Hourglass} />} />
      <IconButton size="icon-sm" label="Revoke…" icon={Ban} onClick={revoke} className="hover:not-disabled:text-danger" />
    </div>
  );
}
