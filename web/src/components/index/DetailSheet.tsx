// One component of the index with everything there is to read, over the list:
// its button, the readme (plain text), what the version asks for, every
// version, and the facts beside them. "More" has the card's context menu.
import { AnimatePresence, motion } from "motion/react";
import { Package, PackageX } from "lucide-react";
import { useState, type ReactNode } from "react";
import { componentIndexRoute } from "@/app/router";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { MoreButton } from "@/nodes/parts";
import { CopyButton } from "@/panel/CopyButton";
import { ApiError } from "@/api/api";
import { Button } from "@/ui/button";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { Skeleton } from "@/ui/skeleton";
import { Tabs } from "@/ui/tabs";
import { Tip, Truncated } from "@/ui/tooltip";
import type { IndexDetail, IndexItem, IndexList, IndexVersionView } from "./api";
import { sandboxOf } from "../sandbox";
import { SandboxChip } from "../SandboxChip";
import { InstallButton } from "./InstallButton";
import { absence, asksMore, buttonState, day, installCommand, isMine, kindName, LEAVES_SANDBOX, running, safeUrl, sentence, size, statusOf } from "./logic";
import { itemMenu, type PageActions } from "./ops";
import { Declared, ItemIcon, ItemTier, Note, OutLink, Permissions, RevokedBanner, toneText, useLast } from "./parts";
import { useIndexDetail } from "./queries";

type Tab = "readme" | "permissions" | "versions";
const TABS: { value: Tab; label: string }[] = [
  { value: "readme", label: "Readme" },
  { value: "permissions", label: "Permissions" },
  { value: "versions", label: "Versions" },
];

export function DetailSheet({ id, index, list, page, onClose }: { id?: string; index?: string; list?: IndexList; page: PageActions; onClose(): void }) {
  const shown = useLast(id ? `${id} ${index ?? ""}` : undefined);
  const [shownId, shownIndex] = shown?.split(" ") ?? [];
  const q = useIndexDetail(shownId, shownIndex || undefined);
  // The card's data stands in until the rest is there, so the sheet opens full.
  const from = list?.items.filter((i) => i.id === shownId && (!shownIndex || i.index === shownIndex));
  const item: IndexItem | undefined = q.data ?? (from?.length === 1 ? from[0] : undefined);
  const which = q.error instanceof ApiError && q.error.code === "which_index" ? from : undefined;
  return (
    <Sheet
      open={!!id}
      onOpenChange={(o) => !o && onClose()}
      className="w-[min(820px,calc(100vw-16px))]"
      title={
        item ? (
          <span className="flex items-center gap-4 pt-1">
            <ItemIcon item={item} size={64} />
            <span className="flex min-w-0 flex-1 flex-col gap-0.5">
              <Truncated className="text-xl leading-7">{item.name}</Truncated>
              <span className="flex items-center gap-1.5 font-sans text-xs text-fg-muted">
                <Truncated>by {item.publisher}</Truncated>
                <ItemTier item={item} />
                <SandboxChip sandbox={sandboxOf(item.latest)} />
              </span>
            </span>
          </span>
        ) : (
          // As high as the real one, so the rest does not jump when it comes.
          <span className="flex h-[68px] items-center gap-4 pt-1">
            <span className="grid size-16 shrink-0 place-items-center rounded-[8px] bg-surface-2 text-fg-subtle shadow-[0_0_0_1px_var(--color-line)]">
              <Package size={28} strokeWidth={1.6} aria-hidden />
            </span>
            <span className="min-w-0 truncate text-xl leading-7">{shownId}</span>
          </span>
        )
      }
      footer={
        item && (
          <>
            <MoreButton n={item} entries={itemMenu(item, page, true)} />
            <Button size="sm" variant="ghost" onClick={onClose}>
              Close
            </Button>
          </>
        )
      }
    >
      {item ? (
        <Detail key={`${item.id} ${item.index}`} item={item} detail={q.data} error={q.error} retry={() => q.refetch()} list={list} page={page} />
      ) : which?.length ? (
        <EmptyState
          icon={PackageX}
          title={`${shownId} is in more than one index`}
          body="They may be two different programs. Say which one you mean."
          action={
            <span className="flex flex-wrap justify-center gap-1.5">
              {which.map((i) => (
                <Button key={i.index} size="sm" onClick={() => page.open(i)}>
                  {i.index}
                </Button>
              ))}
            </span>
          }
        />
      ) : q.isError ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <DetailSkeleton />
      )}
    </Sheet>
  );
}

