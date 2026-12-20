// Settings › Networking › Domains and DNS (D201): the connected DNS providers
// (dns/* components) with the zones each reaches, each provider's error with
// its fix and the least permission that is enough; a zone two providers hold
// gets a picker (Kild writes nothing there until one is picked); and the
// records that need a person: in the way (conflict), changed by hand (drift,
// with Repair after a confirmation) and deletions still to do (orphan).
// Providers are added and configured through the components UI (Connect a
// provider opens its add form); nothing here holds credentials.
//
// Research it follows:
// - Vercel's domains page and its custom-domain block: one status per domain,
//   the exact record to fix it, checked again on its own and on demand.
// - Netlify DNS and Railway's custom domain panel: the records listed with a
//   copy button each, the provider's own record form mirrored.
// - Domain Connect (IETF draft-ietf-dconn-domainconnect): records shown and
//   consented to before a provider writes them; least privilege per provider.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { AlertTriangle, ChevronDown, Copy, ExternalLink, Globe, ListTree, Plug, Plus, RefreshCw, ShieldCheck, Wrench } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { ApiError } from "@/api/api";
import type { ComponentInstance } from "@/api/types";
import { ErrorNote } from "@/envs/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { copy, errorText } from "@/panel/ops";
import { componentsQuery } from "@/settings/components-card";
import { SettingText } from "@/settings/SettingLink";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { DropdownMenu } from "@/ui/dropdown";
import type { MenuEntry } from "@/ui/menu-types";
import { Skeleton } from "@/ui/skeleton";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { dnsApi, dnsKey, type DnsDriftItem, type DnsZones } from "./api";
import { pickProvider, repairDns } from "./actions";
import { DRIFT_WORD, groupZones, permissionOf, providerLabel, PROVIDERS, type ProviderGroup, type ProviderZone, zoneLine } from "./logic";
import { RecordsSheet } from "./RecordsSheet";

