// Settings, Instances (D377): every Kild you run, on one page, for instance
// admins. One card per instance, this one first; below them who signs in where
// and who may see this instance from another page. What is wrong anywhere comes
// last: how long that list is shows only when every instance has answered, and
// there it pushes nothing away.
// This browser asks every instance itself, with your own access there, so
// nobody sees through another person's rights and a slow one holds up only its
// own card. The server watches the ones you turned Watch on for.
//
// Research: Grafana's multi-cluster overview (one tile per cluster, state
// first, then the way in) and its dashboard practices (a page answers one
// question, here "is anything wrong anywhere"); Uncloud, Coolify, Fly and
// Nomad (rolling updates one after the other, stop at the first that fails).
import { ArrowLeft, BellRing, CircleArrowUp, CircleHelp, ExternalLink, Eye, KeyRound, Layers, MoreHorizontal, Plus, Server, ShieldAlert, ShieldCheck } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useState, type ReactNode, type Ref } from "react";
import { setAppContext } from "@/app/context";
import { instancesRoute } from "@/app/router";
import { useNow } from "@/backups/parts";
import { Problem } from "@/data/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { StatusGlyph } from "@/screens/doctor-parts";
import { SettingText } from "@/settings/SettingLink";
import { useSetting } from "@/settings/store";
import { ago } from "@/tokens/logic";
import { Button, IconButton } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { EmptyState } from "@/ui/empty-state";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Tip, Truncated } from "@/ui/tooltip";
import { AddSheet } from "./AddSheet";
import type { AllowedOrigin, DoctorSummary, InstanceAlerts, InstanceInfo, PeerList, PeerView } from "./api";
import { ChecksDialog } from "./ChecksDialog";
import { allAlerts, CONSENT, describe, namesOf, updatable, UPDATING, type Asked, type PlacedAlert } from "./logic";
import { alertMenu, cannotUpdate, originMenu, peerMenu, selfMenu, type PageActions } from "./menus";
import * as ops from "./ops";
import { DayBar, RunPanel, State } from "./parts";
import { askAgain, useAsked, useDoctor, useFreshList, useIsAdmin, useOrigins, useOwnAlerts, usePeerList, usePeersLive } from "./queries";
import { RenameDialog } from "./RenameDialog";
import { OfferSheet } from "./signin/OfferSheet";
import { PeopleDialog } from "./signin/PeopleDialog";
import { useIssuer, useMain } from "./signin/queries";
import { Mark, SignInSection } from "./signin/Section";
import { UseSheet } from "./signin/UseSheet";
import { useRun } from "./update-store";

