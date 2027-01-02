// Settings › Status page. The on/off switch leads; while the page is off
// everything under it is dimmed and inert (still laid out, so turning it on
// moves nothing), and the overview offers one way to turn it on. Rows are
// grouped the way hosted status pages group their settings: the page itself,
// what it shows, incidents, then advanced tuning (Atlassian Statuspage's
// components and incidents, Better Stack's and OpenStatus's per-page resource
// lists; https://support.atlassian.com/statuspage/docs/show-service-status-with-components/,
// https://betterstack.com/docs/uptime/getting-started-with-status-pages/,
// https://www.openstatus.dev/docs/reference/status-page). This card edits every
// statuspage.page.* setting (GroupMeta.covers); rows are the screen's own.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, ChevronDown, Copy, ExternalLink, ListChecks, MessageSquarePlus, Plus, Power, Trash2, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { useSpring } from "@/lib/motion";
import { cn } from "@/lib/cn";
import { copy, errorText } from "@/panel/ops";
import { Button } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Field, Input, Textarea } from "@/ui/input";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Held } from "@/settings/held";
import { useResolvedSetting, useSettingDef, useValuePending } from "@/settings/store";
import { writeSetting } from "@/settings/screen-write";
import type { SettingDef } from "@/settings/types";
import { call } from "@/imports/http";
import { countShown, draftOf } from "./selection";
import { ServicesDialog, useStatusServices } from "./ServicesDialog";
import { PublishSection, SITE_KEY } from "./Publish";
import { SubscribersSection } from "./Subscribers";

type Health = "operational" | "degraded" | "partial_outage" | "major_outage";
type Status = "investigating" | "identified" | "monitoring" | "resolved" | "scheduled" | "in_progress" | "completed";
type Impact = "none" | "minor" | "major" | "critical";
interface Incident {
  id: string;
  title: string;
  kind?: "incident" | "maintenance";
  impact: Impact;
  status: Status;
  affected?: string[];
  startsAt?: string;
  endsAt?: string;
  updates: { at: string; status: Status; body: string }[];
  createdAt: string;
}
interface Page {
  overall: Health;
  summary: string;
  items: { name: string; group: string; health: Health }[];
}

const tone: Record<Health, string> = { operational: "var(--color-success)", degraded: "var(--color-warning)", partial_outage: "var(--color-warning)", major_outage: "var(--color-danger)" };
const KEY = ["statuspage"] as const;
const STATUSES: Status[] = ["investigating", "identified", "monitoring", "resolved"];
const MAINT_STATUSES: Status[] = ["scheduled", "in_progress", "completed"];
const cap = (s: string) => s.charAt(0).toUpperCase() + s.slice(1);
const words = (s: string) => cap(s.replace("_", " "));
const closed = (i: Incident) => i.status === "resolved" || i.status === "completed";

const ENABLED = "statuspage.page.enabled";
const SECTIONS = {
  page: [
    "statuspage.page.title",
    "statuspage.page.path",
    "statuspage.page.description",
    "statuspage.page.logo_url",
    "statuspage.page.home_url",
    "statuspage.page.home_label",
    "statuspage.page.accent",
    "statuspage.page.theme",
    "statuspage.page.show_powered_by",
  ],
  shown: ["statuspage.page.new_services", "statuspage.page.show_components", "statuspage.page.collapse_groups"],
  uptime: ["statuspage.page.uptime", "statuspage.page.uptime_days", "statuspage.page.timezone"],
  incidents: ["statuspage.page.history_days"],
  subscriptions: ["statuspage.subscribers.email", "statuspage.subscribers.webhook"],
  copy: ["statuspage.publish.stale_after"],
  advanced: [
    "statuspage.page.production_names",
    "statuspage.uptime.partial_weight",
    "statuspage.uptime.partial_minutes",
    "statuspage.uptime.major_minutes",
    "statuspage.uptime.noise_seconds",
    "statuspage.history.sample_interval",
    "statuspage.history.flush_interval",
    "statuspage.history.retention_days",
    "statuspage.page.refresh_seconds",
    "statuspage.page.cache_ttl",
    "statuspage.page.motion",
    "statuspage.page.indexable",
    "statuspage.page.allow_embed",
    "statuspage.page.lang",
    "statuspage.page.max_width",
    "statuspage.subscribers.max",
    "statuspage.subscribers.send_rate",
    "statuspage.subscribers.batch",
    "statuspage.subscribers.max_failures",
    "statuspage.confirm.lifetime",
    "statuspage.confirm.resend_after",
    "statuspage.subscribe.per_address",
    "statuspage.subscribe.global",
    "statuspage.subscribe.window",
    "statuspage.publish.interval",
    "statuspage.publish.debounce",
    "statuspage.publish.alert_after",
  ],
} as const;
/** Every setting this card edits (the GROUPS entry's covers); the copy's site is the picker in PublishSection. */
export const STATUS_KEYS: readonly string[] = [ENABLED, SITE_KEY, ...Object.values(SECTIONS).flat()];

