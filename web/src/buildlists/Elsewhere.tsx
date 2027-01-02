// Build elsewhere (D495): one build of a service on a machine that is picked
// here. Every machine is there with what it has free; one that cannot build it
// says why. A click starts the build. The service and its build list stay as
// they are.
//
// Research: GitLab's stuck jobs and Buildkite's queues (people see that nothing
// fits, and not what each machine lacks), Coolify's build servers (chosen in the
// settings, so one build elsewhere means changing them twice), Railway (no cache
// is asked for again and again, and wanted for one build).
import { useQuery } from "@tanstack/react-query";
import { Copy, Hammer, Server } from "lucide-react";
import { useEffect, useState, useSyncExternalStore } from "react";
import { ApiError, api } from "@/api/api";
import { qk } from "@/api/queries";
import type { Deployment, EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { staleWhy } from "@/cache/service";
import { Checkbox } from "@/envs/parts";
import { bytes } from "@/lib/format";
import { cn } from "@/lib/cn";
import { titleOf } from "@/nodes/mesh-logic";
import { copy, errorText } from "@/panel/ops";
import { getSetting, useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { confirm } from "@/ui/confirm";
import { useContextMenu } from "@/ui/context-menu";
import { Dialog } from "@/ui/dialog";
import { Skeleton } from "@/ui/skeleton";
import { SpinnerFill } from "@/ui/spinners";
import { toast } from "@/ui/toast";
import { blk, buildListsApi, offers, type BuildElsewhereMachine } from "./api";
import { archTitle, quote, SERVER, took } from "./logic";
import { sentence } from "@/nodes/parts";

interface Ask {
  /** Counts up: each time it opens, nothing is ticked from the last time. */
  n: number;
  serviceId: string;
  name: string;
  /** What a build that failed said an old cache can cause. */
  stale: string;
}

let current: Ask | null = null;
let opened = 0;
const listeners = new Set<() => void>();
const set = (v: Ask | null) => {
  current = v;
  listeners.forEach((f) => f());
};
const subscribe = (f: () => void) => {
  listeners.add(f);
  return () => void listeners.delete(f);
};

export function openElsewhere(envId: string, serviceId: string, of?: Deployment) {
  const name = queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.resources.find((r) => r.id === serviceId)?.name ?? "this service";
  set({ n: ++opened, serviceId, name, stale: staleWhy(of?.message) });
}

export function BuildElsewhereHost() {
  const r = useSyncExternalStore(subscribe, () => current);
  const [last, setLast] = useState(r); // the last one stays while it animates out
  if (r && r !== last) setLast(r);
  useEffect(() => () => set(null), []); // it goes with its panel, and does not wait there for the next one
  const shown = r ?? last;
  return shown ? <Elsewhere key={shown.n} ask={shown} open={!!r} /> : null;
}

const called = (m: BuildElsewhereMachine) => (m.id === SERVER ? "the server" : m.name);

function Elsewhere({ ask, open }: { ask: Ask; open: boolean }) {
  const every = useSetting("ui.builds.machines_refresh");
  const q = useQuery({ queryKey: blk.elsewhere(ask.serviceId), queryFn: () => buildListsApi.elsewhere(ask.serviceId), enabled: open, staleTime: 0, refetchInterval: open && every, retry: false });
  const [fresh, setFresh] = useState(!!ask.stale);
  const [clear, setClear] = useState(false);
  const [busy, setBusy] = useState("");
  const [spin, setSpin] = useState(false);
  const v = q.data;

  const build = async (m: BuildElsewhereMachine) => {
    if (busy) return;
    setBusy(m.id);
    const t = setTimeout(() => setSpin(true), getSetting("ui.feedback.spinner_delay"));
    const send = (yes: boolean) => api.redeploy(ask.serviceId, fresh, { buildOn: m.id, clearCache: clear, confirm: yes });
    try {
      try {
        await send(false);
      } catch (e) {
        if (!(e instanceof ApiError) || e.code !== "confirmation_required") throw e;
        clearTimeout(t);
        setSpin(false);
        const ok = await confirm({ title: `Build this once on ${called(m)}?`, body: e.detail?.replace(/\s*Repeat the request with \S+$/, ""), confirmLabel: "Build there", approve: true });
        if (!ok) return;
        await send(true);
      }
      toast({ title: `${ask.name} builds on ${called(m)}`, description: m.waits ? sentence(m.reason ?? "It waits there first") : undefined, tone: "success" });
      if (current === ask) set(null);
    } catch (e) {
      toast({ title: `Couldn't build on ${called(m)}`, description: errorText(e), tone: "danger" });
      void q.refetch();
    } finally {
      clearTimeout(t);
      setSpin(false);
      setBusy("");
    }
  };

  return (
    <Dialog open={open} onOpenChange={(o) => !o && set(null)} title="Build elsewhere" description={`The next build of ${ask.name}, on a machine you pick.`}>
      {q.error && !v ? (
        <p role="alert" className="text-pretty text-danger">
          {errText(q.error)}
        </p>
      ) : v?.noBuild ? (
        <p className="text-pretty text-fg-muted">{sentence(v.noBuild)}</p>
      ) : (
        <>
          <ul aria-label="Machines" aria-busy={!v || undefined} className="-mx-2 flex flex-col">
            {v
              ? v.machines.map((m) => <Machine key={m.id} m={m} ask={ask} flags={`${fresh ? " --no-cache" : ""}${clear ? " --clear-cache" : ""}`} next={v.node === m.id ? v.listName : ""} busy={busy === m.id} spin={spin} blocked={!!busy} onPick={() => void build(m)} />)
              : Array.from({ length: offers()?.machines.length || 2 }, (_, i) => (
                  <li key={i} className="flex h-17 items-center px-2">
                    <Skeleton className="h-9 w-full" />
                  </li>
                ))}
          </ul>
          <div className="mt-2 flex flex-col gap-2 border-t border-line pt-3">
            <Option checked={clear} onChange={setClear} title="Clear build cache afterwards" text="Deletes there what only this service uses" />
            <Option checked={fresh} onChange={setFresh} title="Ignore build cache" text={ask.stale ? `The last build said: ${ask.stale}. Something old in the cache can cause this` : "Builds every step anew"} />
          </div>
        </>
      )}
    </Dialog>
  );
}

function Option({ checked, onChange, title, text }: { checked: boolean; onChange(v: boolean): void; title: string; text: string }) {
  return (
    // oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside
    <label className="flex cursor-pointer items-start gap-2.5 py-0.5">
      <span className="flex h-5 items-center">
        <Checkbox checked={checked} onChange={onChange} />
      </span>
      <span className="min-w-0 flex-1">
        <span className="block leading-5 text-fg">{title}</span>
        <span className="block text-2xs leading-4 text-pretty text-fg-subtle">{text}</span>
      </span>
    </label>
  );
}

/** "12GB of 16GB memory free, 6.2 of 8 processors free". */
const room = (m: BuildElsewhereMachine) =>
  [m.memoryFree >= 0 && `${bytes(m.memoryFree)} of ${bytes(m.memoryTotal)} memory`, m.cpuCores > 0 && `${m.cpuFree.toFixed(m.cpuFree < 10 ? 1 : 0)} of ${Math.round(m.cpuCores)} processors`].filter(Boolean).join(", ");

function Machine({ m, ask, flags, next, busy, spin, blocked, onPick }: { m: BuildElsewhereMachine; ask: Ask; flags: string; /** The list that would pick it now. */ next: string; busy: boolean; spin: boolean; blocked: boolean; onPick(): void }) {
  const free = room(m);
  const facts = [archTitle(m.architecture), free && `${free} free`, m.lastMs ? `last ${took(m.lastMs)}` : ""].filter(Boolean).join(" · ");
  const why = m.asks && m.usable && !m.waits ? "For services only. You are asked first" : (m.reason ?? "");
  const menu = useContextMenu(() => [
    { kind: "item", label: "Build here", icon: Hammer, disabled: m.usable ? false : sentence(m.reason ?? "It cannot build this"), onSelect: onPick },
    { kind: "separator" },
    { kind: "item", label: "Copy as a command", icon: Copy, onSelect: () => void copy(`kild redeploy ${quote(ask.name)} --build-on ${quote(m.name)}${flags}`, "the command") },
  ]);
  return (
    <li>
      <button
        type="button"
        // Not `disabled`: its reason has to be reachable with the keyboard too.
        aria-disabled={!m.usable || blocked || undefined}
        aria-busy={busy || undefined}
        onClick={() => m.usable && !blocked && onPick()}
        onContextMenu={menu}
        className={cn(
          // High enough for a reason, which may come or go while it is open.
          "k-ring flex min-h-17 w-full items-center gap-3 rounded-md px-2 py-2 text-left outline-none transition-[background-color,scale,opacity] duration-150 ease-out",
          m.usable ? "cursor-pointer hover:bg-tint/[0.05] active:scale-[0.99]" : "cursor-default opacity-60",
          blocked && !busy && "opacity-60",
        )}
      >
        <span className="relative grid size-8 shrink-0 place-items-center rounded-md bg-tint/[0.05] text-fg-muted">
          <Server size={15} strokeWidth={1.8} aria-hidden className={cn("transition-[opacity,scale] duration-150", busy && spin && "scale-75 opacity-0")} />
          {busy && spin && <SpinnerFill size={16} className="absolute text-fg" />}
        </span>
        <span className="min-w-0 flex-1">
          <span className="flex items-center gap-1.5">
            <span className="truncate font-medium text-fg">{titleOf(m.id, m.name)}</span>
            {m.emulated && m.usable && <Tag tone="warning">emulated</Tag>}
            {next && <Tag>picked by {next}</Tag>}
          </span>
          <span className="block text-2xs leading-4 text-pretty text-fg-subtle tabular">{facts}</span>
          {why && <span className={cn("block text-2xs leading-4 text-pretty", m.usable ? "text-warning" : "text-fg-muted")}>{sentence(why)}</span>}
        </span>
      </button>
    </li>
  );
}

function Tag({ tone, children }: { tone?: "warning"; children: React.ReactNode }) {
  return <span className={cn("max-w-40 shrink-0 truncate rounded-full px-1.5 text-[10px] leading-4 font-medium", tone ? "bg-warning/15 text-warning" : "bg-tint/[0.06] text-fg-muted")}>{children}</span>;
}
