// Settings, Sandboxes: the warm pool (D359). How many starts were warm, what
// waits on each machine and what it takes, one slider for machines that run
// ahead with its cost beside it before anything is saved, and the templates
// with the reason for each cold start. The slider is the row of its setting
// (GroupMeta.covers in SettingsScreen), so it has that row's menu and links.
import { useMutation, useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Box, Copy, Link2, MoreHorizontal, RotateCcw, Server, Trash2, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useRef, useState } from "react";
import { projectsQuery } from "@/api/queries";
import type { ComponentInstance } from "@/api/types";
import { gib } from "@/canvas/VolumeSize";
import { DocsLink } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { StateDot } from "@/nodes/parts";
import { useIsAdmin } from "@/nodes/queries";
import { componentsQuery } from "@/settings/components-card";
import { parseScope, settingPath } from "@/settings/links";
import { resetSetting, writeSetting } from "@/settings/screen-write";
import { SettingText } from "@/settings/SettingLink";
import { getSetting, putResolved, useResolvedSetting, useSetting, useSettingDef } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { Slider } from "@/ui/slider";
import { SpinnerTrace } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { Truncated } from "@/ui/tooltip";
import { copy } from "../actions";
import { poolApi, type PoolNode, type SandboxPool, type Template } from "./api";
import { BackendMessage } from "../BackendMessage";
import { backendWay, brokenWhy, costText, num, shortWhy, templateNotes, templateState, waitingText, warmStarts } from "./logic";
import { dropTemplate, putPool, readPool, usePool } from "./queries";

const RUNNING = "sandbox.pool.running";
const BACKEND = "sandbox.backend";
const FLAG = "flags.snapshots";
const GUIDE = "../site/src/content/docs/guides/warm-sandboxes.mdx";

/** focus: the settings a search or a link points at. */
export function PoolCard({ scope, focus }: { scope?: string; focus?: ReadonlySet<string> }) {
  const at = parseScope(scope)?.scope ?? "instance";
  const admin = useIsAdmin(); // undefined: not known yet
  const show = admin === true && at === "instance"; // it is about whole machines
  const q = usePool(show);
  const comps = useQuery({ ...componentsQuery, enabled: show }); // for BackendWay: drawn with the rest, so that nothing moves when it comes
  if (admin === false || at !== "instance") return null;
  // isFetched, not isPending: a list that failed is pending again while somebody asks for it once more.
  if (q.data && comps.isFetched) return <Pool p={q.data} list={comps.data} focused={!!focus?.has(RUNNING)} />;
  if (q.error)
    return (
      <div data-setting={RUNNING} className="flex items-center gap-3 px-4 py-3">
        <p role="alert" className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">
          Couldn't load the warm pool. <SettingText text={errText(q.error)} />
        </p>
        <Button size="sm" onClick={() => q.refetch()}>
          Try again
        </Button>
      </div>
    );
  // As tall as the card without templates, so that only those move something when it comes.
  return (
    <div data-setting={RUNNING} className="flex flex-col divide-y divide-line" aria-busy>
      <div className="flex h-[83px] flex-col justify-between px-4 py-3">
        <Skeleton className="h-5 w-56" />
        <Skeleton className="h-4 w-full" />
      </div>
      <div className="flex h-[99px] flex-col justify-between px-4 py-3">
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-4 w-2/3" />
      </div>
      <div className="flex h-[76px] flex-col justify-between px-4 py-3">
        <Skeleton className="h-4 w-20" />
        <Skeleton className="h-7 w-full" />
      </div>
    </div>
  );
}

function Pool({ p, list, focused }: { p: SandboxPool; list: ComponentInstance[] | undefined; focused: boolean }) {
  const flag = useResolvedSetting(FLAG)?.value;
  if (!p.enabled)
    return (
      <div data-setting={RUNNING} className="flex flex-col items-start gap-2 px-4 py-3">
        <h3 className="text-[13px] font-medium text-fg">No warm starts</h3>
        <p className="text-xs text-pretty text-fg-muted">
          <SettingText text={p.reason} /> <DocsLink href={`${GUIDE}#sandboxes-start-cold`} />
        </p>
        {/* Another backend would not help while warm starts are switched off themselves: the reason links to that switch. */}
        {p.snapshots > 0 && flag !== false && <BackendWay p={p} list={list} />}
      </div>
    );
  return (
    <div className="flex flex-col divide-y divide-line">
      <BackendWay p={p} list={list} />
      <div className="flex flex-col gap-3 px-4 py-3">
        <Starts p={p} />
        <ul aria-label="Machines" className="grid grid-cols-[fit-content(10rem)_minmax(0,1fr)_auto] gap-x-4 gap-y-2">
          {p.nodes.map((n) => (
            <NodeLine key={n.backend} n={n} p={p} list={list} />
          ))}
        </ul>
      </div>
      <Running p={p} focused={focused} />
      <Templates list={p.templates} />
    </div>
  );
}