const DetailSkeleton = () => (
  <div className="flex flex-col gap-3">
    {Array.from({ length: 9 }, (_, i) => (
      <Skeleton key={i} className={cn("h-3.5", i % 3 === 2 && "w-2/3")} />
    ))}
  </div>
);

function Detail({ item: i, detail, error, retry, list, page }: { item: IndexItem; detail?: IndexDetail; error: unknown; retry(): unknown; list?: IndexList; page: PageActions }) {
  const asked = componentIndexRoute.useSearch().tab;
  const go = componentIndexRoute.useNavigate();
  const [first] = useState<Tab>(asksMore(i) ? "permissions" : "readme"); // it stays, also once the update that asks for more is in
  const tab: Tab = TABS.find((t) => t.value === asked)?.value ?? first;
  const setTab = (t: Tab) => void go({ search: (s) => ({ ...s, tab: t }), replace: true });
  const now = useNow();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const status = statusOf(i);
  const s = buttonState(i);
  const failed = i.installed?.failed;
  const v = i.latest;
  return (
    <div className="flex flex-col gap-3">
      <div className="flex items-start gap-4">
        <p className="min-w-0 flex-1 text-[13px] text-pretty break-words text-fg-muted">{i.summary}</p>
        <div className="flex w-40 shrink-0 flex-col items-end gap-1">
          <InstallButton item={i} page={page} />
          <Truncated className={cn("h-4 max-w-full text-2xs", toneText[status.tone])}>{status.text}</Truncated>
        </div>
      </div>
      <div className="flex flex-col gap-1.5 empty:hidden">
        <RevokedBanner item={i} onWay={page.install} />
        {s.kind === "blocked" && !isMine(i) && (
          <Note tone="info" title={i.builtin ? "Included in this Kild" : `It cannot be installed here${v?.blockedTag ? `: ${v.blockedTag.charAt(0).toLowerCase()}${v.blockedTag.slice(1)}` : ""}`}>
            {s.tip}
          </Note>
        )}
        {s.kind === "retry" && (
          <Note tone="danger" title={i.operation?.from ? `The update to ${i.operation.version} did not work` : "It did not install"}>
            {s.tip}
          </Note>
        )}
        {s.kind !== "retry" && failed && !running(i.operation) && (
          <Note tone="warning" title={`${failed.version} did not work on ${day(failed.at, now)}, so Kild went back to ${i.installed!.version}`}>
            {sentence(failed.error)}
          </Note>
        )}
        {isMine(i) && i.installed?.error && !running(i.operation) && (
          <Note tone="danger" title="It is installed, but not loaded">
            {i.installed.error}
          </Note>
        )}
        {i.keyChanged && (
          <Note tone="warning" title={`${i.publisher} signs with another key now`}>
            {`The old key did not sign the change, so only the index vouches that it is still the same publisher. It says: “${i.keyChanged}”`}
          </Note>
        )}
        {i.notKild && (
          <Note tone="warning" title="This is not from Kild">
            {`Its name or its publisher's sounds as if it were. It is by “${i.publisher}”, from the index ${i.index}. Kild's own components are built in or come from Kild's own index.`}
          </Note>
        )}
        {i.lookalike && (
          <Note tone="warning" title={`Its name looks like ${i.lookalike}`}>
            {`This one is ${i.id}, by ${i.publisher}. Make sure it is the one you want.`}
          </Note>
        )}
        {i.gone && (
          <Note tone="info" title="No index lists it any more">
            {`It was installed from ${i.index} and goes on working. It gets no updates, and warnings only while Kild still reads that index. Look for a replacement when you can.`}
          </Note>
        )}
        {i.alsoIn.length > 0 && (
          <Note tone="info" title={`${i.id} is also in ${i.alsoIn.join(", ")}`}>
            {`This one is from ${i.index}. The same id in two indexes can be two different programs, so Kild never mixes them.`}
          </Note>
        )}
      </div>
      <div className="grid gap-x-6 gap-y-4 md:grid-cols-[minmax(0,1fr)_200px]">
        <div className="relative min-w-0">
          <Tabs value={tab} onChange={setTab} items={TABS} aria-label={`About ${i.name}`} />
          <AnimatePresence mode="popLayout" initial={false}>
            <motion.div
              key={tab}
              role="tabpanel"
              aria-label={TABS.find((t) => t.value === tab)!.label}
              initial={{ opacity: 0, y: reduce ? 0 : 4 }}
              animate={{ opacity: 1, y: 0 }}
              exit={{ opacity: 0, transition: { duration: 0.08 } }}
              transition={spring}
              className="min-h-80 pt-3"
            >
              {tab === "permissions" ? (
                <PermissionsTab item={i} v={v} list={list} />
              ) : !detail ? (
                error ? <Problem error={error} onRetry={retry} /> : <DetailSkeleton />
              ) : tab === "readme" ? (
                detail.readme ? (
                  <p className="text-[13px] leading-5 break-words whitespace-pre-wrap text-fg-muted select-text">{detail.readme}</p>
                ) : (
                  <p className="text-xs text-fg-subtle">Its publisher wrote no readme.{i.homepage ? " Its homepage may say more." : ""}</p>
                )
              ) : (
                <Versions item={i} versions={detail.versions} now={now} page={page} />
              )}
            </motion.div>
          </AnimatePresence>
        </div>
        <Facts item={i} v={v} now={now} at={list?.sources.find((x) => x.name === i.index)?.location} />
      </div>
    </div>
  );
}

