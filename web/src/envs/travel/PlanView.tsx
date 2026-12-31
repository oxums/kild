// What going back to a moment does, before anything happens (Neon: look before
// restoring). First what is in the way, each with its way out as a button; then
// everything that has data, with the moment its data is really of, which is what
// people miss elsewhere (station.railway.com/feedback, "PITR restore"); then what
// only follows, in one line, and the settings that changed since.
import { useQuery } from "@tanstack/react-query";
import { Clock3, MoreHorizontal } from "lucide-react";
import type { MouseEvent, ReactElement, ReactNode } from "react";
import { envQuery } from "@/api/queries";
import type { Icon } from "@/api/types";
import { offsetText, shortStamp, since, skippedEdges, stamp, toWall, instantsOf } from "@/backups/pitr/time";
import { localZone } from "@/gates/time";
import { cn } from "@/lib/cn";
import { bytes } from "@/lib/format";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Disclosure } from "@/ui/disclosure";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { lifeApi, lifeKeys } from "../life/api";
import { Unread } from "../life/parts";
import { DiffRow } from "../parts";
import type { Plan, Point, Row, What } from "./api";
import { lacks, names, obstacles, pointBytes, pointName, rowDetail, rowText, sortRows, type Tone } from "./logic";
import { leaveAsIs, rowMenu, type Go } from "./ops";
import { useServerTime } from "./queries";

const toneText: Record<Tone, string> = { ok: "text-fg-muted", plain: "text-fg-subtle", warn: "text-warning", danger: "text-danger" };
const ms = (iso: string) => Date.parse(iso);

/** The title of what is chosen: a moment, a run. warn: what to know before one relies on it. */
export function Head({ icon: I = Clock3, title, children, more, warn }: { icon?: typeof Clock3; title: ReactNode; children?: ReactNode; more?: ReactNode; warn?: string }) {
  return (
    <div className="flex min-h-13 items-start gap-3 rounded-md bg-surface-2/60 px-3 py-2">
      <I size={18} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
      <div className="min-w-0 flex-1">
        <p className="truncate text-fg tabular">{title}</p>
        <p className="text-2xs text-pretty text-fg-subtle tabular">{children}</p>
        {warn && <p className="mt-0.5 text-2xs text-pretty text-warning">{warn}</p>}
      </div>
      {more}
    </div>
  );
}

/** Around a button that is disabled: why, on hover and for screen readers. say: what to tell while it works. */
export function Why({ no, say, children }: { no: string | false | undefined; say?: string; children: ReactElement }) {
  if (!no) return say ? <Tip content={say}>{children}</Tip> : children;
  return (
    <Tip content={no}>
      <span className="inline-flex shrink-0">
        {children}
        <span className="sr-only">{no}</span>
      </span>
    </Tip>
  );
}

/** The same as text before the buttons, on a phone below them: what this person lacks (no), and the rest only where nothing can be hovered. */
export const WhyLine = ({ no, rest }: { no: string | false; rest?: string | false }) =>
  no || rest ? (
    <p aria-hidden className={cn("min-w-0 text-right text-2xs text-pretty text-fg-subtle max-sm:order-last max-sm:basis-full sm:flex-1", !no && "hidden [@media(hover:none)]:block")}>
      {no || rest}
    </p>
  ) : null;

export function PlanView({
  envId,
  at,
  point,
  plan,
  loading,
  error,
  onRetry,
  what,
  onWhat,
  go,
  menu,
  noEdit,
  notice,
}: {
  envId: string;
  at: number;
  point: Point | undefined;
  /** The one before stays while the next one is made: loading says so. */
  plan: Plan | undefined;
  loading: boolean;
  error: unknown;
  onRetry(): Promise<unknown>;
  what: What;
  onWhat(w: What): void;
  go: Go;
  menu(): MenuEntry[];
  /** Why this person can't change settings. */
  noEdit: string | false;
  notice?: ReactNode;
}) {
  const tz = localZone();
  const now = useServerTime();
  return (
    <>
      <Head
        title={
          <>
            {stamp(at, tz, now)} <span className="text-fg-subtle">{offsetText(at, tz)}</span>
          </>
        }
        warn={point && lacks(point)}
        more={<IconButton label="More" size="icon-sm" icon={MoreHorizontal} className="-mr-1" onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, menu)} />}
      >
        {[since(now - at), point && pointName(point), point && pointBytes(point) > 0 && bytes(pointBytes(point))].filter(Boolean).join(" · ")}
      </Head>
      <div className="flex h-8 items-center">
        <Segmented
          size="sm"
          aria-label="What goes back"
          value={what}
          onChange={onWhat}
          items={[
            { value: "everything", label: "Everything" },
            { value: "data", label: "Only the data", title: "Today's settings and versions, with the data of then" },
          ]}
        />
      </div>
      <div className={cn("flex min-h-0 flex-1 flex-col gap-3 overflow-y-auto transition-opacity duration-150 ease-out", loading && plan && "opacity-45")} aria-busy={loading || undefined}>
        {notice}
        {error ? (
          <Unread error={error} again={onRetry} />
        ) : plan ? (
          <Rows envId={envId} plan={plan} tz={tz} now={now} go={go} noEdit={noEdit} />
        ) : (
          <output className="flex flex-col gap-1" aria-label="Loading">
            {[0, 1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-9" />
            ))}
          </output>
        )}
      </div>
    </>
  );
}