/** Counts first, the share beside them. */
function Starts({ p }: { p: SandboxPool }) {
  const s = warmStarts(p);
  const spring = useSpring("gentle");
  const reduce = useReduce();
  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex items-center gap-2 text-[13px] text-fg">
        <Zap aria-hidden size={13} className="shrink-0 text-fg-muted" />
        <h3 className="flex-1 font-medium tabular-nums">{s.text}</h3>
        <span className="font-mono text-xs text-fg-muted tabular-nums">{s.share !== undefined && `${s.share}%`}</span>
      </div>
      <div aria-hidden className="h-1 overflow-hidden rounded-full bg-tint/[0.06]">
        <motion.div className="h-full origin-left rounded-full bg-live" initial={reduce ? false : { scaleX: 0 }} animate={{ scaleX: (s.share ?? 0) / 100 }} transition={spring} />
      </div>
    </div>
  );
}

/** One line for each machine: why fewer wait is said in it, so that nothing below moves while the pool fills. */
function NodeLine({ n, p, list }: { n: PoolNode; p: SandboxPool; list?: ComponentInstance[] }) {
  const navigate = useNavigate();
  const broken = brokenWhy(list, n.backend);
  const why = shortWhy(n, p);
  return (
    <li className="col-span-full grid grid-cols-subgrid items-center text-xs">
      <span className="flex min-w-0 items-center gap-2 text-fg">
        <Server aria-hidden size={13} className="shrink-0 text-fg-subtle" />
        <Truncated className="min-w-0">{n.name}</Truncated>
      </span>
      <Truncated className={cn("min-w-0 tabular-nums", broken ? "text-danger" : why ? "text-warning" : "text-fg-muted")}>
        {broken ? "MicroVMs do not work here" : `${waitingText(n)}${why ? `: ${why}` : ""}`}
      </Truncated>
      <span className="text-right text-fg-muted tabular-nums">
        Templates: {gib(n.sizeBytes)} of {gib(p.maxBytes)}
      </span>
      {broken && (
        <div className="col-span-full mt-2 flex items-start gap-3 rounded-md bg-danger/8 px-3 py-2.5 text-fg-muted">
          <div className="min-w-0 flex-1">
            <BackendMessage lead="Sandboxes on microVMs cannot start on this machine, warm or cold." text={broken} />
          </div>
          <Button size="xs" onClick={() => void navigate({ to: "/components/$id", params: { id: n.backend } })}>
            Open component
          </Button>
        </div>
      )}
    </li>
  );
}