/** Draws one setting row; the Settings screen passes its own. */
export type RowFor = (def: SettingDef) => ReactNode;

const ring = "shadow-[inset_0_0_0_2px_color-mix(in_oklab,var(--color-accent),transparent_60%)]";

function SettingRow({ k, row, focus }: { k: string; row: RowFor; focus?: ReadonlySet<string> }) {
  const def = useSettingDef(k);
  if (!def) return null;
  return <div className={cn("rounded-sm transition-shadow duration-500", focus?.has(k) && ring)}>{row(def)}</div>;
}

function Rows({ keys, row, focus }: { keys: readonly string[]; row: RowFor; focus?: ReadonlySet<string> }) {
  return keys.map((k, i) => (
    <div key={k}>
      {i > 0 && <div className="mx-4 h-px bg-line" />}
      <SettingRow k={k} row={row} focus={focus} />
    </div>
  ));
}

function Heading({ children, action }: { children: ReactNode; action?: ReactNode }) {
  return (
    <div className="flex h-9 items-end gap-2 border-t border-line px-4 pb-1">
      <h3 className="flex-1 text-[11px] font-medium tracking-wide text-fg-subtle uppercase">{children}</h3>
      {action}
    </div>
  );
}

export function StatusPageCard({ row, focus }: { row: RowFor; focus?: ReadonlySet<string> }) {
  const spring = useSpring("gentle");
  const on = useResolvedSetting(ENABLED)?.value === true;
  // A static copy uses every setting below too, so they stay live while it is chosen, even with the page here off.
  const site = useResolvedSetting(SITE_KEY)?.value;
  const active = on || !!site;
  const pending = useValuePending(ENABLED);
  const [editing, setEditing] = useState<Editing>(null);
  const [choosing, setChoosing] = useState(false);
  const [advOpen, setAdvOpen] = useState(false);
  const showAdv = advOpen || SECTIONS.advanced.some((k) => focus?.has(k));
  return (
    <div className="flex flex-col">
      <SettingRow k={ENABLED} row={row} focus={focus} />
      <Held k={ENABLED} className="mx-3 mb-3">
        <Overview on={on} onIncident={() => setEditing("new")} />
      </Held>
      {/* Off (and no copy): dimmed and inert, never hidden, so nothing moves when it turns on. */}
      <div inert={!active} aria-disabled={!active} className={cn("transition-[opacity,filter] duration-300 ease-out", !active && !pending && "opacity-45 saturate-50")}>
        <Heading>Page</Heading>
        <Rows keys={SECTIONS.page} row={row} focus={focus} />
        <Heading>What's shown</Heading>
        <ServicesRow onChoose={() => setChoosing(true)} on={active} />
        <div className="mx-4 h-px bg-line" />
        <Rows keys={SECTIONS.shown} row={row} focus={focus} />
        <Heading>Uptime</Heading>
        <Rows keys={SECTIONS.uptime} row={row} focus={focus} />
        <Heading
          action={
            <span className="flex gap-1">
              <Button size="xs" variant="ghost" icon={Wrench} onClick={() => setEditing("maint")}>
                Maintenance
              </Button>
              <Button size="xs" variant="ghost" icon={Plus} onClick={() => setEditing("new")}>
                New incident
              </Button>
            </span>
          }
        >
          Incidents
        </Heading>
        <Incidents on={active} onEdit={setEditing} />
        <div className="mx-4 h-px bg-line" />
        <Rows keys={SECTIONS.incidents} row={row} focus={focus} />
      </div>
      {/* Subscriptions and the copy work with the page off too: that is how the page is served only behind the site's access policy. */}
      <div>
        <Heading>Subscriptions</Heading>
        <Rows keys={SECTIONS.subscriptions} row={row} focus={focus} />
        <SubscribersSection on />
        <Heading>Static copy</Heading>
        <div className={cn("rounded-sm transition-shadow duration-500", focus?.has(SITE_KEY) && ring)}>
          <PublishSection />
        </div>
        <Rows keys={SECTIONS.copy} row={row} focus={focus} />
      </div>
      <div inert={!active} aria-disabled={!active} className={cn("transition-[opacity,filter] duration-300 ease-out", !active && !pending && "opacity-45 saturate-50")}>
        <div className="border-t border-line">
          <button
            type="button"
            aria-expanded={showAdv}
            onClick={() => setAdvOpen((v) => !v)}
            className="k-ring flex h-9 w-full items-center gap-1.5 px-4 text-[11px] font-medium tracking-wide text-fg-subtle uppercase transition-colors hover:text-fg"
          >
            Advanced
            <ChevronDown size={12} aria-hidden className={cn("transition-transform duration-200 ease-out", showAdv && "rotate-180")} />
          </button>
          <AnimatePresence initial={false}>
            {showAdv && (
              <motion.div initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
                <Rows keys={SECTIONS.advanced} row={row} focus={focus} />
              </motion.div>
            )}
          </AnimatePresence>
        </div>
      </div>
      <IncidentDialog editing={editing} onClose={() => setEditing(null)} />
      <ServicesDialog open={choosing} onOpenChange={setChoosing} />
    </div>
  );
}