function Rows({ envId, plan, tz, now, go, noEdit }: { envId: string; plan: Plan; tz: string; now: number; go: Go; noEdit: string | false }) {
  const env = useQuery(envQuery(envId)).data;
  const icons = new Map(env?.resources.map((r) => [r.id, r.icon]));
  const menu = (r: Row) => {
    const today = env?.resources.find((x) => x.id === r.resourceId);
    return today && (() => rowMenu(envId, r, noEdit, today.config?.timeTravel === "stays"));
  };
  const { data, stays, rest } = sortRows(plan.rows);
  const changed = plan.what === "everything" && plan.revision !== plan.head;
  const diff = useQuery({ queryKey: [...lifeKeys.history(envId), "since", plan.revision, plan.head], queryFn: () => lifeApi.compare(envId, plan.revision), enabled: changed, staleTime: Infinity });
  const same = plan.same ? ms(plan.same) : null;
  return (
    <>
      <InTheWay envId={envId} plan={plan} tz={tz} now={now} go={go} noEdit={noEdit} here={icons} />
      {same !== null && (
        <p className="flex flex-wrap items-center gap-x-2 gap-y-1 px-2 text-xs text-fg-muted">
          Not all of it is from the same moment.
          <Button size="xs" onClick={() => go({ at: same })}>
            All from {shortStamp(same, tz, now)}
          </Button>
        </p>
      )}
      <ul className="flex flex-col" aria-label="What happens">
        {data.map((r) => (
          <PlanRow key={r.resourceId} r={r} at={plan.at} tz={tz} now={now} icon={icons.get(r.resourceId)} menu={menu(r)} go={go} />
        ))}
      </ul>
      {[
        { rows: stays, text: stays.length > 1 ? "stay as they are" : "stays as it is" },
        { rows: rest, text: `${rest.length > 1 ? "as they" : "as it"} ${plan.what === "data" || rest.every((r) => (r.runs ?? "same") === "same") ? (rest.length > 1 ? "are" : "is") : rest.length > 1 ? "were" : "was"}` },
      ].map(
        (g) =>
          g.rows.length > 0 && (
            <div key={g.rows[0]!.does} className="px-2">
              <Disclosure label={`${names(g.rows.map((r) => r.name))}: ${g.text}`}>
                <ul className="flex flex-col gap-1">
                  {g.rows.map((r) => (
                    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: its Settings have the same choice
                    <li key={r.resourceId} onContextMenu={contextMenuOf(menu(r))} className="flex justify-between gap-3 text-2xs">
                      <span className="truncate text-fg-muted">{r.name}</span>
                      <span className="shrink-0 text-fg-subtle">{rowDetail(r) || rowText(r, plan.at, tz, now).text}</span>
                    </li>
                  ))}
                </ul>
              </Disclosure>
            </div>
          ),
      )}
      {changed && (
        <section aria-label="Settings changed since">
          <p className="px-2 pb-1 text-2xs font-medium text-fg-subtle">Settings changed since</p>
          {diff.data ? (
            <>
              {diff.data.resources.map((d) => (
                <DiffRow key={d.id} d={d} />
              ))}
              {!!diff.data.fields?.length && <p className="px-2 py-1 text-2xs text-fg-subtle">Shared variables or bindings</p>}
              {!diff.data.resources.length && !diff.data.fields?.length && <p className="px-2 py-1 text-2xs text-fg-subtle">Nothing that differs today</p>}
            </>
          ) : diff.error ? (
            <Unread error={diff.error} again={() => diff.refetch()} />
          ) : (
            <Skeleton className="mx-2 h-9" />
          )}
        </section>
      )}
    </>
  );
}

const contextMenuOf = (menu: (() => MenuEntry[]) | undefined) => menu && ((e: MouseEvent) => openContextMenu(e, menu));