/** Machines ready: moves at once, shows what it would take, saves once when the gesture is over. */
function Running({ p, focused }: { p: SandboxPool; focused: boolean }) {
  const r = useResolvedSetting(RUNNING);
  const def = useSettingDef(RUNNING);
  const known = r?.value ?? (r && def?.default); // a reset setting has no value until the server answers
  const saved = typeof known === "number" ? known : p.running;
  const [draft, setDraft] = useState<number | null>(null);
  const [text, setText] = useState<string | null>(null);
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  const value = draft ?? saved;
  const max = def?.max ?? 100;
  const sliderMax = Math.min(max, useSetting("ui.sandboxes.pool_slider_max")); // more can be typed
  const save = useMutation({
    mutationFn: (running: number) => poolApi.set({ running }),
    scope: { id: RUNNING }, // one after another, so the last choice is the last one written
    onSuccess: (next, running) => {
      putPool(next);
      putResolved({ key: RUNNING, value: running, source: "override", ref: { scope: "instance" } });
    },
    onError: (e) => toast({ title: "Couldn't change how many machines are ready", description: errText(e), tone: "danger" }),
    // A newer choice made meanwhile stays.
    onSettled: (_, __, running) => setDraft((d) => (d === running ? null : d)),
  });
  const move = (v: number) => {
    clearTimeout(timer.current);
    setDraft(v);
  };
  // Not cancelled when the card goes: what was chosen is saved.
  const commit = (v: number) => {
    move(v);
    timer.current = setTimeout(() => save.mutate(v), getSetting("ui.settings.debounce"));
  };
  const type = (t: string) => {
    setText(null);
    const n = Math.round(Number(t));
    if (!t.trim() || !Number.isFinite(n)) return;
    const v = Math.min(max, Math.max(0, n));
    if (v !== value) commit(v);
  };
  const menu = useContextMenu(() => [
    {
      kind: "item",
      label: "Reset to default",
      icon: RotateCcw,
      disabled: r?.locked ? `Set by ${r.locked}` : r?.source === "override" ? false : "Already the default",
      onSelect: () => void resetSetting(RUNNING, { scope: "instance" }),
    },
    { kind: "separator" },
    { kind: "item", label: "Copy key", icon: Copy, onSelect: () => copy(RUNNING, "Key") },
    { kind: "item", label: "Copy link to this setting", icon: Link2, onSelect: () => copy(location.origin + settingPath(RUNNING), "Link") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut: the slider and the field reach every value
    <div
      onContextMenu={menu}
      data-setting={RUNNING}
      className={cn("flex flex-col gap-1.5 px-4 py-3 transition-shadow duration-500", focused && "shadow-[inset_0_0_0_1.5px_color-mix(in_oklab,var(--color-accent),transparent_40%)]")}
    >
      <div className="flex items-center gap-6">
        <div className="min-w-0 flex-1">
          <h3 className="text-[13px] text-fg">Machines ready</h3>
          <p className="text-xs text-pretty text-fg-subtle">Per template, running before anybody asks for them.</p>
        </div>
        <div inert={!!r?.locked} className={cn("flex w-72 shrink-0 items-center gap-3 transition-opacity", r?.locked && "opacity-50")}>
          <Slider
            aria-label="Machines ready"
            className="flex-1 [&>span:last-child]:hidden"
            min={0}
            max={sliderMax}
            value={Math.min(value, sliderMax)}
            valueText={(v) => `${v === sliderMax ? Math.max(v, value) : v} per template. ${costText(p, v === sliderMax ? Math.max(v, value) : v)}`}
            onChange={move}
            onCommit={commit}
          />
          <Input
            id={`setting-${RUNNING}`}
            type="number"
            inputMode="numeric"
            aria-label="Machines ready, as a number"
            min={0}
            max={max}
            className="h-7 w-16 text-right font-mono text-xs tabular"
            value={text ?? String(value)}
            onChange={(e) => setText(e.target.value)}
            onBlur={(e) => text !== null && type(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") type(e.currentTarget.value);
              if (e.key === "Escape") setText(null);
            }}
          />
        </div>
      </div>
      {/* Two lines are kept, so the words change while dragging and nothing moves. */}
      <p data-cost className="min-h-8 text-xs leading-4 text-pretty text-fg-muted tabular-nums">
        {r?.locked ? `Set by ${r.locked}; change it there.` : <SettingText text={costText(p, value)} />}
      </p>
    </div>
  );
}

function Templates({ list }: { list: Template[] }) {
  const [all, setAll] = useState(false);
  const few = useSetting("ui.sandboxes.pool_templates");
  const envs = useQuery(projectsQuery).data;
  const shown = all ? list : list.slice(0, few);
  const where = (t: Template) => {
    if (!envs) return "";
    const env = envs.environments.find((e) => e.id === t.environmentId);
    if (!env) return "A deleted environment";
    const project = envs.projects.find((x) => x.id === env.projectId);
    return project ? `${project.name}, ${env.name}` : env.name;
  };
  return (
    <div className="flex flex-col gap-1 py-3">
      <h3 className="px-4 text-xs font-medium text-fg-muted">Templates</h3>
      {list.length === 0 ? (
        <p className="px-4 text-xs text-pretty text-fg-subtle">None yet. The first sandbox of an image starts cold, and a template is made from it in the background. The next ones start from that.</p>
      ) : (
        <ul>
          <AnimatePresence initial={false}>
            {shown.map((t) => (
              <TemplateRow key={t.id} t={t} where={where(t)} />
            ))}
          </AnimatePresence>
        </ul>
      )}
      {list.length > few && (
        <Button size="xs" variant="ghost" className="mx-2 self-start" aria-expanded={all} onClick={() => setAll(!all)}>
          {all ? "Show fewer" : `Show all ${list.length}`}
        </Button>
      )}
    </div>
  );
}

const NOTE = { danger: "text-danger", warning: "text-warning", quiet: "text-fg-subtle" } as const;

function TemplateRow({ t, where }: { t: Template; where: string }) {
  const spring = useSpring("snappy");
  const entries: MenuEntry[] = [
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => copy(t.id, "Template id") },
    { kind: "item", label: "Copy image", icon: Copy, onSelect: () => copy(t.image, "Image") },
    { kind: "separator" },
    { kind: "item", label: "Delete template…", icon: Trash2, danger: true, onSelect: () => void deleteTemplate(t).catch(() => {}) },
  ];
  const menu = useContextMenu(() => entries);
  const making = t.state === "making" || t.making;
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; the … button has the same entries */}
      <div onContextMenu={menu} data-template={t.id} className="flex items-start gap-3 px-4 py-2 transition-colors duration-150 hover:bg-tint/[0.03]">
        <span className="mt-0.5 grid size-3.5 shrink-0 place-items-center">
          {making ? <SpinnerTrace size={14} className="text-building" /> : <StateDot tone={t.state === "failed" ? "crashed" : "live"} />}
        </span>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <div className="flex items-baseline gap-3">
            <Truncated className="min-w-0 flex-1 font-mono text-xs text-fg">{t.image}</Truncated>
            <span className={cn("shrink-0 text-xs tabular-nums", t.state === "failed" ? "text-danger" : "text-fg-muted")}>{templateState(t)}</span>
          </div>
          <div className="flex min-h-4 items-baseline gap-3 text-2xs leading-4 text-fg-subtle tabular-nums">
            <Truncated className="min-w-0 flex-1">
              {[`${t.cpu} vCPU, ${gib(t.memoryBytes)}`, where, t.nodeName && `on ${t.nodeName}`].filter(Boolean).join(" · ")}
            </Truncated>
            <span className="shrink-0">{[`${num(t.served)} warm, ${num(t.missed)} cold`, t.sizeBytes > 0 && gib(t.sizeBytes), t.madeAt && `made ${ago(t.madeAt)}`].filter(Boolean).join(" · ")}</span>
          </div>
          {templateNotes(t).map((n) => (
            <p key={n.text} className={cn("text-2xs leading-4 text-pretty select-text", NOTE[n.tone])}>
              <SettingText text={n.text} />
              {n.tone !== "quiet" && <> <DocsLink href={`${GUIDE}#a-template-is-not-made-or-few-machines-wait`}>What to do</DocsLink></>}
            </p>
          ))}
        </div>
        <DropdownMenu align="end" entries={entries} trigger={<IconButton label={`More for ${t.image}`} size="icon-sm" icon={MoreHorizontal} />} />
      </div>
    </motion.li>
  );
}

