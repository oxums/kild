// Settings › kild connect, at an environment's scope (?scope=environment:<id>):
// the switch, the modes, the command to copy, why ports mode can't work now,
// and the devices connected right now with Revoke in the row and its context
// menu. At any other scope the two settings show as plain rows, with a way to
// open an environment.
//
// Research it follows:
// - Tailscale's Machines list (tailscale.com/kb/1372/machines-page): one dense
//   row per device, owner and OS under the name, a green "Connected" dot or
//   "last seen" as a relative time with the exact time on hover, actions in a
//   row menu, removal confirmed.
// - Fly's `fly proxy` and Railway's TCP proxy / `railway connect`: the one
//   command to run, copyable in place, rather than a wall of docs.
// - NN/g on relative timestamps: relative for scanning, absolute in a tooltip.
// - Changing numbers sit in fixed-width tabular columns so a row never moves
//   (fix-layout-shift skill), rows enter and leave with a height spring (as the
//   share links list does).
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Ban, Copy, Flag, Laptop, Network, Terminal, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useState, type ReactNode } from "react";
import { projectsQuery } from "@/api/queries";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { ago } from "@/lib/format";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { parseScope } from "@/settings/links";
import { writeSetting } from "@/settings/screen-write";
import { SettingText } from "@/settings/SettingLink";
import { resolvedSetting, useResolvedSetting, useSettingDef } from "@/settings/store";
import type { SettingDef } from "@/settings/types";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Skeleton } from "@/ui/skeleton";
import { Switch } from "@/ui/switch";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { connectApi, connectKey, useConnect, useHeartbeatMs } from "./api";
import { allows, CONNECT_KEYS, commandFor, cutOff, deviceList, isLive, ownerOf, seenLabel, SETTING_ENABLED, SETTING_MODES, TICK_MS, traffic, until } from "./logic";
import type { ConnectInfo, ConnectModes, ConnectPeerView } from "./types";

export { CONNECT_KEYS, Laptop as ConnectIcon };

const MODES: { value: ConnectModes; label: string; hint: string }[] = [
  { value: "ports", label: "Ports", hint: "Services as local ports through the SSH gateway. No admin rights needed on the laptop." },
  { value: "tunnel", label: "Tunnel", hint: "A WireGuard tunnel into the network, with .internal names. Linux and macOS, needs root." },
  { value: "both", label: "Both", hint: "Either one: the CLI picks with --mode." },
];

const ring = "shadow-[inset_0_0_0_2px_color-mix(in_oklab,var(--color-accent),transparent_60%)]";

/** The current time, ticking while mounted (one timer for the whole list). */
function useNow(ms: number) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), ms);
    return () => clearInterval(t);
  }, [ms]);
  return now;
}

export function ConnectSettingsCard({
  scope,
  focus,
  row,
  onScopeChange,
}: {
  scope?: string;
  focus?: ReadonlySet<string>;
  /** Draws a setting's plain row (the Settings screen's own). */
  row: (def: SettingDef) => ReactNode;
  onScopeChange?: (scope: string | undefined) => void;
}) {
  const ref = parseScope(scope);
  if (ref?.scope === "environment" && ref.id) return <EnvConnect key={ref.id} envId={ref.id} focus={focus} />;
  return <OtherScope row={row} focus={focus} onScopeChange={onScopeChange} />;
}

// ---- any scope but an environment: the defaults, and a way into one ----

function OtherScope({ row, focus, onScopeChange }: { row: (def: SettingDef) => ReactNode; focus?: ReadonlySet<string>; onScopeChange?: (scope: string | undefined) => void }) {
  const p = useQuery(projectsQuery);
  const names = new Map((p.data?.projects ?? []).map((x) => [x.id, x.name]));
  const envs: MenuEntry[] = (p.data?.environments ?? []).map((e) => ({
    kind: "item",
    label: `${names.get(e.projectId) ?? e.projectId} / ${e.name}`,
    icon: Network,
    onSelect: () => onScopeChange?.(`environment:${e.id}`),
  }));
  return (
    <div className="flex flex-col">
      {CONNECT_KEYS.map((k) => (
        <PlainRow key={k} k={k} row={row} focus={focus} />
      ))}
      <div className="flex items-center gap-3 border-t border-line px-4 py-2.5">
        <p className="min-w-0 flex-1 text-xs text-pretty text-fg-muted">
          These are the defaults. Each environment turns kild connect on for itself and lists its connected devices there.
        </p>
        <DropdownMenu
          align="end"
          entries={envs.length ? envs : [{ kind: "item", label: "No environments yet", disabled: "Create a project first", onSelect: () => {} }]}
          trigger={
            <Button size="xs" icon={Network} disabled={!onScopeChange}>
              Open an environment…
            </Button>
          }
        />
      </div>
    </div>
  );
}