export function InstancesPage() {
  const search = instancesRoute.useSearch();
  const navigate = instancesRoute.useNavigate();
  useEffect(() => setAppContext({ view: "settings", selection: [] }), []);
  const admin = useIsAdmin();
  usePeersLive(admin === true);
  useFreshList(admin === true);
  const q = usePeerList(admin === true);
  const list = q.data;
  const off = list && !list.enabled;
  const items = off ? [] : (list?.items ?? []);
  const asked = useAsked(items);
  const own = useOwnAlerts(admin === true);
  const origins = useOrigins(admin === true);
  const run = useRun();
  const now = useNow();
  const main = useMain(admin === true).data;
  const issuing = useIssuer(admin === true).data?.enabled === true;
  const [offering, setOffering] = useState<PeerView>();
  const [peopleOf, setPeopleOf] = useState<PeerView>();
  const [renaming, setRenaming] = useState<PeerView | InstanceInfo>();
  const [checksOf, setChecksOf] = useState<PeerView>();
  const [doctorOf, setDoctorOf] = useState<Findings>();
  const set = (s: typeof search) => void navigate({ search: s, replace: Object.keys(s).length === 0 });
  const page: PageActions = {
    signIn: (v) => set({ open: v.peer.id }),
    rename: (v) => setRenaming(v === "self" ? list?.self : v),
    checksFromHere: setChecksOf,
    updating: run?.running ? (run.steps.find((s) => s.state === "updating")?.id ?? "") : undefined,
    one: { main, issuing, offer: setOffering, people: setPeopleOf, enterCode: () => set({ main: true }) },
  };

  const ready = items.flatMap((view, i) => {
    const a = asked[i]?.data;
    return a?.state === "ok" && updatable(a.info) && a.info.update?.ready ? [{ view, info: a.info }] : [];
  });
  const left = items.flatMap((v, i) => (ready.some((r) => r.view === v) || okOf(asked[i]?.data)?.info.update?.available === false ? [] : [v.peer.name]));
  const selfToo = !!list && cannotUpdate(list.self, page) === false;
  const count = ready.length + (selfToo ? 1 : 0);
  const alerts = list ? allAlerts([{ name: list.self.name, url: list.self.address || location.origin, alerts: own.data }, ...items.map((v, i) => ({ name: v.peer.name, url: v.peer.url, alerts: okOf(asked[i]?.data)?.alerts }))]) : [];

  return (
    <div className="mx-auto h-full max-w-4xl overflow-y-auto px-2 pt-4 pb-24 max-[800px]:mx-0 max-[800px]:max-w-[calc(100vw-2.5rem)]" style={{ scrollbarGutter: "stable" }}>
      <div className="mb-3 flex items-center gap-2 sm:gap-3">
        <IconButton label="Back to settings" icon={ArrowLeft} onClick={() => navigate({ to: "/settings" })} />
        <h1 className="min-w-0 flex-1 truncate font-display text-xl sm:text-2xl font-semibold">Instances</h1>
        {admin !== false && (
          <>
            <Tip content={run?.running ? "An update is running" : count ? "One after the other, this one last" : "Nothing here can be updated by you now"}>
              <span>
                <Button size="sm" icon={CircleArrowUp} disabled={!count || !!run?.running} onClick={() => void ops.updateAll(list!, ready, selfToo, left)}>
                  Update all
                </Button>
              </span>
            </Tip>
            <Button size="sm" variant="primary" icon={Plus} disabled={!list || off} onClick={() => set({ add: true })}>
              <span>
                Add<span className="hidden sm:inline"> an instance</span>
              </span>
            </Button>
          </>
        )}
      </div>
      <p className="mb-4 max-w-2xl text-xs text-pretty text-fg-subtle">
        {off ? (
          <SettingText text="The Instances page is turned off (peers.enabled): this server asks no other Kild, and the ones that were added stay kept." />
        ) : (
          "Every Kild you run. Your browser asks each one itself, with your own account there: you see what you may see there, and no more."
        )}
      </p>

      {admin === false ? (
        <EmptyState icon={ShieldAlert} title="Only instance admins see this page" body="Ask an owner or admin of this instance, or to be made an admin on the Team page." />
      ) : q.isError && !list ? (
        <Problem error={q.error} onRetry={() => q.refetch()} />
      ) : (
        <>
          <RunPanel />
          <ul className="grid grid-cols-1 gap-3 md:grid-cols-2" aria-label="Instances" aria-busy={!list}>
            {list ? (
              <>
                <AnimatePresence initial={false} mode="popLayout">
                  <SelfCard key="self" list={list} alerts={own.data} problem={own.isError} page={page} />
                  {items.map((v, i) => (
                    <PeerCard key={v.peer.id} v={v} asked={asked[i]?.data} at={asked[i]?.dataUpdatedAt ?? 0} list={list} now={now} page={page} onDoctor={setDoctorOf} />
                  ))}
                </AnimatePresence>
                {!off && items.length === 0 && <AddCard onAdd={() => set({ add: true })} />}
              </>
            ) : (
              [0, 1].map((i) => (
                <li key={i}>
                  <Skeleton className={cn("rounded-lg", CARD)} />
                </li>
              ))
            )}
          </ul>
          {/* Also with the page off, while there is one: its sessions may still be open, and this is where they are ended. */}
          {list && (!off || (main && main.state !== "none")) && <SignInSection items={items} a={page.one} />}
          {list && <Origins list={origins.data} error={origins.error} onRetry={() => origins.refetch()} now={now} />}
          {items.length > 0 && !origins.isPending && <Alerts alerts={alerts} waiting={asked.some((a) => a.isPending) || own.isPending} unknown={[...(own.isError ? [list!.self.name] : []), ...items.flatMap((v, i) => (asked[i]?.data && !okOf(asked[i]?.data)?.alerts ? [v.peer.name] : []))]} now={now} items={items} />}
        </>
      )}

      {list && <AddSheet open={!!search.add || items.some((v) => v.peer.id === search.open)} view={search.add ? undefined : items.find((v) => v.peer.id === search.open)} onClose={() => set({})} />}
      <OfferSheet view={offering} onPeople={(v) => (setOffering(undefined), setPeopleOf(v))} onClose={() => setOffering(undefined)} />
      <PeopleDialog view={peopleOf} onClose={() => setPeopleOf(undefined)} />
      <UseSheet open={!!search.main && !!list} issuing={issuing} onClose={() => set({})} />
      <RenameDialog what={renaming} onClose={() => setRenaming(undefined)} />
      <ChecksDialog view={checksOf && (items.find((v) => v.peer.id === checksOf.peer.id) ?? undefined)} onClose={() => setChecksOf(undefined)} />
      <DoctorDialog of={doctorOf} onClose={() => setDoctorOf(undefined)} />
    </div>
  );
}