function PermissionsTab({ item: i, v, list }: { item: IndexItem; v?: IndexVersionView; list?: IndexList }) {
  if (!v) return <p className="text-xs text-fg-subtle">No index lists it any more, so what it asks for is not known here.</p>;
  return (
    <div className="flex flex-col gap-2">
      <h3 className="text-xs font-medium text-fg-muted">
        {v.version} {v.permissions.length ? "will be able to:" : v.platforms.includes("wasm") ? "asks for nothing, so it reaches nothing on the network." : "asks for nothing beyond its own folder."}
      </h3>
      {v.permissions.length > 0 && <Permissions ps={v.permissions} publisher={i.publisher} />}
      {v.permissions.length > 0 && <p className="text-xs text-fg-muted">{absence(v.permissions)}</p>}
      <Declared list={list} v={v} />
    </div>
  );
}

function Tag({ tone, children }: { tone: "warning" | "live" | "danger" | "muted"; children: ReactNode }) {
  const look = { warning: "bg-warning/15 text-warning", live: "bg-live/12 text-live", danger: "bg-danger/12 text-danger", muted: "bg-tint/[0.06] text-fg-muted" };
  return <span className={cn("shrink-0 rounded-full px-1.5 text-2xs font-medium", look[tone])}>{children}</span>;
}