function PlainRow({ k, row, focus }: { k: string; row: (def: SettingDef) => ReactNode; focus?: ReadonlySet<string> }) {
  const def = useSettingDef(k);
  if (!def) return null;
  return <div className={cn("rounded-sm transition-shadow duration-500", focus?.has(k) && ring)}>{row(def)}</div>;
}

// ---- an environment ----

function EnvConnect({ envId, focus }: { envId: string; focus?: ReadonlySet<string> }) {
  const q = useConnect(envId);
  const env = useQuery({ ...projectsQuery, select: (d) => d.environments.find((e) => e.id === envId) }).data;
  const envName = env?.name ?? "this environment";

  if (q.isPending)
    return (
      <div className="flex flex-col gap-2 px-4 py-3" aria-busy>
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-8 w-2/3" />
        <Skeleton className="h-12 w-full" />
      </div>
    );
  if (q.isError)
    return (
      <div className="px-4 py-3">
        <ErrorNote text={`Couldn't load kild connect for ${envName}. ${errorText(q.error)}`} />
      </div>
    );
  if (!q.data.available) return <Unavailable projectId={env?.projectId} />;
  return <Ready envId={envId} envName={envName} info={q.data} focus={focus} />;
}

function Unavailable({ projectId }: { projectId?: string }) {
  const navigate = useNavigate();
  return (
    <div className="px-4 py-3">
      <output className="k-rise flex items-start gap-2 rounded-md bg-warning/10 px-2.5 py-2 text-[13px] text-pretty text-warning">
        <TriangleAlert size={14} className="mt-0.5 shrink-0" aria-hidden />
        <p className="min-w-0 flex-1">
          kild connect is off for this project. An admin turned the <span className="font-mono">flags.connect</span> flag off, so no environment here can be joined. Turn it on in Flags, or
          run <span className="font-mono">kild config set flags.connect true</span>.
        </p>
        <Button size="xs" icon={Flag} className="-my-0.5 shrink-0" onClick={() => void navigate({ to: "/flags", search: projectId ? { project: projectId } : {} })}>
          Open Flags
        </Button>
      </output>
    </div>
  );
}