function PlanRow({ r, at, tz, now, icon, menu, go }: { r: Row; at: string; tz: string; now: number; icon?: Icon; menu?: () => MenuEntry[]; go: Go }) {
  const { tone, text } = rowText(r, at, tz, now);
  const detail = rowDetail(r);
  // What is in the way has its why in the card above.
  const why = r.does !== "blocked" && r.why;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: its Settings have the same choice
    <li onContextMenu={contextMenuOf(menu)} className="flex min-h-9 items-start gap-2.5 rounded-sm px-2 py-2 text-[13px] leading-5">
      <span className="mt-0.5 shrink-0">
        <ResourceIcon icon={icon} name={r.name} size={16} />
      </span>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline justify-between gap-x-3">
          <span className="min-w-0 truncate text-fg">{r.name}</span>
          <span className={cn("text-xs tabular", toneText[tone])}>{text}</span>
        </div>
        {detail && <p className="text-2xs text-fg-subtle">{detail}</p>}
        {why && (
          <p className="text-2xs text-pretty text-fg-subtle">
            <SettingText text={[why, r.fix].filter(Boolean).join(" ")} />
          </p>
        )}
        {r.does === "left_out" && r.before && (
          <Button size="xs" className="mt-1 tabular" onClick={() => go({ at: ms(r.before!) })}>
            {shortStamp(ms(r.before), tz, now)}
          </Button>
        )}
        {r.notes?.map((n) => (
          <p key={n} className="text-2xs text-pretty text-fg-muted">
            <SettingText text={n} />
          </p>
        ))}
      </div>
    </li>
  );
}

/** Everything that is in the way, each with its fix: the nearest moments that work, or leaving it out. */
function InTheWay({ envId, plan, tz, now, go, noEdit, here }: { envId: string; plan: Plan; tz: string; now: number; go: Go; noEdit: string | false; here: Map<string, unknown> }) {
  // Only the data: a copy always has everything, and its button says so.
  const all = obstacles(plan).filter((o) => plan.what === "everything" || o.way !== "copy");
  if (!all.length) return null;
  const title = !plan.back.ok && !plan.copy.ok ? "It can't go back to this moment" : plan.copy.ok ? "Only as a copy" : "Only in place";
  return (
    <div role="alert" className="flex flex-col gap-3 rounded-md bg-crashed/8 p-3 text-xs shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-crashed)_30%,transparent)]">
      <p className="text-[13px] font-medium text-fg">{title}</p>
      {all.map((o) => {
        const can = o.rows.filter((r) => here.has(r.resourceId));
        const they = can.length > 1;
        return (
          <div key={`${o.way}${o.why}${o.who[0]}`} className="flex flex-col gap-1 wrap-anywhere">
            <p className="text-pretty text-fg-muted">
              {o.who[0] && !o.why.startsWith(o.who[0]) && <span className="font-medium text-fg">{names(o.who, 6)}: </span>}
              <SettingText text={o.why} />
            </p>
            {o.fix && (
              <p className="text-pretty text-fg">
                <span className="text-fg-subtle">Fix: </span>
                <SettingText text={o.fix} />
              </p>
            )}
            {o.near.length + can.length > 0 && (
              <div className="mt-1 flex flex-wrap gap-1.5">
                {o.near.map((t) => (
                  <Button key={t} size="xs" className="tabular" onClick={() => go({ at: ms(t) })}>
                    {shortStamp(ms(t), tz, now)}
                  </Button>
                ))}
                {can.length > 0 && (
                  <Why no={noEdit} say={`${names(can.map((r) => r.name))} ${they ? "keep the data they have" : "keeps the data it has"}, now and the next times`}>
                    <Button size="xs" variant="outline" disabled={!!noEdit} onClick={() => leaveAsIs(envId, can)}>
                      {they ? "Leave them as they are" : "Leave it as it is"}
                    </Button>
                  </Why>
                )}
              </div>
            )}
          </div>
        );
      })}
    </div>
  );
}

/** A typed time that the clocks had twice, or never: which one is meant. */
export function WhichOne({ wall, onPick }: { wall: string; onPick(at: number): void }) {
  const tz = localZone();
  const now = useServerTime();
  const twice = instantsOf(wall, tz) ?? [];
  const offer = twice.length ? twice.map((t) => ({ t, label: `${offsetText(t, tz)} · ${toWall(t, "UTC").slice(11)} UTC` })) : (skippedEdges(wall, tz) ?? []).map((t) => ({ t, label: shortStamp(t, tz, now) }));
  return (
    <output className="k-rise flex flex-col gap-3 rounded-md bg-surface-2/60 p-3">
      <p className="text-pretty text-fg">{twice.length ? `Clocks went back, so ${wall.slice(11)} happened twice. Which one?` : "Clocks went forward and skipped that time. Pick the last second before or the first one after."}</p>
      <span className="flex flex-wrap gap-1.5">
        {offer.map((x) => (
          <Button key={x.t} size="sm" className="tabular" onClick={() => onPick(x.t)}>
            {x.label}
          </Button>
        ))}
      </span>
    </output>
  );
}