export function DnsSettingsCard() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const zones = useQuery({ queryKey: dnsKey.zones, queryFn: () => dnsApi.zones(), retry: false });
  const drift = useQuery({ queryKey: dnsKey.drift, queryFn: () => dnsApi.drift(), retry: false, enabled: zones.isSuccess });
  const comps = useQuery(componentsQuery);
  const [sheet, setSheet] = useState<string | null>(null);
  // Which provider was picked for a zone two hold, this visit (the API keeps the choice but doesn't list it).
  const [picked, setPicked] = useState<Record<string, string>>({});

  const instances = (comps.data ?? []).filter((c) => c.kind === "dns");
  const groups = zones.data ? groupZones(zones.data.zones, zones.data.errors, instances) : [];
  const refresh = async () => {
    try {
      qc.setQueryData<DnsZones>(dnsKey.zones, await dnsApi.zones(true));
      void qc.invalidateQueries({ queryKey: dnsKey.drift });
    } catch (e) {
      toast({ title: "Couldn't ask the DNS providers", description: errorText(e), tone: "danger" });
    }
  };
  const connect = (component?: string) => void navigate({ to: "/components", hash: component ? `add=${component}` : "add" });
  const connectMenu: MenuEntry[] = [
    ...PROVIDERS.map((p) => ({ kind: "item" as const, label: p.label, icon: Globe, onSelect: () => connect(p.id) })),
    { kind: "separator" },
    { kind: "item", label: "All components…", icon: Plus, onSelect: () => connect() },
  ];
  const pick = async (zone: string, instance: string, name: string) => {
    if (await pickProvider(zone, instance, name)) setPicked((p) => ({ ...p, [zone]: instance }));
  };

  const head = (
    <div className="flex flex-wrap items-center gap-2">
      <h3 className="text-xs font-medium text-fg-muted">Domains and DNS</h3>
      <span className="flex-1" />
      <Button size="xs" variant="ghost" icon={RefreshCw} onClick={refresh} disabled={!zones.isSuccess} title="Ask every provider for its zones now, not the cached list">
        Refresh
      </Button>
      <DropdownMenu
        align="end"
        entries={connectMenu}
        trigger={
          <Button size="xs" icon={Plug} iconRight={ChevronDown}>
            Connect a provider
          </Button>
        }
      />
    </div>
  );

  let body;
  if (zones.isPending)
    body = (
      <div className="flex flex-col gap-1.5" aria-busy>
        <Skeleton className="h-8 w-full" />
        <Skeleton className="h-6 w-2/3" />
        <Skeleton className="h-6 w-1/2" />
      </div>
    );
  else if (zones.error) {
    const e = zones.error;
    body =
      e instanceof ApiError && (e.status === 401 || e.status === 403) ? (
        <p className="text-xs text-fg-subtle">Only instance admins can see and connect DNS providers; ask one to open Settings › Networking.</p>
      ) : (
        <ErrorNote text={errorText(e)} />
      );
  } else if (!groups.length)
    body = (
      <div className="flex items-start gap-2.5 rounded-sm bg-bg/50 px-3 py-2.5">
        <Globe size={15} className="mt-0.5 shrink-0 text-fg-subtle" aria-hidden />
        <p className="text-xs text-pretty text-fg-subtle">
          Connect the DNS provider that hosts your domains (Cloudflare, Route 53, Hetzner, DigitalOcean or any RFC 2136 server) and Kild creates, repairs and removes custom domains' records for you. Until then, each domain shows the record to add by hand.
        </p>
      </div>
    );
  else
    body = (
      <ul className="flex flex-col gap-2">
        {groups.map((g) => (
          <Provider key={g.instance} g={g} inst={instances.find((c) => c.id === g.instance)} picked={picked} onPick={pick} onRecords={setSheet} onRefresh={refresh} />
        ))}
      </ul>
    );

  return (
    <div className="flex flex-col gap-3 px-4 py-3">
      {head}
      {body}
      {drift.data && drift.data.length > 0 && <DriftList items={drift.data} />}
      {drift.error && !(drift.error instanceof ApiError && drift.error.status === 403) && <ErrorNote text={`Couldn't list the records that need a person: ${errorText(drift.error)}`} />}
      <RecordsSheet domain={sheet ?? ""} open={!!sheet} onOpenChange={(o) => !o && setSheet(null)} />
    </div>
  );
}

function Provider({
  g,
  inst,
  picked,
  onPick,
  onRecords,
  onRefresh,
}: {
  g: ProviderGroup;
  /** Its component instance (icon, capabilities), when the components list has it. */
  inst?: ComponentInstance;
  picked: Record<string, string>;
  onPick: (zone: string, instance: string, name: string) => Promise<void>;
  onRecords: (zone: string) => void;
  onRefresh: () => Promise<void>;
}) {
  const navigate = useNavigate();
  const perm = permissionOf(g.component, inst?.capabilities);
  const menu = useContextMenu(() => [
    { kind: "item", label: "Configure…", icon: Wrench, onSelect: () => void navigate({ to: "/components/$id", params: { id: g.instance }, hash: "configure" }) },
    { kind: "item", label: "Refresh zones", icon: RefreshCw, onSelect: () => void onRefresh() },
    { kind: "separator" },
    { kind: "item", label: "Copy id", icon: Copy, onSelect: () => void copy(g.instance, "id") },
  ]);
  return (
    <li className="k-rise overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
      <button
        type="button"
        onContextMenu={menu}
        onClick={() => void navigate({ to: "/components/$id", params: { id: g.instance }, hash: "configure" })}
        className="flex h-9 w-full items-center gap-2 px-2.5 text-left transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.04] active:scale-[0.995] k-ring"
      >
        {inst?.icon ? <ResourceIcon icon={inst.icon} size={15} name={g.name} /> : <Globe size={15} className="shrink-0 text-fg-subtle" aria-hidden />}
        <span className="min-w-0 truncate text-[13px] text-fg">{g.name}</span>
        <span className="truncate text-xs text-fg-subtle">{providerLabel(g.component)}</span>
        <span className="ml-auto shrink-0 text-2xs text-fg-subtle tabular">
          {g.zones.length} {g.zones.length === 1 ? "zone" : "zones"}
        </span>
      </button>
      {perm && (
        <p className="flex items-start gap-1.5 px-2.5 pb-1.5 text-2xs text-fg-subtle">
          <ShieldCheck size={11} className="mt-px shrink-0" aria-hidden />
          <span className="min-w-0 text-pretty">Enough permission: {perm}</span>
        </p>
      )}
      {g.error && (
        <p role="alert" className="mx-2.5 mb-2 flex items-start gap-1.5 rounded-xs bg-danger/10 px-2 py-1.5 text-2xs text-danger">
          <AlertTriangle size={12} className="mt-px shrink-0" aria-hidden />
          <span className="min-w-0 text-pretty text-fg-muted">
            <SettingText text={g.error} />
          </span>
        </p>
      )}
      {g.zones.length > 0 && (
        <ul className="border-t border-line/60">
          {g.zones.map((z) => (
            <ZoneRow key={z.zone} g={g} z={z} picked={picked[z.zone]} onPick={onPick} onRecords={onRecords} onRefresh={onRefresh} />
          ))}
        </ul>
      )}
    </li>
  );
}