function Versions({ item: i, versions, now, page }: { item: IndexItem; versions: IndexVersionView[]; now: number; page: PageActions }) {
  if (!versions.length) return <p className="text-xs text-fg-subtle">No index lists a version of it.</p>;
  return (
    <ul className="flex flex-col">
      {versions.map((v) => {
        const why = v.blocked || (running(i.operation) && "Something is being installed right now. Wait for it to finish.");
        return (
          <li key={v.version} className="flex items-start gap-3 py-2.5 not-first:border-t not-first:border-line">
            <div className="min-w-0 flex-1">
              <div className="flex min-h-6 flex-wrap items-center gap-1.5">
                <span className="text-[13px] font-medium text-fg tabular">{v.version}</span>
                <span className="text-2xs text-fg-subtle">{day(v.published, now)}</span>
                {v.installed && <Tag tone="live">Installed</Tag>}
                {v.revoked && <Tag tone="danger">Withdrawn</Tag>}
                {!v.installed && v.newPermissions.length > 0 && <Tag tone="warning">{v.newPermissions.some((p) => p.name === LEAVES_SANDBOX) ? "Leaves the sandbox" : "New permission"}</Tag>}
                {v.stability && v.stability !== "stable" && <Tag tone="muted">{v.stability}</Tag>}
              </div>
              {v.revoked && <p className="text-xs text-pretty break-words text-danger">{sentence(v.revoked.reason)}</p>}
              <p className="text-xs text-pretty break-words whitespace-pre-line text-fg-muted select-text">{v.changes || "Its publisher does not say what changed."}</p>
              {v.blocked && !v.revoked && !i.builtin && <p className="mt-0.5 text-2xs text-pretty break-words text-fg-subtle">{v.blocked}</p>}
            </div>
            {!v.installed && !i.builtin && (
              <Tip content={<span className="max-w-64 text-pretty">{why || "See what it asks for, then install"}</span>}>
                <Button size="xs" aria-disabled={!!why || undefined} aria-label={`Install ${i.name} ${v.version}`} className="aria-disabled:cursor-not-allowed aria-disabled:opacity-45" onClick={() => void (why || page.install(i, v.version))}>
                  Install this version
                </Button>
              </Tip>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function Facts({ item: i, v, now, at: location }: { item: IndexItem; v?: IndexVersionView; now: number; /** Of its index. */ at?: string }) {
  const at = isMine(i) ? i.installed : undefined;
  const command = installCommand(i.id);
  const rows: [string, ReactNode][] = [
    ["Version", at ? `${at.version}${at.pinned ? ", pinned" : ""}${i.update ? ` (${v!.version} is out)` : ""}` : v?.version],
    ["Newest", i.newestVersion && `${i.newestVersion}, see Versions`],
    ["Updated", v && day(v.published, now)],
    ["Size", size(v?.size)],
    ["Kind", kindName(i)],
    ["Works with", v && [v.minKild && `Kild ${v.minKild} or newer`, v.platforms.includes("wasm") ? "any platform" : v.platforms.join(", ")].filter(Boolean).join("; ")],
    ["From", i.official ? `${i.index} (Kild's index)` : [i.index, location].filter(Boolean).join(", ")],
    ["Licence", i.license],
    ["Replaces", i.replaces && `${sentence(i.replaces)} Yours keeps running until you switch.`],
    ["Publisher's site", safeUrl(i.publisherUrl) && <OutLink href={i.publisherUrl} />],
    ["Homepage", safeUrl(i.homepage) && <OutLink href={i.homepage} />],
    ["Source", safeUrl(i.source) && <OutLink href={i.source} />],
  ];
  return (
    <dl className="flex flex-col gap-2.5 text-xs">
      {rows.map(
        ([k, val]) =>
          val && (
            <div key={k}>
              <dt className="text-2xs text-fg-subtle">{k}</dt>
              <dd className="break-words text-pretty text-fg">{val}</dd>
            </div>
          ),
      )}
      {[
        ["Id", i.id, "the id"],
        ["Install from a terminal", command, "the command"],
      ].map(([k, text, what]) => (
        <div key={k} className={cn(k !== "Id" && (i.builtin || i.gone) && "hidden")}>
          <dt className="text-2xs text-fg-subtle">{k}</dt>
          <dd className="flex items-center gap-1 text-fg">
            <Truncated className="min-w-0 font-mono text-2xs">{text}</Truncated>
            <CopyButton text={text!} what={what!} />
          </dd>
        </div>
      ))}
    </dl>
  );
}