const okOf = (a: Asked | undefined) => (a?.state === "ok" ? a : undefined);

/** Every card is this high, the loading ones too: a longer line is cut, and its tooltip has the rest. */
const CARD = "h-[11.5rem]";
const LOOK = "flex flex-col gap-2 rounded-lg bg-surface p-4 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-[calc(160ms*var(--k-dur,1))] hover:shadow-[0_0_0_1px_var(--color-line-strong)]";

function Shell({ ref, name, chip, facts, entries, state, quick, detail, foot, onName }: { ref?: Ref<HTMLLIElement>; name: string; chip?: ReactNode; facts: string; entries: MenuEntry[]; state: ReactNode; quick?: ReactNode; detail: string; foot: ReactNode; onName?: () => void }) {
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const menu = useContextMenu(() => entries);
  return (
    <motion.li
      ref={ref}
      layout={reduce ? false : "position"}
      initial={{ opacity: 0, scale: reduce ? 1 : 0.92 }}
      animate={{ opacity: 1, scale: 1 }}
      exit={{ opacity: 0, scale: reduce ? 1 : 0.94 }}
      transition={spring}
      onContextMenu={menu}
      className={cn(LOOK, CARD)}
    >
      <div className="flex items-start gap-2.5">
        <Server size={16} aria-hidden className="mt-0.5 shrink-0 text-fg-muted" />
        <div className="min-w-0 flex-1">
          <div className="flex h-5 items-center gap-2">
            {onName ? (
              <button type="button" onClick={onName} className="flex min-w-0 rounded-xs text-[13px] font-medium text-fg outline-none k-ring">
                <Truncated>{name}</Truncated>
              </button>
            ) : (
              <Truncated className="text-[13px] font-medium text-fg">{name}</Truncated>
            )}
            {chip}
          </div>
          <Truncated as="p" className="h-4 text-2xs leading-4 text-fg-subtle">
            {facts}
          </Truncated>
        </div>
        <span className="-mt-1 -mr-1.5">
          <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${name}`} size="icon-sm" icon={MoreHorizontal} />} />
        </span>
      </div>
      <div className="flex h-6 items-center justify-between gap-2">
        {state}
        {quick}
      </div>
      <Truncated as="p" className="line-clamp-2 h-8 text-2xs leading-4 text-pretty whitespace-normal text-fg-subtle">
        {detail}
      </Truncated>
      <div className="mt-auto flex flex-col gap-2">{foot}</div>
    </motion.li>
  );
}

const Chip = ({ children }: { children: ReactNode }) => <span className="shrink-0 rounded-full bg-tint/[0.07] px-1.5 text-[10px] leading-4 font-medium text-fg-muted">{children}</span>;
const many = (n: number, one: string) => `${n} ${n === 1 ? one : `${one}s`}`;
const inside = (a?: InstanceAlerts) => (a ? `${many(a.projects, "project")}, ${many(a.services, "service")}` : "");

function SelfCard({ list, alerts, problem, page }: { list: PeerList; alerts?: InstanceAlerts; problem: boolean; page: PageActions }) {
  const s = list.self;
  const n = alerts?.total ?? 0;
  const u = s.update;
  const updating = page.updating === s.id;
  return (
    <Shell
      name={s.name}
      chip={
        <>
          <Chip>This one</Chip>
          <Mark on={page.one.issuing} tone="accent">
            Main
          </Mark>
        </>
      }
      facts={[s.address?.replace(/^https?:\/\//, ""), `Kild ${s.version}`, s.architecture].filter(Boolean).join(" · ")}
      entries={selfMenu(list, page)}
      state={<State s={updating ? UPDATING : n ? { tone: "crashed", word: many(n, "alert"), detail: "" } : { tone: "live", word: "Running", detail: "" }} />}
      quick={u?.available && cannotUpdate(s, page) === false ? <UpdateButton to={u.latest} onClick={() => void ops.updateAll(list, [], true)} /> : undefined}
      detail={updating ? UPDATING.detail : n ? (alerts!.items[0]?.name ?? "") : u?.available && !u.ready ? "An update is out. Install it on the server: sudo kild update" : alerts ? "Nothing is wrong here." : problem ? "It could not list its alerts just now. It is asked again by itself." : ""}
      foot={<Foot left={inside(alerts)} />}
    />
  );
}

const Foot = ({ left, right }: { left: ReactNode; right?: ReactNode }) => (
  <div className="flex h-4 items-center justify-between gap-2 text-2xs text-fg-subtle">
    <span className="min-w-0 truncate">{left}</span>
    <span className="tabular shrink-0">{right}</span>
  </div>
);

const UpdateButton = ({ to, onClick }: { to?: string; onClick(): void }) => (
  <Button size="xs" icon={CircleArrowUp} onClick={onClick} className="max-w-40">
    <span className="truncate">Update{to && ` to ${to}`}</span>
  </Button>
);

function PeerCard({ v, asked, at, list, now, page, onDoctor, ref }: { v: PeerView; asked?: Asked; at: number; list: PeerList; now: number; page: PageActions; onDoctor(d: Findings): void; ref?: Ref<HTMLLIElement> }) {
  const p = v.peer;
  const ok = okOf(asked);
  const info = ok?.info;
  const doctor = useDoctor(v, !!info?.admin);
  const bad = (doctor.data?.checks ?? []).filter((c) => c.status === "fail" || c.status === "warn");
  const updating = page.updating === p.id;
  const s = updating ? UPDATING : describe(v, asked, now);
  const own = info?.name && info.name !== p.name ? info.name : "";
  return (
    <Shell
      ref={ref}
      name={p.name}
      onName={() => ops.openThere(p.url)}
      chip={
        <>
          <Mark on={!!v.main} tone="accent">
            Main
          </Mark>
          <Mark on={v.signIn === "on"}>Uses this sign-in</Mark>
          {p.watch && (
            <Tip content="Watched from here: you are told when it is silent">
              <span className="shrink-0 text-fg-subtle">
                <Eye size={12} aria-label="Watched from here" />
              </span>
            </Tip>
          )}
        </>
      }
      facts={[own, p.url.replace(/^https?:\/\//, ""), `Kild ${info?.version ?? p.version}`, info?.architecture].filter(Boolean).join(" · ")}
      entries={peerMenu(v, asked, list, page)}
      state={<State s={s} />}
      quick={!updating && <Quick v={v} asked={asked} list={list} page={page} />}
      detail={s.detail}
      foot={
        <>
          <DayBar peer={p} now={now} />
          <Foot
            left={
              bad.length ? (
                <button type="button" onClick={() => onDoctor({ name: p.name, url: p.url, checks: bad })} className="rounded-xs text-warning underline-offset-2 outline-none hover:underline k-ring">
                  {many(bad.length, "check")} of its server to look at
                </button>
              ) : (
                inside(ok?.alerts)
              )
            }
            right={ok ? `${ok.ms} ms, ${ago(at, Math.max(now, at))}` : p.probes.length ? `${many(p.probes.length, "project")} checked from here` : ""}
          />
        </>
      }
    />
  );
}

/** The one thing a state asks for, without opening the menu. */
function Quick({ v, asked, list, page }: { v: PeerView; asked?: Asked; list: PeerList; page: PageActions }) {
  const info = okOf(asked)?.info;
  if (info && cannotUpdate(info, page) === false) return <UpdateButton to={info.update?.latest} onClick={() => void ops.updateAll(list, [{ view: v, info }], false)} />;
  if (asked?.state === "sign_in" || asked?.state === "signed_out" || (asked?.state === "blocked" && asked.again))
    return (
      <Button size="xs" icon={KeyRound} onClick={() => page.signIn(v)}>
        {asked.state === "sign_in" ? "Sign in" : "Sign in again"}
      </Button>
    );
  if (asked?.state === "locked")
    return (
      <Button size="xs" icon={KeyRound} onClick={ops.unlock}>
        Enter password
      </Button>
    );
  if (asked?.state === "down" || asked?.state === "blocked")
    return (
      <Button size="xs" onClick={() => askAgain(v.peer.id)}>
        Try again
      </Button>
    );
  return null;
}

function AddCard({ onAdd }: { onAdd(): void }) {
  return (
    <li className={cn("flex flex-col items-center justify-center gap-2 rounded-lg border border-dashed border-line-strong px-6 text-center", CARD)}>
      <Layers size={18} strokeWidth={1.75} aria-hidden className="text-fg-muted" />
      <span className="text-[13px] font-medium text-fg">Do you run another Kild?</span>
      <span className="text-2xs text-pretty text-fg-subtle">Add it here, and add this one there: then each tells you when the other is down.</span>
      <Button size="sm" className="mt-1" icon={Plus} onClick={onAdd}>
        Add an instance
      </Button>
    </li>
  );
}

function Section({ title, note, children }: { title: string; note: ReactNode; children: ReactNode }) {
  return (
    <section className="mt-6" aria-label={title}>
      <h2 className="text-[13px] font-medium text-fg">{title}</h2>
      <p className="mt-0.5 mb-2 text-2xs text-pretty text-fg-subtle">{note}</p>
      {children}
    </section>
  );
}
const ROWS = "overflow-hidden rounded-lg bg-surface shadow-[0_0_0_1px_var(--color-line)]";

/** unknown: the instances whose alerts nobody knows now, so an empty list is no all-clear. */
function Alerts({ alerts, waiting, unknown, now, items }: { alerts: PlacedAlert[]; waiting: boolean; unknown: string[]; now: number; items: PeerView[] }) {
  const [all, setAll] = useState(false);
  const shown = useSetting("peers.page.alerts") as number;
  const rows = all ? alerts : alerts.slice(0, shown);
  const missing = unknown.length ? `Not known: ${unknown.join(", ")}` : "";
  return (
    <Section title="Wrong anywhere" note="Open alerts of every instance you are signed in to, newest first.">
      <ul className={ROWS}>
        {rows.length ? (
          <AnimatePresence initial={false}>
            {rows.map((a) => (
              <AlertRow key={`${a.instance}-${a.id}`} a={a} href={ops.hrefThere(a.link, items)} now={now} />
            ))}
          </AnimatePresence>
        ) : (
          <li className="flex h-11 items-center gap-2.5 px-4 text-xs text-fg-muted">
            {waiting ? (
              <Skeleton className="h-4 w-56 rounded-xs" />
            ) : missing ? (
              <>
                <CircleHelp size={14} aria-hidden className="shrink-0 text-fg-subtle" />
                <Truncated>{`Nothing is wrong on the ones that answered. ${missing}`}</Truncated>
              </>
            ) : (
              <>
                <ShieldCheck size={14} aria-hidden className="shrink-0 text-live" /> Nothing that you may see is wrong
              </>
            )}
          </li>
        )}
      </ul>
      {!!rows.length && !waiting && missing && <p className="mt-1.5 text-2xs text-pretty text-fg-subtle">{missing}</p>}
      {alerts.length > shown && (
        <Button size="xs" variant="ghost" className="mt-1" onClick={() => setAll(!all)}>
          {all ? "Show fewer" : `Show all ${alerts.length}`}
        </Button>
      )}
    </Section>
  );
}

function AlertRow({ a, href, now }: { a: PlacedAlert; href: string; now: number }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => alertMenu(a));
  return (
    <motion.li initial={{ height: 0, opacity: 0 }} animate={{ height: 44, opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} onContextMenu={menu} className="overflow-hidden not-first:border-t not-first:border-line">
      <a href={href} target="_blank" rel="noreferrer noopener" className="flex h-11 items-center gap-2.5 px-4 text-xs outline-none transition-colors duration-150 hover:bg-tint/[0.04] k-ring">
        <BellRing size={13} aria-hidden className={cn("shrink-0", a.acknowledged || a.silenced ? "text-fg-subtle" : "text-danger")} />
        <span className="flex min-w-0 flex-1 flex-col leading-4">
          <Truncated className="text-fg">{a.name}</Truncated>
          <Truncated className="text-2xs text-fg-subtle">{[a.instance, a.projectName, a.environmentName, a.acknowledged && "acknowledged", a.silenced && "silenced"].filter(Boolean).join(" · ")}</Truncated>
        </span>
        <span className="tabular shrink-0 text-fg-subtle">{ago(Date.parse(a.since), now)}</span>
      </a>
    </motion.li>
  );
}

function Origins({ list, error, onRetry, now }: { list?: AllowedOrigin[]; error: unknown; onRetry(): void; now: number }) {
  const spring = useSpring("snappy");
  if (!error && !list?.length) return null;
  return (
    <motion.div initial={{ opacity: 0 }} animate={{ opacity: 1 }} transition={spring}>
      <Section title="Who may see this one" note="Pages of other Kilds where somebody signed in to this instance. Cut one off when that Kild was taken over or is gone.">
        {list ? (
          <ul className={ROWS}>
            <AnimatePresence initial={false}>
              {list.map((o) => (
                <OriginRow key={o.origin} o={o} now={now} />
              ))}
            </AnimatePresence>
          </ul>
        ) : (
          <Problem error={error} onRetry={onRetry} />
        )}
      </Section>
    </motion.div>
  );
}

function OriginRow({ o, now }: { o: AllowedOrigin; now: number }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => originMenu(o));
  const may = CONSENT.filter((c) => o.people.some((p) => p.scopes.includes(c.scope))).map((c) => c.label.toLowerCase());
  const last = Math.max(0, ...o.people.map((p) => (p.lastUsedAt ? Date.parse(p.lastUsedAt) : 0)));
  return (
    <motion.li initial={{ height: 0, opacity: 0 }} animate={{ height: 52, opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} onContextMenu={menu} className="overflow-hidden not-first:border-t not-first:border-line">
      <div className="flex h-13 items-center gap-2.5 px-4 text-xs">
        <Layers size={13} aria-hidden className="shrink-0 text-fg-subtle" />
        <span className="flex min-w-0 flex-1 flex-col leading-4">
          <Truncated className="font-mono text-fg">{o.origin}</Truncated>
          <Truncated className="text-2xs text-fg-subtle">{`${namesOf(o)}: ${may.join(", ")}`}</Truncated>
        </span>
        <span className="tabular hidden shrink-0 text-fg-subtle sm:inline">{last ? `used ${ago(last, now)}` : "never used"}</span>
        <Button size="xs" variant="ghost" onClick={() => ops.cutOff(o)}>
          Cut off
        </Button>
      </div>
    </motion.li>
  );
}

interface Findings {
  name: string;
  url: string;
  checks: DoctorSummary["checks"];
}
/** What its own doctor found, as plain text: a command another machine sends is never offered to copy here. */
function DoctorDialog({ of, onClose }: { of?: Findings; onClose(): void }) {
  const [last, setLast] = useState(of);
  if (of && of !== last) setLast(of);
  return (
    <Dialog open={!!of} onOpenChange={(o) => !o && onClose()} title={`Checks of ${last?.name}`} description="What its own checks found on its server." size="md" footer={<Button icon={ExternalLink} onClick={() => last && ops.openThere(`${last.url}/doctor`)}>Open its checks</Button>}>
      <ul className="flex flex-col gap-3">
        {last?.checks.map((c) => (
          <li key={c.id} className="flex gap-2.5">
            <span className="mt-0.5 shrink-0">
              <StatusGlyph status={c.status === "fail" ? "fail" : "warn"} />
            </span>
            <div className="flex min-w-0 flex-1 flex-col gap-1 text-xs">
              <span className="font-medium text-fg">{[c.title, c.value].filter(Boolean).join(": ")}</span>
              {c.detail && <span className="text-pretty text-fg-muted select-text">{c.detail}</span>}
              {c.fix && <span className="text-pretty text-fg select-text">{c.fix}</span>}
            </div>
          </li>
        ))}
      </ul>
    </Dialog>
  );
}