function ZoneRow({
  g,
  z,
  picked,
  onPick,
  onRecords,
  onRefresh,
}: {
  g: ProviderGroup;
  z: ProviderZone;
  picked?: string;
  onPick: (zone: string, instance: string, name: string) => Promise<void>;
  onRecords: (zone: string) => void;
  onRefresh: () => Promise<void>;
}) {
  const ambiguous = z.others.length > 0;
  const holders = [{ instance: g.instance, instanceName: g.name }, ...z.others];
  const choices: MenuEntry[] = holders.map((h) => ({
    kind: "item" as const,
    label: h.instanceName,
    icon: Globe,
    checked: picked === h.instance,
    onSelect: () => void onPick(z.zone, h.instance, h.instanceName),
  }));
  const menu = useContextMenu(() => [
    { kind: "item", label: "Show records…", icon: ListTree, onSelect: () => onRecords(z.zone) },
    { kind: "item", label: "Copy zone name", icon: Copy, onSelect: () => void copy(z.zone, "zone name") },
    { kind: "item", label: "Refresh", icon: RefreshCw, onSelect: () => void onRefresh() },
    { kind: "separator" },
    { kind: "submenu", label: "Pick provider", icon: Plug, disabled: ambiguous ? false : `Only ${g.name} holds ${z.zone}`, items: choices },
  ]);
  const unpicked = ambiguous && !picked;
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: Records and Provider are buttons on the row
    <li onContextMenu={menu} className="group/z flex h-8 items-center gap-2 border-b border-line/40 px-2.5 last:border-b-0">
      <span className="min-w-0 truncate font-mono text-xs text-fg">{z.zone}</span>
      {ambiguous && (
        <Tip content={`${holders.map((h) => h.instanceName).join(" and ")} both hold ${z.zone}. ${unpicked ? "Kild writes nothing there until you pick one." : ""}`}>
          <span className={cn("shrink-0 rounded-full px-1.5 text-[10px] leading-4", unpicked ? "bg-warning/12 text-warning" : "bg-live/12 text-live")}>
            {unpicked ? "Pick a provider" : picked === g.instance ? "Picked" : `${holders.find((h) => h.instance === picked)?.instanceName} writes it`}
          </span>
        </Tip>
      )}
      <span className="ml-auto flex shrink-0 items-center gap-1 opacity-60 transition-opacity duration-150 group-focus-within/z:opacity-100 group-hover/z:opacity-100">
        {ambiguous && (
          <DropdownMenu
            align="end"
            entries={choices}
            trigger={
              <Button size="xs" variant="ghost" iconRight={ChevronDown}>
                Provider
              </Button>
            }
          />
        )}
        <Button size="xs" variant="ghost" icon={ListTree} onClick={() => onRecords(z.zone)}>
          Records
        </Button>
      </span>
    </li>
  );
}