async function deleteTemplate(t: Template) {
  const ok = await confirm({
    title: "Delete this template?",
    body: `${t.image}, ${gib(t.memoryBytes)}. Its files and the machines that wait on it go. Sandboxes that started from it go on. The next sandbox of its kind starts cold, and a new template is made from it.`,
    confirmLabel: "Delete template",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(poolApi.removeTemplate(t.id), {
    loading: "Deleting the template…",
    success: () => (dropTemplate(t.id), void readPool(), { title: "Template deleted", description: t.image }),
    error: "Couldn't delete the template",
  });
}

/** What stands between here and warm starts, when it is the backend: the button that changes it, or where to add one. */
function BackendWay({ p, list }: { p: SandboxPool; list: ComponentInstance[] | undefined }) {
  const set = useResolvedSetting(BACKEND)?.value;
  const navigate = useNavigate();
  if (!list) return null;
  const way = backendWay(list, typeof set === "string" ? set : "", p.nodes.map((n) => n.backend));
  if (!way || (p.enabled && !way.used)) return null;
  const { to, off, used } = way;
  const name = list.find((c) => c.id === used)?.name ?? used;
  const pick = async () => {
    if (!to) return;
    const ok = await confirm({
      title: "Use microVMs for new sandboxes?",
      body: `This sets sandbox.backend to ${to.id}. New sandboxes then run in microVMs, each with a kernel of its own, and start from templates. The ones there are stay where they are. New dev boxes are refused while it is set, because they do not run in microVMs. It needs KVM (/dev/kvm) on the machine they run on.`,
      confirmLabel: "Use microVMs",
    });
    if (ok && (await writeSetting(BACKEND, to.id, undefined, { scope: "instance" }))) {
      toast({ title: "New sandboxes run in microVMs", tone: "success" });
      void readPool();
    }
  };
  return (
    <div className={cn("flex items-center gap-3", p.enabled && "px-4 py-3")}>
      {p.enabled && (
        <p className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">
          <SettingText text={`New sandboxes run on ${name}, which starts every one of them cold. Set sandbox.backend to a c/microvm instance to start from templates.`} />
        </p>
      )}
      {to ? (
        <Button size="sm" icon={Zap} onClick={pick}>
          Use microVMs for sandboxes
        </Button>
      ) : (
        <Button size="sm" icon={Box} onClick={() => void (off ? navigate({ to: "/components/$id", params: { id: off.id } }) : navigate({ to: "/components", hash: "add" }))}>
          {off ? "Turn on c/microvm in Components" : "Add c/microvm in Components"}
        </Button>
      )}
    </div>
  );
}