/** The live verdict and address, or (while off) the one way to turn the page on. */
function Overview({ on, onIncident }: { on: boolean; onIncident(): void }) {
  const spring = useSpring("snappy");
  const page = useQuery({ queryKey: [...KEY, "page"], queryFn: () => call<Page>("/v1/status-page"), retry: false, enabled: on });
  const pathSetting = useResolvedSetting("statuspage.page.path");
  const path = String(pathSetting?.value ?? "/status");
  const url = `${location.origin}/${path.replace(/^\/+/, "")}`;
  const menu = useContextMenu(() => [
    { kind: "item", label: "Open the status page", icon: ExternalLink, disabled: on ? false : "The status page is off", onSelect: () => void window.open(url, "_blank", "noopener") },
    { kind: "item", label: "Copy address", icon: Copy, disabled: on ? false : "The status page is off", onSelect: () => void copy(url, "address") },
    { kind: "item", label: "New incident…", icon: Plus, disabled: on ? false : "The status page is off", onSelect: onIncident },
    { kind: "separator" },
    on
      ? { kind: "item", label: "Turn the status page off…", icon: Power, danger: true, onSelect: () => void turnOff() }
      : { kind: "item", label: "Turn the status page on", icon: Power, onSelect: () => void turnOn() },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every action is also a button
    <div onContextMenu={menu} className="flex min-h-14 items-center gap-3 rounded-lg bg-surface-2/70 px-3.5 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <span className="relative grid size-2.5 shrink-0 place-items-center" aria-hidden>
        {on && page.data ? (
          <motion.span layout transition={spring} className="size-2.5 rounded-full" style={{ background: tone[page.data.overall] }} />
        ) : on && !page.error ? (
          <Skeleton fixed className="size-2.5 rounded-full" />
        ) : (
          <span className={cn("size-2.5 rounded-full", page.error ? "bg-danger" : "bg-fg-faint")} />
        )}
      </span>
      <div className="min-w-0 flex-1">
        <p className="truncate text-[13px] text-fg">
          {!on ? "The status page is off" : page.error ? <span className="text-danger">{errorText(page.error)}</span> : (page.data?.summary ?? <Skeleton fixed className="inline-block h-3.5 w-40" />)}
        </p>
        <p className="truncate text-xs text-fg-subtle">
          {on ? (
            <a href={url} target="_blank" rel="noopener noreferrer" className="k-ring rounded-[3px] transition-colors hover:text-fg">
              {url.replace(/^https?:\/\//, "")}
            </a>
          ) : (
            `Visitors to ${url.replace(/^https?:\/\//, "")} get "not found". Turn it on to publish names and health, never URLs.`
          )}
        </p>
      </div>
      <div inert={!on} className={cn("flex items-center gap-1 transition-opacity duration-300", !on && "opacity-45")}>
        <Button size="xs" variant="ghost" icon={Copy} disabled={!on} onClick={() => void copy(url, "address")}>
          Copy
        </Button>
        <Button size="xs" variant="ghost" icon={ExternalLink} disabled={!on} onClick={() => void window.open(url, "_blank", "noopener")}>
          Open
        </Button>
      </div>
      <AnimatePresence initial={false} mode="popLayout">
        {!on && (
          <motion.span key="on" initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring}>
            <Button size="xs" variant="primary" icon={Power} onClick={turnOn}>
              Turn on
            </Button>
          </motion.span>
        )}
      </AnimatePresence>
    </div>
  );
}

const turnOn = () => writeSetting(ENABLED, true);
async function turnOff() {
  const ok = await confirm({ title: "Turn the status page off?", body: "Visitors and anything polling it get \"not found\" until you turn it back on. Incidents and choices are kept.", confirmLabel: "Turn off", danger: true });
  if (ok) await writeSetting(ENABLED, false);
}

/** Services on the page, with the dialog that picks them. */
function ServicesRow({ on, onChoose }: { on: boolean; onChoose(): void }) {
  const q = useStatusServices(on);
  const c = q.data ? countShown(q.data, draftOf(q.data)) : null;
  const menu = useContextMenu(() => [{ kind: "item", label: "Choose services…", icon: ListChecks, onSelect: onChoose }]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; the button does the same
    <div onContextMenu={menu} className="flex min-h-14 items-center gap-6 px-4 py-2.5">
      <div className="min-w-0 flex-1">
        <p className="text-[13px] text-fg">Services</p>
        <p className="mt-0.5 text-xs text-pretty text-fg-subtle">
          Every service of your production environments by default. Visitors see names and health only, never URLs or domains.
        </p>
      </div>
      <span className="w-44 text-right text-xs text-fg-subtle tabular">
        {q.error ? <span className="text-danger">{errorText(q.error)}</span> : c ? `${c.services} ${c.services === 1 ? "service" : "services"} · ${c.envs} ${c.envs === 1 ? "environment" : "environments"}` : on ? <Skeleton fixed className="ml-auto h-3 w-28" /> : null}
      </span>
      <Button size="sm" icon={ListChecks} onClick={onChoose}>
        Choose services…
      </Button>
    </div>
  );
}

function Incidents({ on, onEdit }: { on: boolean; onEdit(i: Incident): void }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const incidents = useQuery({ queryKey: [...KEY, "incidents"], queryFn: () => call<Incident[]>("/v1/status-page/incidents"), retry: false, enabled: on });
  const refresh = () => void qc.invalidateQueries({ queryKey: KEY });
  const open = (incidents.data ?? []).filter((i) => !closed(i));
  return (
    <div className="flex flex-col gap-1 px-2 pb-2">
      <ul className="flex flex-col gap-1">
        <AnimatePresence initial={false}>
          {(incidents.data ?? []).slice(0, 8).map((i) => (
            <motion.li key={i.id} layout initial={{ opacity: 0, y: 4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
              <IncidentRow i={i} onEdit={() => onEdit(i)} onChanged={refresh} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
      <p className="px-2 text-xs text-fg-subtle">
        {incidents.error
          ? `Couldn't read the incidents: ${errorText(incidents.error)}`
          : open.length > 0
            ? `${open.length} open: the page shows them first and its verdict follows their impact.`
            : "No open incidents. Open one when something is wrong; it shows on the page at once."}
      </p>
    </div>
  );
}

function IncidentRow({ i, onEdit, onChanged }: { i: Incident; onEdit(): void; onChanged(): void }) {
  const remove = async () => {
    if (!(await confirm({ title: `Delete “${i.title}”?`, body: "It disappears from the public page with its history. To close it, resolve it instead.", confirmLabel: "Delete", danger: true }))) return;
    try {
      await call(`/v1/status-page/incidents/${encodeURIComponent(i.id)}`, { method: "DELETE" });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't delete the incident", description: errorText(e) });
    }
  };
  const maint = i.kind === "maintenance";
  const resolve = async () => {
    try {
      await call(`/v1/status-page/incidents/${encodeURIComponent(i.id)}/updates`, {
        method: "POST",
        json: maint ? { status: "completed", body: "This maintenance is complete." } : { status: "resolved", body: "This incident has been resolved." },
      });
      onChanged();
    } catch (e) {
      toast({ tone: "danger", title: "Couldn't resolve the incident", description: errorText(e) });
    }
  };
  const menu = useContextMenu(() => [
    { kind: "item", label: "Post an update…", icon: MessageSquarePlus, onSelect: onEdit },
    { kind: "item", label: maint ? "Complete" : "Resolve", icon: CheckCircle2, disabled: closed(i) && (maint ? "Already completed" : "Already resolved"), onSelect: () => void resolve() },
    { kind: "separator" },
    { kind: "item", label: "Delete…", icon: Trash2, danger: true, onSelect: () => void remove() },
  ]);
  return (
    <button
      type="button"
      onClick={onEdit}
      onContextMenu={menu}
      className="flex h-9 w-full items-center gap-2.5 rounded-sm px-2 text-left text-[13px] transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.99] k-ring"
    >
      {maint ? (
        <Wrench size={12} className={cn("shrink-0", closed(i) ? "text-fg-subtle" : "text-accent")} aria-hidden />
      ) : (
        <span className={cn("size-2 shrink-0 rounded-full", closed(i) ? "bg-live" : i.impact === "critical" || i.impact === "major" ? "bg-danger" : "bg-warning")} aria-hidden />
      )}
      <span className={cn("min-w-0 flex-1 truncate", closed(i) ? "text-fg-muted" : "text-fg")}>{i.title}</span>
      <span className="text-xs text-fg-subtle">{maint && i.status === "scheduled" && i.startsAt ? new Date(i.startsAt).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" }) : words(i.status)}</span>
    </button>
  );
}

type Editing = Incident | "new" | "maint" | null;
const NEXT = [
  { value: "15", label: "15 min" },
  { value: "30", label: "30 min" },
  { value: "60", label: "1 h" },
  { value: "0", label: "None" },
];
/** A Date as a datetime-local value, in the browser's zone. */
const localInput = (d: Date) => new Date(d.getTime() - d.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
/** The default maintenance start: this time tomorrow, rounded up to the hour. */
function tomorrowOnTheHour() {
  return new Date(Math.ceil(Date.now() / 3_600_000) * 3_600_000 + 86_400_000);
}
const isoOf = (v: string) => (v ? new Date(v).toISOString() : undefined);

function IncidentDialog({ editing, onClose }: { editing: Editing; onClose(): void }) {
  const qc = useQueryClient();
  const isNew = editing === "new" || editing === "maint";
  const inc = editing && typeof editing === "object" ? editing : null;
  const maint = editing === "maint" || inc?.kind === "maintenance";
  const services = useStatusServices(!!editing);
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [impact, setImpact] = useState<Impact>("minor");
  const [status, setStatus] = useState<Status>("investigating");
  const [affected, setAffected] = useState<string[]>([]);
  const [next, setNext] = useState("30");
  const [starts, setStarts] = useState("");
  const [ends, setEnds] = useState("");
  const [seen, setSeen] = useState<Editing>(null);
  if (editing !== seen) {
    // reset the form when another incident opens (derived state, no effect)
    setSeen(editing);
    setTitle(inc?.title ?? "");
    setBody("");
    setImpact(inc?.impact ?? (maint ? "none" : "minor"));
    setStatus(inc ? (inc.status === "investigating" ? "identified" : inc.status) : maint ? "scheduled" : "investigating");
    setAffected(inc?.affected ?? []);
    setNext("30");
    const hour = tomorrowOnTheHour();
    setStarts(inc?.startsAt ? localInput(new Date(inc.startsAt)) : localInput(hour));
    setEnds(inc?.endsAt ? localInput(new Date(inc.endsAt)) : localInput(new Date(hour.getTime() + 3_600_000)));
  }
  const closing = status === "resolved" || status === "completed";
  const badWindow = maint && (!starts || !ends || new Date(ends) <= new Date(starts));
  const save = async () => {
    const nextUpdateAt = !maint && !closing && next !== "0" ? new Date(Date.now() + +next * 60_000).toISOString() : undefined;
    const win = maint ? { startsAt: isoOf(starts), endsAt: isoOf(ends) } : {};
    try {
      if (isNew) await call("/v1/status-page/incidents", { method: "POST", json: { title, body, impact, status, kind: maint ? "maintenance" : "incident", affected, nextUpdateAt, ...win } });
      else if (inc) await call(`/v1/status-page/incidents/${encodeURIComponent(inc.id)}/updates`, { method: "POST", json: { status, body, impact, title, affected, nextUpdateAt, ...win } });
      void qc.invalidateQueries({ queryKey: KEY });
      onClose();
    } catch (e) {
      toast({ tone: "danger", title: maint ? "Couldn't save the maintenance" : "Couldn't save the incident", description: errorText(e) });
    }
  };
  const pickable = [
    ...(services.data?.environments ?? []).filter((e) => e.shown).flatMap((e) => e.services.filter((x) => x.shown).map((x) => ({ key: x.key, name: x.name, hint: e.name }))),
    ...(services.data?.showComponents ? services.data.components.filter((c) => c.shown).map((c) => ({ key: c.key, name: c.name, hint: "platform" })) : []),
  ];
  const toggle = (k: string) => setAffected((a) => (a.includes(k) ? a.filter((x) => x !== k) : [...a, k]));
  return (
    <Dialog
      open={!!editing}
      onOpenChange={(o) => !o && onClose()}
      title={isNew ? (maint ? "Schedule maintenance" : "Open an incident") : "Post an update"}
      description={
        maint
          ? "Shown on the public page as upcoming, then in progress and completed on schedule. Affected services show Maintenance while it runs."
          : "Shown on the public status page right away. Write for your users: what is affected and what you are doing."
      }
      footer={
        <Button variant="primary" disabled={!title.trim() || !body.trim() || badWindow} onClick={save}>
          {isNew ? (maint ? "Schedule" : "Publish") : "Post update"}
        </Button>
      }
    >
      <div className="flex flex-col gap-3">
        <Field label="Title" htmlFor="inc-title">
          <Input id="inc-title" value={title} onChange={(e) => setTitle(e.target.value)} placeholder={maint ? "Database upgrade" : "Deploys are slow"} />
        </Field>
        {maint && (
          <div className="grid grid-cols-2 gap-x-2">
            <Field label="Starts" htmlFor="inc-starts">
              <Input id="inc-starts" type="datetime-local" value={starts} onChange={(e) => setStarts(e.target.value)} />
            </Field>
            <Field label="Ends" htmlFor="inc-ends" error={badWindow && starts && ends ? "Ends after it starts" : undefined}>
              <Input id="inc-ends" type="datetime-local" value={ends} onChange={(e) => setEnds(e.target.value)} />
            </Field>
          </div>
        )}
        <Field label="Status">
          <Segmented aria-label="Status" value={status} onChange={setStatus} items={(maint ? MAINT_STATUSES : STATUSES).map((s) => ({ value: s, label: words(s) }))} />
        </Field>
        {!maint && (
          <Field label="Impact">
            <Segmented aria-label="Impact" value={impact} onChange={setImpact} items={(["none", "minor", "major", "critical"] as Impact[]).map((s) => ({ value: s, label: cap(s) }))} />
          </Field>
        )}
        <Field label="Affected" hint={affected.length ? `${affected.length} chosen: they are raised to the impact and linked from the update.` : "None chosen: it concerns the whole page."}>
          <div className="flex max-h-28 flex-wrap gap-1.5 overflow-y-auto">
            {services.isPending && <Skeleton className="h-7 w-40 rounded-full" />}
            {pickable.map((x) => {
              const on = affected.includes(x.key);
              return (
                <button
                  key={x.key}
                  type="button"
                  aria-pressed={on}
                  title={x.hint}
                  onClick={() => toggle(x.key)}
                  className={cn(
                    "k-ring h-7 rounded-full px-2.5 text-xs transition-[background-color,color,scale] duration-150 ease-out active:scale-[0.96]",
                    on ? "bg-accent text-white" : "bg-tint/[0.06] text-fg-muted hover:text-fg",
                  )}
                >
                  {x.name}
                </button>
              );
            })}
            {services.data && !pickable.length && <span className="text-xs text-fg-subtle">The page lists no services yet.</span>}
          </div>
        </Field>
        <Field label="Update" htmlFor="inc-body">
          <Textarea id="inc-body" value={body} onChange={(e) => setBody(e.target.value)} placeholder={maint ? "We are upgrading the database; expect a few seconds of failed requests." : "We are looking into slow builds on one node."} />
        </Field>
        {!maint && !closing && (
          <Field label="Next update in" hint="Shown on the page as a promise; it disappears once the time passes.">
            <Segmented aria-label="Next update in" value={next} onChange={setNext} items={NEXT} />
          </Field>
        )}
        {inc && inc.updates.length > 0 && (
          <ol className="flex flex-col gap-1.5 border-l border-line pl-3 text-xs text-fg-muted">
            {inc.updates.map((u, i) => (
              <li key={i}>
                <b className="font-medium text-fg">{words(u.status)}</b> · {u.body} <span className="text-fg-faint">{new Date(u.at).toLocaleString()}</span>
              </li>
            ))}
          </ol>
        )}
      </div>
    </Dialog>
  );
}