function DriftList({ items }: { items: DnsDriftItem[] }) {
  const spring = useSpring("snappy");
  const reduce = useReduce();
  return (
    <section className="flex flex-col gap-1.5" aria-label="Records that need a person">
      <h3 className="flex items-center gap-1.5 text-xs font-medium text-fg-muted">
        Needs attention <span className="rounded-full bg-warning/12 px-1.5 text-[10px] leading-4 text-warning tabular">{items.length}</span>
      </h3>
      <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
        <AnimatePresence initial={false}>
          {items.map((d) => (
            <motion.li
              key={`${d.instance}:${d.zone}:${d.name}`}
              initial={{ height: 0, opacity: 0 }}
              animate={{ height: "auto", opacity: 1 }}
              exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
              transition={spring}
              className="overflow-hidden border-b border-line/60 last:border-b-0"
            >
              <DriftRow d={d} />
            </motion.li>
          ))}
        </AnimatePresence>
      </ul>
    </section>
  );
}

function DriftRow({ d }: { d: DnsDriftItem }) {
  const navigate = useNavigate();
  const record = d.records?.[0] ?? d.found?.[0];
  const service = d.projectId && d.environmentId && d.resourceId ? { projectId: d.projectId, envId: d.environmentId, sel: d.resourceId } : null;
  const open = () => service && void navigate({ to: "/p/$projectId/e/$envId", params: { projectId: service.projectId, envId: service.envId }, search: { sel: service.sel, tab: "settings" } });
  const repair = () => repairDns(d.host, d.zone, d.found, d.records);
  const menu = useContextMenu(() => [
    {
      kind: "item",
      label: "Repair…",
      icon: Wrench,
      danger: true,
      disabled: d.state === "drift" ? false : d.state === "conflict" ? "Kild never changes records it did not make: delete the one in the way at the provider" : "Kild deletes it once the provider answers",
      onSelect: () => void repair(),
    },
    { kind: "item", label: "Copy record", icon: Copy, disabled: record ? false : "No record", onSelect: () => record && void copy(zoneLine(record, d.zone), "record") },
    { kind: "item", label: "Open service", icon: ExternalLink, disabled: service ? false : "The domain is no longer on a service", onSelect: open },
  ]);
  const tone = d.state === "orphan" ? "text-fg-subtle bg-tint/[0.06]" : d.state === "conflict" ? "text-danger bg-danger/10" : "text-warning bg-warning/12";
  return (
    <div onContextMenu={menu} className="group/d flex flex-col gap-0.5 px-2.5 py-2">
      <div className="flex items-center gap-2">
        <span className={cn("shrink-0 rounded-full px-1.5 text-[10px] leading-4", tone)}>{DRIFT_WORD[d.state]}</span>
        {service ? (
          <button type="button" onClick={open} className="min-w-0 truncate rounded-xs font-mono text-xs text-fg hover:underline k-ring" title={`Open the service that has ${d.host}`}>
            {d.host}
          </button>
        ) : (
          <span className="min-w-0 truncate font-mono text-xs text-fg">{d.host}</span>
        )}
        <span className="truncate text-2xs text-fg-subtle">in {d.zone}</span>
        {d.state === "drift" && (
          <Button size="xs" variant="ghost" icon={Wrench} className="ml-auto shrink-0" onClick={repair}>
            Repair…
          </Button>
        )}
      </div>
      {d.message && (
        <p className="text-2xs text-pretty text-fg-subtle">
          <SettingText text={d.message} />
        </p>
      )}
    </div>
  );
}