function Ready({ envId, envName, info, focus }: { envId: string; envName: string; info: ConnectInfo; focus?: ReadonlySet<string> }) {
  const qc = useQueryClient();
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const switchId = useId();
  const devices = info.devices ?? [];
  const lockedOn = useResolvedSetting(SETTING_ENABLED)?.locked;
  const lockedModes = useResolvedSetting(SETTING_MODES)?.locked;

  const write = async (key: string, value: unknown, patch: Partial<ConnectInfo>) => {
    qc.setQueryData<ConnectInfo>(connectKey(envId), (i) => (i ? { ...i, ...patch } : i));
    // writeSetting rolls back and toasts (what the server said) when it refuses; the refetch restores the truth either way.
    await writeSetting(key, value, resolvedSetting(key), { scope: "environment", id: envId });
    void qc.invalidateQueries({ queryKey: connectKey(envId) });
  };

  const setEnabled = async (on: boolean) => {
    const cut = cutOff(devices, on, info.modes);
    if (
      cut.length &&
      !(await confirm({
        title: `Turn off kild connect for ${envName}?`,
        body: `${deviceList(cut)} ${cut.length === 1 ? "is" : "are"} disconnected at the next sweep, and nobody can connect until it is on again. Their CLI says why.`,
        confirmLabel: "Turn off",
        danger: true,
      }))
    )
      return;
    await write(SETTING_ENABLED, on, { enabled: on });
  };

  const setModes = async (m: ConnectModes) => {
    if (m === info.modes) return;
    const cut = cutOff(devices, info.enabled, m);
    if (
      cut.length &&
      !(await confirm({
        title: m === "both" ? "Change the modes?" : `Allow only ${m} mode?`,
        body: `${deviceList(cut)} ${cut.length === 1 ? "uses" : "use"} the other mode and ${cut.length === 1 ? "is" : "are"} disconnected at the next sweep. Their CLI says why and how to connect with --mode ${m === "tunnel" ? "tunnel" : "ports"}.`,
        confirmLabel: "Change modes",
        danger: true,
      }))
    )
      return;
    await write(SETTING_MODES, m, { modes: m });
  };

  const hint = MODES.find((x) => x.value === info.modes)?.hint ?? "";
  const showList = info.enabled || devices.length > 0;

  return (
    <div className="flex flex-col">
      <div data-setting={SETTING_ENABLED} className={cn("flex items-center gap-3 rounded-sm px-4 py-2.5 transition-shadow duration-500", focus?.has(SETTING_ENABLED) && ring)}>
        <div className="flex min-w-0 flex-1 flex-col gap-0.5">
          <label htmlFor={switchId} className="text-[13px] text-fg">
            Allow kild connect
          </label>
          <p className="text-xs text-pretty text-fg-muted">
            People with edit rights join {envName}'s network from their computer. A protected environment also needs its explicit grant.
          </p>
        </div>
        <Tip content={lockedOn ? `Locked: ${lockedOn}` : info.enabled ? "On" : "Off"}>
          <span className="flex">
            <Switch id={switchId} checked={info.enabled} disabled={!!lockedOn} onCheckedChange={(v) => void setEnabled(v)} />
          </span>
        </Tip>
      </div>

      <AnimatePresence initial={false}>
        {info.enabled && (
          <motion.div
            key="on"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="flex flex-col gap-2.5 px-4 pt-1 pb-3">
              <div data-setting={SETTING_MODES} className={cn("flex items-center gap-3 rounded-sm transition-shadow duration-500", focus?.has(SETTING_MODES) && ring)}>
                <Segmented
                  size="sm"
                  aria-label="Connect modes"
                  value={info.modes}
                  onChange={(m) => void setModes(m)}
                  items={MODES.map((m) => ({ value: m.value, label: m.label, title: m.hint, disabled: lockedModes ? `Locked: ${lockedModes}` : undefined }))}
                />
                {/* Two lines reserved, and the hints crossfade in place: switching modes never moves what's below. */}
                <div className="relative h-8 min-w-0 flex-1">
                  <AnimatePresence initial={false} mode="popLayout">
                    <motion.p
                      key={info.modes}
                      initial={{ opacity: 0, filter: reduce ? "none" : "blur(2px)" }}
                      animate={{ opacity: 1, filter: "blur(0px)" }}
                      exit={{ opacity: 0, filter: reduce ? "none" : "blur(2px)" }}
                      transition={spring}
                      className="absolute inset-0 line-clamp-2 flex items-center text-2xs text-pretty text-fg-subtle"
                    >
                      {hint}
                    </motion.p>
                  </AnimatePresence>
                </div>
              </div>

              <CommandRow info={info} />

              {info.gateway && info.modes !== "tunnel" && (
                <output className="k-rise flex items-start gap-2 rounded-md bg-warning/10 px-2.5 py-2 text-xs text-pretty text-warning">
                  <TriangleAlert size={13} className="mt-px shrink-0" aria-hidden />
                  <span>
                    <span className="font-medium">Ports mode can't connect right now. </span>
                    <SettingText text={info.gateway} />
                    {info.modes === "both" && " Tunnel mode still works: kild connect --mode tunnel."}
                  </span>
                </output>
              )}

              {info.tunnel && allows(info.modes, "tunnel") && (
                <div className="flex h-6 items-center gap-2 text-2xs text-fg-subtle">
                  <span>WireGuard endpoint</span>
                  <span className="font-mono text-fg-muted">{info.tunnel}</span>
                  <span className="text-fg-faint">UDP; open it in the node's firewall</span>
                  <CopyButton text={info.tunnel} what="WireGuard endpoint" className="-my-1" />
                </div>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <AnimatePresence initial={false}>
        {showList && (
          <motion.div
            key="list"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <Devices envId={envId} envName={envName} info={info} devices={devices} />
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

function CommandRow({ info }: { info: ConnectInfo }) {
  const cmd = commandFor(info);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy command", icon: Copy, onSelect: () => void copy(cmd, "command") },
    { kind: "separator" },
    {
      kind: "item",
      label: "Copy for ports mode",
      icon: Terminal,
      disabled: allows(info.modes, "ports") ? false : "Ports mode is off here",
      onSelect: () => void copy(commandFor(info, "ports"), "command"),
    },
    {
      kind: "item",
      label: "Copy for tunnel mode",
      icon: Network,
      disabled: allows(info.modes, "tunnel") ? false : "Tunnel mode is off here",
      onSelect: () => void copy(commandFor(info, "tunnel"), "command"),
    },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the copy button and the menu do the same
    <div onContextMenu={menu} className="flex h-8 items-center gap-2 rounded-sm bg-bg/50 pr-1 pl-2.5 shadow-[inset_0_0_0_1px_var(--color-line)]">
      <span aria-hidden className="font-mono text-xs text-fg-faint select-none">
        $
      </span>
      <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={cmd}>
        {cmd}
      </code>
      <CopyButton text={cmd} what="command" />
    </div>
  );
}

// ---- devices ----

function Devices({ envId, envName, info, devices }: { envId: string; envName: string; info: ConnectInfo; devices: ConnectPeerView[] }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const now = useNow(TICK_MS);
  const heartbeat = useHeartbeatMs();
  return (
    <section aria-labelledby="connect-devices-h" className="flex flex-col gap-1.5 border-t border-line px-4 pt-2.5 pb-3">
      <header className="flex h-5 items-center gap-2">
        <h3 id="connect-devices-h" className="text-xs font-medium text-fg-muted">
          Devices
        </h3>
        <span className="font-mono text-2xs text-fg-subtle tabular-nums">{devices.length}</span>
      </header>
      {devices.length === 0 ? (
        <div className="flex h-12 items-center gap-2 rounded-sm px-3 text-xs text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">
          <Laptop size={13} className="shrink-0" aria-hidden />
          <span className="shrink-0">No devices connected. Run</span>
          <code className="min-w-0 truncate font-mono text-fg-muted" title={commandFor(info)}>
            {commandFor(info)}
          </code>
          <span className="shrink-0">to join.</span>
        </div>
      ) : (
        <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {devices.map((d) => (
              <motion.li
                key={d.id}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
              >
                <DeviceRow d={d} now={now} heartbeat={heartbeat} envId={envId} envName={envName} canManage={info.canManage} />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}
    </section>
  );
}

function DeviceRow({ d, now, heartbeat, envId, envName, canManage }: { d: ConnectPeerView; now: number; heartbeat: number; envId: string; envName: string; canManage: boolean }) {
  const qc = useQueryClient();
  const live = isLive(d.lastSeenAt, now, heartbeat);
  const t = traffic(d);
  const owner = ownerOf(d);
  const blocked = d.mine || canManage ? false : "Only its owner, or someone who manages this environment, can revoke it";
  const verb = d.mine ? "Disconnect" : "Revoke";

  const revoke = async () => {
    if (blocked) return;
    const ok = await confirm({
      title: d.mine ? `Disconnect ${d.device}?` : `Revoke ${owner}'s ${d.device}?`,
      body: d.mine
        ? `${d.device} loses access to ${envName} at once. Its kild connect says it was disconnected; run it again to reconnect.`
        : `${d.device} loses access to ${envName} at once, and ${owner}'s kild connect tells them you revoked it. They can connect again while they have edit rights here; remove those to keep them out.`,
      confirmLabel: verb,
      danger: true,
    });
    if (!ok) return;
    try {
      await connectApi.revoke(d.id);
      qc.setQueryData<ConnectInfo>(connectKey(envId), (i) => (i ? { ...i, devices: (i.devices ?? []).filter((x) => x.id !== d.id) } : i));
      toast({ tone: "success", title: d.mine ? "Disconnected" : "Device revoked", description: `${d.device} (${owner})` });
    } catch (e) {
      toast({ tone: "danger", title: `Couldn't ${verb.toLowerCase()} ${d.device}`, description: errorText(e) });
      void qc.invalidateQueries({ queryKey: connectKey(envId) });
    }
  };

  const tunnelOnly = d.mode === "tunnel" ? false : "Ports-mode devices have no tunnel address";
  const menu: MenuEntry[] = [
    { kind: "item", label: `${verb}…`, icon: Ban, danger: true, disabled: blocked, onSelect: () => void revoke() },
    { kind: "separator" },
    { kind: "item", label: "Copy device id", icon: Copy, onSelect: () => void copy(d.id, "device id") },
    { kind: "item", label: "Copy address", icon: Network, disabled: d.address ? false : tunnelOnly || "No address yet", onSelect: () => void copy(d.address!, "address") },
    { kind: "item", label: "Copy public key", icon: Copy, disabled: d.publicKey ? false : tunnelOnly || "No key yet", onSelect: () => void copy(d.publicKey!, "public key") },
  ];

  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the context menu repeats the row's buttons
    <div className="group/row flex h-12 items-center gap-3 pr-1.5 pl-3" onContextMenu={(e) => openContextMenu(e, menu)}>
      <span className="grid size-7 shrink-0 place-items-center rounded-sm bg-surface-3 text-fg-muted">
        <Laptop size={14} aria-hidden />
      </span>
      <div className="flex min-w-0 flex-1 flex-col">
        <span className="flex min-w-0 items-center gap-1.5 text-xs text-fg">
          <span className="truncate font-medium">{d.device}</span>
          <ModeBadge mode={d.mode} />
        </span>
        <span className="truncate text-2xs text-fg-subtle">
          {[owner, d.system, d.address].filter(Boolean).join(" · ")}
          <Tip content={`Connected ${new Date(d.createdAt).toLocaleString()}`}>
            <span> · since {ago(d.createdAt, now)}</span>
          </Tip>
        </span>
      </div>
      <Tip content={d.lastSeenAt ? `Last heartbeat ${new Date(d.lastSeenAt).toLocaleString()}` : "No heartbeat yet"}>
        <span className={cn("flex w-[10ch] shrink-0 items-center justify-end gap-1.5 text-2xs tabular-nums", live ? "text-live" : "text-fg-subtle")}>
          <LiveDot live={live} />
          {seenLabel(d.lastSeenAt, now, heartbeat)}
        </span>
      </Tip>
      <Tip content={`${t.in} from the device into ${envName}, ${t.out} back to it`}>
        <span className="flex w-[17ch] shrink-0 justify-end gap-2 font-mono text-2xs tabular-nums">
          <span className="text-net-in">↓{t.in}</span>
          <span className="text-net-out">↑{t.out}</span>
        </span>
      </Tip>
      <Tip content={`Ends ${new Date(d.expiresAt).toLocaleString()}; the CLI renews it while it runs`}>
        <span className="w-[7ch] shrink-0 text-right font-mono text-2xs text-fg-muted tabular-nums">{until(d.expiresAt, now)}</span>
      </Tip>
      <IconButton size="icon-sm" label={blocked || `${verb}…`} icon={Ban} disabled={!!blocked} onClick={revoke} className="hover:not-disabled:text-danger" />
    </div>
  );
}

function ModeBadge({ mode }: { mode: ConnectPeerView["mode"] }) {
  return (
    <span className={cn("shrink-0 rounded-full px-1.5 py-px text-2xs leading-none font-medium", mode === "tunnel" ? "bg-accent/12 text-accent" : "bg-tint/[0.07] text-fg-muted")}>
      {mode === "tunnel" ? "Tunnel" : "Ports"}
    </span>
  );
}

/** Green with a soft pulse while heartbeats arrive, grey once they stop. */
function LiveDot({ live }: { live: boolean }) {
  return (
    <span aria-hidden className="relative inline-flex size-1.5 shrink-0">
      {live && <span className="absolute inset-0 rounded-full bg-live opacity-60 motion-safe:animate-ping" />}
      <span className={cn("relative size-1.5 rounded-full transition-colors duration-300", live ? "bg-live" : "bg-old")} />
    </span>
  );
}
