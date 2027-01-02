// Public networking: a service's generated domains, custom domains and TCP
// and UDP ports. Each row has its status, copy / edit / delete (delete asks), the
// target port (click to change) and, for custom domains, the DNS record to
// create. Right-click a row for Copy, Open, Edit and Delete. Limits and
// defaults are ui.forms.domains.* settings; the router enforces them in P1 (D47).
//
// Public TCP/UDP ports are the server's: an added one goes out without
// publicPort, the server allocates a free one (sticky after that) and the
// draft view brings it back; a clash comes back as 409 port_taken / port_in_use
// / ports_exhausted, shown by the stage toast with the server's fix.
//
// Web domains follow the service's PORT unless they set a target port
// (targetPort, D73: Railway's per-domain target port), so one service can put
// e.g. MinIO's S3 API and console on two domains. Empty = PORT. A service may
// have several generated domains (ui.forms.domains.max_generated, D75), and
// any number of domains may share a port.
//
// Status: generated domains are served at once, and so is a custom one one
// label under a publisher's wildcard (D153: *.apps.example.com already answers
// it, so no DNS step); any other custom one waits for its DNS record, checked with GET /v1/domains/check every ui.forms.domains.dns_poll
// until it points at the service, then springs to Serving. A TCP/UDP port
// shows its real state (routePorts, D98, live from routes.status): open,
// no running replica, asleep, starting, the app not answering, a name nobody can connect by, an error, or not open because
// no running deployment has it. Test connection (row button and context
// menu) syncs the routes and connects to the port and the replicas behind it.
//
// Functions (target "function"): web domains go to the function's fetch
// handler, not a port, so rows say "→ Function <runner>" and the forms have no
// port field; isolate functions (f/deno, f/workerd, f/wasm) can't take TCP/UDP ports,
// and their route errors come with port 0. Local-CA domains (.localhost…)
// get the "isn't trusted yet" hint and Trust certificate… (./TrustCert.tsx).
//
// Editing a generated domain changes its first label (the base stays, shown as
// a fixed suffix, as Vercel and Railway edit theirs) and its port. A new name,
// generated or custom, is checked against the whole instance as you type
// (GET /v1/domains/available, after ui.forms.domains.check_debounce); staging
// and applying refuse a taken one too (409 domain_taken).
// shortcut: polls REST; switch to ingress.v1 RouteStatus.hosts once the router status is relayed live.
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, ArrowRight, Cable, ChevronDown, ChevronsLeftRightEllipsis, CircleCheck, CircleDashed, CircleMinus, CircleX, ClipboardList, Clock3, Copy, Ellipsis, EthernetPort, ExternalLink, Globe, Info, LifeBuoy, Link, ListTree, LockKeyhole, LockKeyholeOpen, Pencil, Route, Share2, ShieldCheck, Trash2, TriangleAlert, Waypoints, X, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useId, useRef, useState } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { DnsCheck, DomainAvailability } from "@/api/api";
import type { AppliedDomain, PortTest, PublicDomain, RouteError, RoutePort } from "@/api/types";
import { copy, errorText } from "@/panel/ops";
import { CopyButton, copyText } from "@/panel/CopyButton";
import { cn } from "@/lib/cn";
import { dnsLabelError, normalizeLabel, slugLabel } from "@/lib/dns";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { DnsDomainStatus } from "@/dns/DomainDns";
import { openContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Switch } from "@/ui/switch";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";
import { TunnelDomainForm, TunnelDomainRow } from "@/router/Tunnels";
import { DropdownMenu } from "@/ui/dropdown";
import type { PublisherView } from "@/publishing/api";
import { usePublishers } from "@/publishing/hooks";
import { canonHost, coverNote, publisherOfEntry, relabel, wildcardCover } from "@/publishing/logic";
import { KIND_ICON, PublisherChip } from "@/publishing/PublisherChip";
import { isInternalHost, isPlainHttpHost, showTrustHint, useLocalCa, useTrustProbe, type LocalCa } from "./local-ca";
import { Meta, metaPart, RowState, type RowTone, toneClass, whenWide } from "./DomainMeta";
import { NotReachable, unreached } from "./NotReachable";
import { TrustChip, TrustPanel } from "./TrustCert";
import { openShare } from "@/access/share-store";
import { usePlacementOn, usePlacementOptions } from "@/nodes/placement-queries";
import { suggestedPortsQuery, usePortServers, useSuggestedPorts, type PortSwitch } from "@/ports/api";
import { Elsewhere } from "@/ports/Elsewhere";
import { SuggestedPorts } from "@/ports/PortChips";
import { whyNot, type PortContext } from "@/ports/logic";
import { portMenu } from "@/ports/menu";
import { showSwitch, type PortRef } from "@/ports/ops";
import { getPanel } from "@/panel/panel-store";
import { useAppliedTcpPorts, useTcpAddresses } from "@/tcphttp/api";
import { plural, portBlocked } from "@/tcphttp/logic";
import { TcpAddresses } from "@/tcphttp/TcpAddresses";

const HOST_RE = /^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$/;

export function hostError(host: string, taken: string[]): string | null {
  if (!host) return "Type a domain, like api.example.com";
  if (!HOST_RE.test(host)) return "Use a domain like api.example.com (letters, digits, “-”, dots)";
  if (host.length > 253) return "At most 253 characters";
  if (taken.includes(host)) return "Already added";
  return null;
}

/** `<name>-<random>.<base>`, within the 63-character label limit. */
export function generateDomain(name: string, base: string, suffix: number, rand: () => number = Math.random): string {
  const chars = "abcdefghijklmnopqrstuvwxyz0123456789";
  const tail = Array.from({ length: suffix }, () => chars[Math.floor(rand() * chars.length)]).join("");
  const head = (slugLabel(name) || "app").slice(0, 63 - (tail ? tail.length + 1 : 0)).replace(/-+$/, "");
  return `${head}${tail ? `-${tail}` : ""}.${base}`;
}

/** host, or host with -2, -3… after its first label when taken has it (as core/api uniqueHost). */
export function uniqueHost(host: string, taken: ReadonlySet<string>): string {
  const dot = host.indexOf(".");
  const [label, rest] = dot < 0 ? [host, ""] : [host.slice(0, dot), host.slice(dot)];
  for (let n = 2; taken.has(host); n++) host = `${label.slice(0, 63 - `-${n}`.length).replace(/-+$/, "")}-${n}${rest}`;
  return host;
}

const portOk = (p: number) => Number.isInteger(p) && p >= 1 && p <= 65535;
/** A raw TCP or UDP port (not a web domain). */
export const isPort = (d: PublicDomain) => d.kind === "tcp" || d.kind === "udp";
/** The dashboard's own host when other machines can reach it (not localhost or loopback), else "". */
export function pageHost(h = typeof window === "undefined" ? "" : window.location.hostname): string {
  const x = h.toLowerCase().replace(/^\[|\]$/g, "");
  return !x || x === "localhost" || x.endsWith(".localhost") || x === "::1" || x.startsWith("127.") || x === "0.0.0.0" ? "" : x;
}
/**
 * The host people connect to for a TCP/UDP port (as core/vars TCPHost): ui.forms.domains.tcp_host when set;
 * for a *.localhost name, which only browsers resolve (games, database clients and Windows don't, D78), the host this
 * dashboard was opened at when other machines can reach it, else localhost; else host.
 */
export function tcpHost(host: string, override = getSetting("ui.forms.domains.tcp_host"), here = pageHost()): string {
  if (override.trim()) return override.trim();
  const h = host.toLowerCase().replace(/\.$/, "");
  return h === "localhost" || h.endsWith(".localhost") ? here || "localhost" : host;
}
/** host:port, with an IPv6 literal in brackets ([2001:db8::1]:25565). */
export const hostPort = (host: string, port: number | string) => `${host.includes(":") && !host.startsWith("[") ? `[${host}]` : host}:${port}`;
/** `localhost:23817`, `udp://tcp.example.com:23818`; before the server assigned the public port, `…:…`. In render pass `override` from useSetting. */
export const label = (d: PublicDomain, override = getSetting("ui.forms.domains.tcp_host")) => (isPort(d) ? `${d.kind === "udp" ? "udp://" : ""}${hostPort(tcpHost(d.host, override), d.publicPort || "…")}` : d.host);
/** The state of a TCP/UDP port entry from the server (D98), if a running deployment serves it. */
export const portStateOf = (d: PublicDomain, ports: RoutePort[] | undefined) =>
  isPort(d) && d.publicPort ? ports?.find((p) => p.kind === d.kind && p.port === d.publicPort) : undefined;
/** What people connect to: label's, or for a port that is open on another server (D436) that one's address, once it says so. */
export const addressOf = (d: PublicDomain, port: RoutePort | undefined, override?: string) =>
  isPort(d) && d.via ? `${d.kind === "udp" ? "udp://" : ""}${(port?.via === d.via && port.address) || `…:${d.publicPort || "…"}`}` : label(d, override);
/** Why nobody can be given that address yet, "" when they can. */
export const noAddress = (d: PublicDomain, port: RoutePort | undefined) =>
  !isPort(d) || !d.via ? "" : port?.via !== d.via ? "The server it opens on has not opened it yet" : port.address ? "" : `Kild does not know at which address people reach ${port.viaName}`;
/** The address in a sentence; the port's number while nobody knows it. */
const spoken = (d: PublicDomain, port: RoutePort | undefined) => (noAddress(d, port) ? `${d.kind === "udp" ? "UDP" : "TCP"} port ${d.publicPort}` : addressOf(d, port));
/** A TCP entry with the PROXY protocol header on or off. */
export const withProxy = (d: PublicDomain, on: boolean): PublicDomain => {
  const next = { ...d };
  if (on) next.proxyProtocol = true;
  else delete next.proxyProtocol;
  return next;
};
/** A TCP entry closed or open: closed, only the service's HTTP addresses reach it. */
export const withClosed = (d: PublicDomain, on: boolean): PublicDomain => {
  const next = { ...d };
  if (on) next.closed = true;
  else delete next.closed;
  return next;
};
/** Whether d closes or opens its port only once it is deployed. */
const closesLater = (d: PublicDomain, port: RoutePort | undefined) => !!port && (port.state === "closed") !== !!d.closed;
/** A port state in a few words, for the row. */
const STATE_WORD: Record<PortTest["state"], string> = { listening: "Open", no_replica: "No replica running", asleep: "Asleep", starting: "Starting", refusing: "Not answering", proxied: "Not reachable", unreachable: "Not reachable", closed: "Only over HTTPS", error: "Not open", not_running: "Not deployed" };
/** The states that say something is wrong; the others are as they should be, or pass by themselves. */
const BROKEN: PortTest["state"][] = ["no_replica", "refusing", "proxied", "unreachable", "error"];
/** What a port is called in its row and menu: what the next deploy does to it, or how it is. */
const portWord = (d: PublicDomain, port: RoutePort | undefined) => (closesLater(d, port) ? (d.closed ? "Closes on deploy" : "Opens on deploy") : STATE_WORD[port?.state ?? "not_running"]);
/** Not served by a running deployment: why, and what to do. */
const NOT_RUNNING = "Not open: no running deployment has this port. Deploy the change to open it; if it is deployed, the service is building, failed or stopped (see its Deployments). Test connection says which.";
/** A web domain that is only staged. */
const NOT_SERVED = "Not served yet: deploy the change to open this address.";
const PROXY_TIP =
  "PROXY protocol v2: each connection starts with a header carrying the player's real address, so the app sees it instead of the router's. Only for apps that expect it (Velocity, BungeeCord, nginx proxy_protocol, HAProxy accept-proxy): others reject the connection.";
/** What the router says it can't serve of this entry (D78), if anything. A function's web domains have no port: their errors come with port 0 (a process-tier function's may still carry its PORT). */
export function routeErrorOf(d: PublicDomain, errors: RouteError[] | undefined, servicePort?: number, fn = false): string | undefined {
  const to = d.targetPort || servicePort;
  return errors?.find((e) => (isPort(d) ? e.kind === d.kind && e.port === d.publicPort : e.kind === "http" && (fn ? e.port === 0 || (!!to && e.port === to) : e.port === to)))?.message;
}
const FN_TIP = "Requests go to the function's fetch handler; functions have no port.";
const FN_BUFFERED = " Its runner answers whole: the client gets the answer once the function has finished, not as a stream.";
const urlOf = (d: PublicDomain) => (isPort(d) ? undefined : `https://${d.host.replace(/^\*\./, "")}`);
const portName = (d: PublicDomain) => (d.kind === "udp" ? "UDP port" : "TCP proxy");
/** A web domain sent to port, or following the service's PORT (no targetPort) when port is undefined. */
export function withTarget(d: PublicDomain, port: number | undefined): PublicDomain {
  const next = { ...d };
  if (port) next.targetPort = port;
  else delete next.targetPort;
  return next;
}
/** The target-port button's tooltip: where this entry's traffic goes, and that a click changes it. */
const portTitle = (d: PublicDomain, servicePort?: number) =>
  isPort(d)
    ? "The port inside the service this forwards to. Click to change it."
    : d.targetPort
      ? `This domain goes to port ${d.targetPort}${servicePort && servicePort !== d.targetPort ? `, not the service's PORT (${servicePort})` : ""}. Click to change it, or clear it to follow PORT.`
      : `Follows the service's PORT${servicePort ? ` (${servicePort})` : ""}: set PORT in Variables to move it, or click to send this domain to another port.`;

/** A new port on another server; run: the service goes there too. */
interface AddOn {
  server: string;
  run?: boolean;
}
/** "generated": its name is made, and which of the service's ports it goes to is asked. */
type Adding = null | "generated" | "custom" | "tcp" | "udp" | "tunnel";
/** A function's domains: its runner component (f/deno), whether it is an isolate, and whether its answers stream. */
type FnTarget = { runner?: string; isolate?: boolean; streams?: boolean };

/** "Function f/deno" where a service's row says "PORT 8080". */
function FnTargetLabel({ fn }: { fn: FnTarget }) {
  return (
    <Tip content={FN_TIP + (fn.isolate && !fn.streams ? FN_BUFFERED : "")}>
      <span className="flex items-center gap-1">
        Function{fn.runner && <span className="font-mono text-fg-muted">{fn.runner}</span>}
      </span>
    </Tip>
  );
}

export function Domains({
  value,
  onChange,
  serviceName,
  servicePort,
  routeErrors,
  routePorts,
  ports,
  applied,
  resourceId,
  target,
  runner,
  isolate,
  streams,
  envId,
  disabled,
}: {
  value: unknown;
  onChange: (v: PublicDomain[] | undefined) => void;
  serviceName: string;
  /** The environment, for the publishers and their bases at its scope (D126). */
  envId?: string;
  /** "function": web domains go to its fetch handler, never a port. */
  target?: "function";
  /** The function's runner component (f/deno), shown on its rows. */
  runner?: string;
  /** An isolate function (f/deno, f/workerd, f/wasm): no TCP/UDP ports. */
  isolate?: boolean;
  /** Its runner sends the answer while the function still runs (f/wasm). */
  streams?: boolean;
  /** The service's PORT, where web domains without a target port go (undefined: older server). */
  servicePort?: number;
  /** What the router can't serve now (D78): shown on the matching rows. */
  routeErrors?: RouteError[];
  /** Its TCP/UDP ports' states (D98): shown on the port rows. */
  routePorts?: RoutePort[];
  /** What a port on another server needs to know of the service (D436 to D438). */
  ports?: PortContext;
  /** The web domains it has without the staged edits (undefined: unknown, and nothing is said about it). */
  applied?: AppliedDomain[];
  /** The resource, for Test connection (undefined: no test). */
  resourceId?: string;
  disabled?: boolean;
}) {
  const list = Array.isArray(value) ? (value as PublicDomain[]) : [];
  // Generate makes names under a publisher's base (D126): the default's unless the split menu picks another.
  // Before GET /v1/publishing answers, the router's base (ui.forms.domains.base) stands in.
  const pubs = usePublishers(envId ? { environmentId: envId } : {});
  const base = pubs.base;
  // TCP/UDP ports and custom domains stay on this server's router, whatever publishes generated names.
  const routerBase = useSetting("ui.forms.domains.base");
  const pubOf = (via?: string) => (via ? pubs.publishers.find((p) => p.via === via) : undefined);
  const baseOf = (via?: string) => (via && pubs.loaded ? (pubOf(via)?.base ?? "") : base);
  const max = useSetting("ui.forms.domains.max");
  const maxCustom = useSetting("ui.forms.domains.max_custom");
  const maxGen = useSetting("ui.forms.domains.max_generated");
  const maxTcp = useSetting("ui.forms.domains.max_tcp");
  const defPort = useSetting("ui.forms.domains.default_port");
  const [adding, setAdding] = useState<Adding>(null);
  const [editing, setEditing] = useState<number | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const qc = useQueryClient();

  const web = list.filter((d) => !isPort(d));
  const custom = list.filter((d) => d.kind === "custom");
  const staged = (d: PublicDomain) => !!applied && !!d.host && (d.kind === "generated" || d.kind === "custom") && !applied.some((a) => a.host === d.host);
  // TCP and UDP ports share ui.forms.domains.max_tcp.
  const tcp = list.filter(isPort);
  const gens = list.filter((d) => d.kind === "generated");
  // Custom domains' CNAME target: the first generated domain with an address.
  const generated = gens.find((d) => d.host);
  const pendingGen = gens.some((d) => !d.host);
  const full = web.length >= max;
  const genFull = gens.length >= maxGen;
  // Which limit is reached, and the exact setting that raises it.
  const limit: { text: string; key: string; next: number } | null = full
    ? { text: `This service has ${max} ${max === 1 ? "domain" : "domains"}, the limit.`, key: "ui.forms.domains.max", next: max + 5 }
    : custom.length >= maxCustom
      ? { text: `This service has ${maxCustom} custom ${maxCustom === 1 ? "domain" : "domains"}, the limit.`, key: "ui.forms.domains.max_custom", next: maxCustom + 3 }
      : genFull && maxGen > 0
        ? { text: `This service has ${maxGen} generated ${maxGen === 1 ? "domain" : "domains"}, the limit.`, key: "ui.forms.domains.max_generated", next: maxGen + 5 }
        : tcp.length >= maxTcp
          ? { text: `This service has ${maxTcp} public TCP/UDP ${maxTcp === 1 ? "port" : "ports"}, the limit (TCP and UDP together).`, key: "ui.forms.domains.max_tcp", next: maxTcp + 5 }
          : null;
  const ro: string | false = disabled ? "Read only" : false;
  const fn = target === "function";
  const [draft, setDraft] = useState<PublicDomain>(); // the generated domain whose port is asked
  const portsPoll = useSetting("ui.forms.domains.ports_poll");
  const latest = useRef({ list, resourceId, onChange });
  useEffect(() => {
    latest.current = { list, resourceId, onChange };
  });

  const commit = (next: PublicDomain[]) => onChange(next.length ? next : undefined);
  const put = (i: number, d: PublicDomain) => commit(list.map((x, j) => (j === i ? d : x)));
  const remove = async (i: number) => {
    const d = list[i]!;
    const ok = await confirm({
      title: isPort(d) ? `Delete this ${portName(d)}?` : `Delete ${d.host}?`,
      body: `${spoken(d, portStateOf(d, routePorts))} stops answering once this change is deployed.${d.kind === "custom" ? " You can add it again; its DNS record stays with your provider." : ""}`,
      confirmLabel: "Delete",
      danger: true,
    });
    if (ok) commit(list.filter((_, j) => j !== i));
  };
  const newHost = (under = base, among = list) => {
    const taken = new Set(among.map((d) => d.host));
    let host = "";
    for (let n = 0; n < 8 && (!host || taken.has(host)); n++) host = generateDomain(serviceName, under, getSetting("ui.forms.domains.suffix_length"));
    return uniqueHost(host, taken); // also with no random suffix, a second generated domain gets its own host
  };
  // The via a new generated domain carries: the picked publisher, else the default once the server said which (D126).
  const viaFor = (via?: string): Pick<PublicDomain, "via"> => (via ? { via } : pubs.loaded ? { via: pubs.via } : {});
  // A template can add a domain before the server has a domain base: it waits with no host until filled here.
  const fill = (i: number, via = list[i]!.via) => {
    const d = list[i]!;
    // a port's host is shown through tcpHost, never stored resolved
    put(i, isPort(d) ? { ...d, host: `${d.kind}.${routerBase}` } : { ...d, ...viaFor(via), host: newHost(baseOf(via)) });
  };
  const generate = (via?: string): void | Promise<void> => {
    const pending = list.findIndex((d) => d.kind === "generated" && !d.host);
    if (pending >= 0) return fill(pending, via ?? list[pending]!.via);
    if (fn || !resourceId) return commit([...list, { kind: "generated", host: newHost(baseOf(via)), ...viaFor(via) }]);
    return generateAt(resourceId, via); // the button waits for it
  };
  // The port it goes to: PORT when the service answers there or nobody knows, else the only one it has. Several: asked (D507).
  const generateAt = async (id: string, via?: string) => {
    const s = await qc.fetchQuery(suggestedPortsQuery(id, portsPoll)).catch(() => undefined);
    const now = latest.current; // it may have waited a moment for a machine; an older onChange would undo what was set meanwhile
    if (now.resourceId !== id) return;
    const d: PublicDomain = { kind: "generated", host: newHost(baseOf(via), now.list), ...viaFor(via) };
    if (s && !s.web && s.items.some((p) => p.protocol === "tcp")) {
      setDraft(d);
      return setAdding("generated");
    }
    now.onChange([...now.list, withTarget(d, s?.web === servicePort ? undefined : s?.web)]);
  };
  const lookAhead = () => void (resourceId && !fn && !disabled && qc.prefetchQuery(suggestedPortsQuery(resourceId, portsPoll)));
  // "Publish via ▸": the same first label under another publisher's base; the old name stops answering once deployed.
  const move = async (i: number, p: PublisherView) => {
    const d = list[i]!;
    const taken = new Set(list.filter((_, j) => j !== i).map((x) => x.host));
    const host = uniqueHost(relabel(d.host, p.base), taken);
    const ok = await confirm({
      title: `Publish ${d.host.split(".")[0]} through ${p.name}?`,
      body: `It becomes ${host}. ${d.host} stops answering once this change is deployed, so update any links, OAuth callbacks or webhooks that use it.`,
      confirmLabel: `Move to ${p.name}`,
      danger: true,
    });
    if (ok) put(i, { ...d, host, via: p.via });
  };
  // No publicPort: the server picks a free one from its pool and keeps it.
  const addPort = (kind: "tcp" | "udp", port: number, proxyProtocol?: boolean, on?: AddOn) => {
    commit([...list, { ...withProxy({ kind, host: `${kind}.${routerBase}`, port }, !!proxyProtocol), ...(on && { via: on.server }) }]);
    if (on?.run) ports?.runOn?.(on.server);
    setAdding(null);
  };
  const portOf = (d: PublicDomain): PortRef | undefined => (isPort(d) && d.publicPort && envId && resourceId ? { envId, resourceId, kind: d.kind as "tcp" | "udp", port: d.publicPort } : undefined);
  const follow = (d: PublicDomain, to: string) => ports?.opened?.(d.kind as "tcp" | "udp", d.publicPort!, to);
  const movingOf = (d: PublicDomain) => (ports?.moving && isPort(d) && ports.moving.kind === d.kind && ports.moving.port === d.publicPort ? ports.moving : undefined);
  /** A publisher as a menu row: the default ticked, one that can't make names disabled with why. */
  const publisherEntry = (p: PublisherView, current?: string) => ({
    kind: "item" as const,
    label: `${p.name}${p.via === pubs.via ? " (default)" : ""}`,
    icon: KIND_ICON[p.kind],
    checked: p.via === (current ?? pubs.via),
    disabled: !p.base ? p.why || `${p.name} can't make names yet: set it up in Settings › Networking › Publishing.` : p.via === current ? "Already published through it" : !p.enabled ? `${p.name} is off: turn it on in Components first.` : ro,
  });
  const [testing, setTesting] = useState<number | null>(null); // the row whose connection test is open
  const [whyFor, setWhyFor] = useState<number | null>(null); // the row that says why nobody can connect
  const [trusting, setTrusting] = useState<number | null>(null); // the row whose Trust certificate panel is open
  const [dnsFor, setDnsFor] = useState<string | null>(null); // the host whose DNS records are shown
  const ca = useLocalCa(list.some((d) => !isPort(d) && d.kind !== "tunnel")).data;
  // HTTP addresses of the TCP ports (docs/31): made and changed at once, not with the form.
  const http = useTcpAddresses(envId, resourceId);
  const appliedPorts = useAppliedTcpPorts(envId, resourceId);
  const [httpOpen, setHttpOpen] = useState<number | "gone" | null>(null); // the public port whose addresses are open
  const httpOf = (d: PublicDomain) => ({
    query: { ...http, list: http.list.filter((a) => a.publicPort === d.publicPort) },
    blocked: portBlocked(d.publicPort, appliedPorts, !!envId && !!resourceId),
  });
  /** Closes the public port behind its HTTP addresses, or opens it again; staged, like every edit here. */
  const setClosed = async (d: PublicDomain, on: boolean) => {
    const n = httpOf(d).query.list.length;
    const at = spoken(d, portStateOf(d, routePorts));
    const ok = await confirm({
      title: on ? `Close port ${d.publicPort}?` : `Open port ${d.publicPort} again?`,
      body: on
        ? `Everyone who connects straight to ${at} loses access once this change is deployed, other services and programs included, and their open connections may end. ${n ? `Only ${serviceName}'s ${plural(n, "HTTP address", "HTTP addresses")} will reach the port, with kild-tcp.` : `${serviceName} has no HTTP address, so nobody outside will reach the port until you make one.`} The number stays reserved, so you can open it again.`
        : `Once this change is deployed, anyone who reaches ${d.via ? "the server it opens on" : "this server"} can connect to ${at}. The access policy guards the HTTP addresses, not the port.`,
      confirmLabel: on ? "Close the port" : "Open the port",
      danger: true,
    });
    if (ok) commit(list.map((x) => (x.kind === "tcp" && x.publicPort === d.publicPort ? withClosed(x, on) : x)));
  };
  const closing = (d: PublicDomain) => ({ closed: !!d.closed, staged: closesLater(d, portStateOf(d, routePorts)), at: spoken(d, portStateOf(d, routePorts)), readOnly: ro, set: (on: boolean) => setClosed(d, on) });
  const httpGone = http.list.filter((a) => !list.some((d) => d.kind === "tcp" && d.publicPort === a.publicPort));

  const cname = generated?.host ?? `${slugLabel(serviceName) || "app"}.${routerBase}`;
  const menu = (i: number): MenuEntry[] => {
    const d = list[i]!;
    // What is wrong, if anything, first: Test connection and the details below it say why and how to fix it.
    const seen = portStateOf(d, routePorts);
    const problem = routeErrorOf(d, routeErrors, servicePort, fn);
    const state = problem ? (isPort(d) ? "Not open" : "Not served") : staged(d) ? "Not deployed" : seen && (seen.state !== "listening" || d.closed) ? portWord(d, seen) : undefined;
    const why = problem ?? (seen && BROKEN.includes(seen.state) && !d.closed ? seen.message : undefined);
    const at = portOf(d);
    const servers: MenuEntry[] = at ? portMenu({ of: at, d, port: seen, service: serviceName, moving: movingOf(d), readOnly: ro, at: noAddress(d, seen) ? undefined : addressOf(d, seen), onVia: (to) => follow(d, to) }) : [];
    const fix: MenuEntry[] = !problem && unreached(seen) && !d.closed ? [{ kind: "item", label: "Why, and how to fix it", icon: LifeBuoy, onSelect: () => setWhyFor(i) }] : [];
    const details: MenuEntry[] = why ? [{ kind: "item", label: "Copy error details", icon: ClipboardList, onSelect: () => void copyText(why, "error details") }] : [];
    const records: MenuEntry[] =
      d.kind === "custom" && d.host && !wildcardCover(pubs.publishers, d.host)
        ? [{ kind: "item", label: "DNS records", icon: ListTree, checked: dnsFor === d.host, disabled: qc.getQueryData<DnsCheck>(qk.domainDns(d.host, cname))?.ready ? "The record is in place: there is nothing to add" : false, onSelect: () => setDnsFor(dnsFor === d.host ? null : d.host) }]
        : [];
    const url = urlOf(d);
    const site = !isPort(d) && d.kind !== "tunnel" && !!d.host;
    const trust: MenuEntry[] = [
      ...(site && isInternalHost(d.host, ca) && !d.host.startsWith("*.") ? [{ kind: "item" as const, label: "Trust certificate…", icon: LockKeyhole, onSelect: () => setTrusting(i) }] : []),
      ...(site && isPlainHttpHost(d.host, ca) ? [{ kind: "item" as const, label: "Open over HTTP", icon: Globe, onSelect: () => window.open(`http://${d.host}`, "_blank", "noreferrer") }] : []),
    ];
    const proxy: MenuEntry[] = d.kind === "tcp" ? [{ kind: "item", label: "PROXY protocol", icon: ShieldCheck, checked: !!d.proxyProtocol, disabled: ro, onSelect: () => put(i, withProxy(d, !d.proxyProtocol)) }] : [];
    const { query, blocked } = httpOf(d);
    const made = query.list.length;
    const overHttp: MenuEntry[] =
      d.kind === "tcp" ? [{ kind: "item", label: made ? `${plural(made, "HTTP address", "HTTP addresses")}…` : "Make an HTTP address…", icon: Cable, disabled: !made && blocked, onSelect: () => setHttpOpen(d.publicPort!) }] : [];
    if (d.kind === "tcp" && d.publicPort && (made || d.closed))
      overHttp.push({ kind: "item", label: d.closed ? "Open the public port again…" : "Close the public port…", icon: d.closed ? LockKeyholeOpen : LockKeyhole, disabled: ro, onSelect: () => void setClosed(d, !d.closed) });
    const second: MenuEntry[] = isPort(d)
      ? [
          { kind: "item", label: "Test connection", icon: Activity, disabled: !resourceId ? "Save the service first" : !d.publicPort ? "The public port is assigned when you save" : false, onSelect: () => setTesting(i) },
          ...details,
          ...overHttp,
          ...proxy,
        ]
      : [{ kind: "item", label: "Open", icon: ExternalLink, disabled: staged(d) ? NOT_SERVED : url ? false : `A ${portName(d)} has no web page`, onSelect: () => window.open(url, "_blank", "noreferrer") }, ...details, ...records, ...trust];
    const cur = d.kind === "generated" && d.host ? publisherOfEntry(pubs.publishers, d.host, d.via) : undefined;
    const via: MenuEntry[] =
      d.kind === "generated" && d.host
        ? [
            {
              kind: "submenu",
              label: "Publish via",
              icon: Route,
              disabled: ro || (!pubs.loaded ? "Loading the publishers" : false),
              items: pubs.publishers.map((p) => ({ ...publisherEntry(p, cur?.via ?? ""), onSelect: () => void move(i, p) })),
            },
          ]
        : [];
    return [
      ...(state ? [{ kind: "label" as const, label: state }] : []),
      ...fix,
      { kind: "item", label: isPort(d) ? "Copy address" : "Copy domain", icon: Copy, disabled: !d.host ? "It has no address yet" : isPort(d) && !d.publicPort ? "The public port is assigned when you save" : noAddress(d, seen) || false, onSelect: () => void copy(addressOf(d, seen), isPort(d) ? "address" : "domain") },
      ...servers,
      ...second,
      ...via,
      // Share links and the access policy (D199): a web row shares the port it reaches.
      ...(fn
        ? []
        : ([
            { kind: "separator" },
            {
              kind: "item",
              label: "Share…",
              icon: Share2,
              disabled: !resourceId || !envId ? "Save the service first" : isPort(d) ? `Share links open web ports; a ${portName(d)} can't be shared` : false,
              onSelect: () => resourceId && envId && openShare({ envId, resourceId, port: d.targetPort }),
            },
            { kind: "item", label: "Access…", icon: ShieldCheck, disabled: getPanel() ? false : "Open the service first", onSelect: () => getPanel()?.setTab("access") },
          ] as MenuEntry[])),
      { kind: "separator" },
      { kind: "item", label: "Edit…", icon: Pencil, disabled: ro, onSelect: () => setEditing(i) },
      { kind: "item", label: "Delete…", icon: Trash2, danger: true, disabled: ro, onSelect: () => void remove(i) },
    ];
  };

  return (
    <div className="flex flex-col gap-2">
      {list.length > 0 && (
        <ul className="overflow-hidden rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)]">
          <AnimatePresence initial={false}>
            {list.map((d, i) => (
              <motion.li
                // Ports key on the internal port (plus its repeat count), so the server assigning publicPort never remounts the row.
                key={isPort(d) ? `${d.kind}:${d.port}:${list.slice(0, i).filter((x) => x.kind === d.kind && x.port === d.port).length}` : `${d.kind}:${d.host || `pending-${i}`}`}
                initial={{ height: 0, opacity: 0 }}
                animate={{ height: "auto", opacity: 1 }}
                exit={{ height: 0, opacity: 0, x: reduce ? 0 : -8 }}
                transition={spring}
                className="overflow-hidden border-b border-line/60 last:border-b-0"
                onContextMenu={(e) => openContextMenu(e, menu(i))}
              >
                <DomainRow
                  d={d}
                  editing={editing === i}
                  disabled={disabled}
                  taken={list.filter((_, j) => j !== i).map((x) => x.host)}
                  cname={cname}
                  publisher={d.kind === "generated" ? (d.host ? publisherOfEntry(pubs.publishers, d.host, d.via) : pubOf(d.via)) : undefined}
                  cover={d.kind === "custom" ? wildcardCover(pubs.publishers, d.host) : undefined}
                  publishers={pubs.publishers}
                  coverKnown={pubs.settled}
                  where={{ environmentId: envId, resourceId }}
                  servicePort={servicePort}
                  fn={fn ? { runner, isolate, streams } : undefined}
                  ca={ca}
                  problem={routeErrorOf(d, routeErrors, servicePort, fn)}
                  port={portStateOf(d, routePorts)}
                  staged={staged(d)}
                  // store-read-ok: closing reads the store only in the click that asks first
                  http={d.kind === "tcp" && <TcpAddresses {...httpOf(d)} envId={envId} resourceId={resourceId} publicPort={d.publicPort} closing={d.publicPort ? closing(d) : undefined} open={!!d.publicPort && httpOpen === d.publicPort} onOpenChange={(o) => setHttpOpen(o ? d.publicPort! : null)} />}
                  resourceId={resourceId}
                  testOpen={testing === i}
                  onTestOpen={(open) => setTesting(open ? i : null)}
                  whyOpen={whyFor === i}
                  onWhyOpen={(open) => setWhyFor(open ? i : null)}
                  of={portOf(d)}
                  service={serviceName}
                  ports={ports}
                  moving={movingOf(d)}
                  onVia={(to) => follow(d, to)}
                  addresses={d.kind === "tcp" ? { made: httpOf(d).query.list.length, blocked: httpOf(d).blocked, open: () => setHttpOpen(d.publicPort!) } : undefined}
                  trustOpen={trusting === i}
                  onTrustOpen={(open) => setTrusting(open ? i : null)}
                  dnsOpen={!!d.host && dnsFor === d.host}
                  onDnsOpen={(open) => setDnsFor(open ? d.host : null)}
                  onMore={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, menu(i))}
                  onEdit={() => setEditing(i)}
                  onFill={(isPort(d) ? routerBase : baseOf(d.via)).trim() ? () => fill(i) : undefined}
                  onDone={(next) => {
                    setEditing(null);
                    if (next) put(i, next);
                  }}
                  onDelete={() => void remove(i)}
                />
              </motion.li>
            ))}
          </AnimatePresence>
        </ul>
      )}

      {/* A port's row goes with the port, its addresses don't: without this nobody could revoke them. */}
      <AnimatePresence initial={false}>
        {httpGone.length > 0 && (
          <motion.div key="gone" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="flex overflow-hidden px-1 text-2xs">
            <TcpAddresses query={{ ...http, list: httpGone }} envId={envId} resourceId={resourceId} open={httpOpen === "gone"} onOpenChange={(o) => setHttpOpen(o ? "gone" : null)}>
              {plural(httpGone.length, "HTTP address", "HTTP addresses")} of removed ports
            </TcpAddresses>
          </motion.div>
        )}
      </AnimatePresence>

      <AnimatePresence initial={false}>
        {adding && (
          <motion.div
            key={adding}
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="-m-1 overflow-hidden px-1" // room for the fields' focus rings; the margin takes up the list's gap while it opens
          >
            <div className="py-1">
            {adding === "tunnel" ? (
              <TunnelDomainForm
                taken={list.map((d) => d.host)}
                onCancel={() => setAdding(null)}
                onAdd={(d) => {
                  commit([...list, d]);
                  setAdding(null);
                }}
              />
            ) : (
            <AddForm
              kind={adding}
              draft={adding === "generated" ? draft : undefined}
              used={list}
              defPort={defPort}
              servicePort={servicePort}
              fn={fn ? { runner, isolate, streams } : undefined}
              publishers={pubs.publishers}
              where={{ environmentId: envId, resourceId }}
              taken={list.map((d) => d.host)}
              onCancel={() => setAdding(null)}
              ports={ports}
              onAdd={(host, port, proxyProtocol, on) => {
                if (adding === "tcp" || adding === "udp") return addPort(adding, port ?? defPort, proxyProtocol, on);
                commit([...list, withTarget(adding === "generated" && draft ? { ...draft, host } : { kind: "custom", host }, port)]);
                setAdding(null);
              }}
            />
            )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      <div className="flex flex-wrap gap-1.5">
        {/* A split button (NN/g "Split Buttons"): the label makes a name through the default publisher, the chevron picks another (D126). */}
        <fieldset className="inline-flex shrink-0 rounded-sm" aria-label="Generate domain">
          <Button
            size="sm"
            icon={Zap}
            className="rounded-r-none"
            disabled={disabled || !base.trim() || (!pendingGen && (full || genFull))}
            title={
              !base.trim()
                ? (pubOf(pubs.via)?.why ?? "Set ui.forms.domains.base (a domain whose wildcard DNS points here) to generate domains")
                : pendingGen
                  ? "Give the waiting generated domain its address"
                  : full || genFull
                    ? `At the limit: raise ui.forms.domains.${full ? "max" : "max_generated"} in Settings › Networking`
                    : gens.length
                      ? "Another generated domain: it can go to the same port or its own"
                      : pubs.loaded
                        ? `Under ${base}, through ${pubOf(pubs.via)?.name ?? "the router"}`
                        : undefined
            }
            onPointerEnter={lookAhead}
            onFocus={lookAhead}
            onClick={() => generate()}
          >
            Generate domain
          </Button>
          {/* Always there (also before the publishers load), so the row never shifts. */}
          <DropdownMenu
            align="end"
            entries={[
              { kind: "label", label: "Generate a domain through" },
              ...(pubs.loaded
                ? pubs.publishers.map((p) => ({ ...publisherEntry(p), onSelect: () => generate(p.via) }))
                : [{ kind: "item" as const, label: "Router", icon: KIND_ICON.router, checked: true, disabled: base.trim() ? ro : "Set ui.forms.domains.base first", onSelect: () => generate() }]),
            ]}
            trigger={
              <Button
                size="sm"
                aria-label="Generate through another publisher"
                title="Generate through another publisher"
                icon={ChevronDown}
                disabled={disabled || (!pendingGen && (full || genFull))}
                className="w-6 rounded-l-none px-0 shadow-[0_1px_0_#ffffff0d_inset,0_0_0_1px_var(--color-line),-1px_0_0_0_var(--color-line)]"
              />
            }
          />
        </fieldset>
        <Button size="sm" icon={Link} disabled={disabled || full || custom.length >= maxCustom} aria-expanded={adding === "custom"} onClick={() => setAdding((a) => (a === "custom" ? null : "custom"))}>
          Custom domain
        </Button>
        {/* An isolate function answers HTTP only: no raw TCP/UDP ports (existing ones still show, to delete). */}
        {!(fn && isolate) && (
          <>
            <Button size="sm" icon={EthernetPort} disabled={disabled || tcp.length >= maxTcp} aria-expanded={adding === "tcp"} onClick={() => setAdding((a) => (a === "tcp" ? null : "tcp"))}>
              TCP proxy
            </Button>
            <Button size="sm" icon={ChevronsLeftRightEllipsis} disabled={disabled || tcp.length >= maxTcp} aria-expanded={adding === "udp"} onClick={() => setAdding((a) => (a === "udp" ? null : "udp"))}>
              UDP port
            </Button>
          </>
        )}
        <Button size="sm" icon={Waypoints} disabled={disabled || full} aria-expanded={adding === "tunnel"} title="Publish a name through Cloudflare Tunnel or Tailscale, with no port open on this host" onClick={() => setAdding((a) => (a === "tunnel" ? null : "tunnel"))}>
          Through a tunnel
        </Button>
      </div>
      {fn && (
        <p className="flex items-start gap-1.5 text-2xs text-fg-subtle">
          <Info size={12} className="mt-px shrink-0" aria-hidden />
          <span className="min-w-0">Adding a domain publishes this function: it answers there even when Public is off.</span>
        </p>
      )}

      <AnimatePresence initial={false}>
        {limit && (
          <motion.output
            key="limit"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="block overflow-hidden"
          >
            <span className="flex items-start gap-2 rounded-sm bg-accent/[0.08] px-2.5 py-2 text-xs text-accent">
              <Info size={14} className="mt-px shrink-0" />
              <span className="min-w-0">
                {limit.text} An admin can raise it in Settings › Networking, or run <span className="font-mono text-2xs select-all">kild config set {limit.key} {limit.next}</span>
              </span>
              <CopyButton text={`kild config set ${limit.key} ${limit.next}`} what="command" />
            </span>
          </motion.output>
        )}
      </AnimatePresence>
    </div>
  );
}

function DomainRow({
  d,
  editing,
  disabled,
  taken,
  cname,
  servicePort,
  fn,
  ca,
  problem,
  port,
  staged,
  http,
  resourceId,
  testOpen,
  onTestOpen,
  whyOpen,
  onWhyOpen,
  of,
  service,
  ports,
  moving,
  onVia,
  addresses,
  trustOpen,
  onTrustOpen,
  dnsOpen,
  onDnsOpen,
  onEdit,
  onFill,
  onDone,
  onDelete,
  onMore,
  publisher,
  cover,
  coverKnown = true,
  publishers,
  where,
}: {
  d: PublicDomain;
  /** Generated domains: the publisher its name was made under (D126), shown as a glyph. */
  publisher?: PublisherView;
  /** Custom domains: the publisher whose wildcard already answers it (D153): no DNS step. */
  cover?: PublisherView;
  publishers?: PublisherView[];
  /** The publishers answered: until then a custom domain may still turn out covered, so its DNS isn't checked yet. */
  coverKnown?: boolean;
  where?: Where;
  editing: boolean;
  disabled?: boolean;
  taken: string[];
  cname: string;
  servicePort?: number;
  /** Set for a function's domains: they go to its handler, not a port. */
  fn?: FnTarget;
  /** The local CA (D125), for the trust hint on its domains. */
  ca?: LocalCa;
  /** The Trust certificate panel is open. */
  trustOpen?: boolean;
  onTrustOpen?: (open: boolean) => void;
  /** The router can't serve it (D78): what and how to fix it. */
  problem?: string;
  /** TCP/UDP: the port's state from the server (D98); undefined: no running deployment has it. */
  port?: RoutePort;
  /** A web domain that no deployment has yet. */
  staged?: boolean;
  /** TCP: its HTTP addresses' button, at the end of the second line or, in a narrow row, under it. */
  http?: React.ReactNode;
  resourceId?: string;
  /** TCP/UDP: the connection test panel is open (it runs the test). */
  testOpen?: boolean;
  onTestOpen?: (open: boolean) => void;
  /** Not reachable: the popup that says why is open. */
  whyOpen?: boolean;
  onWhyOpen?: (open: boolean) => void;
  /** TCP/UDP: this port, once it is saved. */
  of?: PortRef;
  service: string;
  ports?: PortContext;
  /** The service goes to another server for this port. */
  moving?: PortSwitch;
  /** The port was opened on that server. */
  onVia: (to: string) => void;
  /** TCP: its HTTP addresses, the way around a name that leads elsewhere. */
  addresses?: { made: number; blocked: string | false; open(): void };
  /** Custom: the DNS records to create are shown. */
  dnsOpen?: boolean;
  onDnsOpen?: (open: boolean) => void;
  onEdit: () => void;
  /** Gives a pending entry (no host yet) its address; undefined while there is no domain base. */
  onFill?: () => void;
  onDone: (next?: PublicDomain) => void;
  onDelete: () => void;
  /** Opens the row's menu at the button. */
  onMore: (e: React.MouseEvent) => void;
}) {
  const address = addressOf(d, port, useSetting("ui.forms.domains.tcp_host"));
  const portAt = isPort(d) ? address.lastIndexOf(":") : address.length;
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const poll = useSetting("ui.forms.domains.dns_poll");
  const check = useQuery({
    queryKey: qk.domainDns(d.host, cname),
    queryFn: () => api.checkDomainDns(d.host, cname),
    enabled: d.kind === "custom" && !editing && !cover && coverKnown,
    refetchInterval: (q) => (q.state.data?.ready ? false : poll),
    retry: false,
  });
  const isP = isPort(d);
  const canTest = isP && !!d.publicPort && !!resourceId;
  const test = useQuery({
    queryKey: ["port-test", resourceId, d.kind, d.publicPort],
    queryFn: () => api.testPort(resourceId!, d.kind as "tcp" | "udp", d.publicPort!),
    enabled: canTest && !!testOpen,
    staleTime: Infinity,
    gcTime: 0,
    retry: false,
  });
  const pending = !d.host;
  // TCP/UDP: the server's state (D98). "idle": no running deployment has the port.
  const portTone = !isP || !d.publicPort ? null : !port ? "idle" : port.state === "listening" || port.state === "closed" ? "ok" : port.state === "error" || ((port.state === "proxied" || port.state === "unreachable") && !d.closed) ? "problem" : "wait";
  const waiting = pending || (d.kind === "custom" && !cover && !check.data?.ready) || (isP && !d.publicPort) || portTone === "wait";
  const tone: RowTone = moving ? "wait" : problem || portTone === "problem" ? "problem" : waiting ? "wait" : portTone === "idle" || staged ? "idle" : "ok";
  // Its popup says why and how to fix it, and nothing else on the row does.
  const unreachable = !problem && portTone === "problem" && unreached(port) ? port : undefined;
  // It stays while somebody looks at it: the way opens, and the popup shows that.
  const why = unreachable ?? (whyOpen && port && !problem && !d.closed ? port : undefined);
  const serverName = usePlacementOptions().data?.nodes.find((n) => n.id === d.via)?.name;
  const opensOn = isP && d.via ? ((port?.via === d.via && port.viaName) || serverName || "another server") : undefined;
  const status = problem
    ? problem
    : unreachable
    ? "Not reachable"
    : pending
    ? onFill
      ? "No address yet: press Generate to give it one."
      : "No address yet: this server has no generated-domain base. Set ui.forms.domains.base in Settings › Networking (kild config set ui.forms.domains.base apps.example.com)."
    : isP
      ? !d.publicPort
        ? "The server picks a free public port from its pool when you save, and keeps it."
        : (port?.message ?? NOT_RUNNING)
      : !waiting
        ? staged
          ? NOT_SERVED
          : cover
          ? `Serving: *.${cover.base} (${cover.name}) already answers it, so it needs no DNS record`
          : "Serving"
        : check.data
          ? (check.data.message ?? "Waiting for DNS: create the record that DNS records shows.")
          : check.error
            ? `Couldn't check DNS: ${errorText(check.error)}`
            : "Checking whether its DNS record is in place.";
  const word = moving ? `Moving to ${moving.toName}` : problem ? (isP ? "Not open" : "Not served") : portTone === "problem" ? portWord(d, port) : pending ? "No address yet" : isP ? (portTone ? portWord(d, port) : "Not saved yet") : waiting ? (check.data ? "Waiting for DNS" : check.error ? "DNS check failed" : "Checking DNS") : staged ? "Not deployed" : undefined;
  // In full under the line: what is broken, and what a click here can't fix.
  const reason = problem ?? (portTone === "problem" ? (unreachable ? undefined : port?.message) : pending && !onFill ? status : undefined);
  // narrower, the longest word has no room beside PROXY v2: then all go below, so that a new state moves nothing
  const wideWord = d.proxyProtocol ? "@max-[20rem]:basis-full" : undefined;
  const runTest = () => (testOpen ? test.refetch() : onTestOpen?.(true));
  const apex = d.host.replace(/^\*\./, "").split(".").length === 2;
  // Local-CA trust (D125): probed once a web domain is served (not while it waits for DNS or an address).
  const internal = !isP && d.kind !== "tunnel" && !pending && !d.host.startsWith("*.") && isInternalHost(d.host, ca);
  const hintOn = useSetting("ui.forms.domains.trust_hint") && internal && !waiting && !editing;
  const probe = useTrustProbe(d.host, hintOn || (internal && !!trustOpen));
  const trustHint = showTrustHint(hintOn, probe.data);

  if (d.kind === "tunnel") return <TunnelDomainRow d={d} editing={editing} disabled={disabled} taken={taken} onEdit={onEdit} onDone={onDone} onDelete={onDelete} onMore={onMore} />;
  if (editing)
    return (
      <div className="p-2">
        <AddForm
          kind={d.kind}
          initial={d}
          used={[]}
          defPort={d.port ?? 0}
          servicePort={servicePort}
          fn={fn}
          // DNS said that a port's name leads past the tunnel. Nobody asks for a closed one, which people don't connect to by its name.
          publishers={d.closed || (port && port.state !== "proxied" && port.state !== "closed") ? undefined : publishers}
          where={where}
          taken={taken}
          onCancel={() => onDone()}
          onAdd={async (host, to, pp) => {
            if (isPort(d)) return onDone(withProxy({ ...d, port: to }, d.kind === "tcp" && !!pp));
            const renamed = d.kind === "generated" && !!d.host && host !== d.host;
            // A new name breaks links to the old one, as Publish via does: ask first.
            if (
              renamed &&
              !(await confirm({
                title: `Rename ${d.host}?`,
                body: `It becomes ${host}. ${d.host} stops answering once this change is deployed, so update any links, OAuth callbacks or webhooks that use it.`,
                confirmLabel: "Rename",
                danger: true,
              }))
            )
              return;
            onDone(withTarget({ ...d, host: d.kind === "custom" || renamed ? host : d.host }, to));
          }}
        />
      </div>
    );

  return (
    <div data-port-row className="group/dom @container px-2.5 py-2">
      <div className="flex items-center gap-2">
        <Tip content={status}>
          <span
            className={cn(
              "grid size-4 shrink-0 place-items-center transition-[color] duration-200",
              toneClass[tone],
            )}
          >
            <AnimatePresence initial={false} mode="popLayout">
              <motion.span
                key={tone}
                className="grid place-items-center"
                initial={{ scale: 0.4, opacity: 0 }}
                animate={{ scale: 1, opacity: 1 }}
                exit={{ scale: 0.4, opacity: 0 }}
                transition={bouncy}
              >
                {tone === "problem" ? (
                  <TriangleAlert size={14} aria-label={status} />
                ) : tone === "wait" ? (
                  <Clock3 size={14} aria-label={status} />
                ) : tone === "idle" ? (
                  <CircleDashed size={14} aria-label={status} />
                ) : (
                  <CircleCheck size={14} aria-label={isP ? status : "Serving"} />
                )}
              </motion.span>
            </AnimatePresence>
          </span>
        </Tip>
        {/* A long host is cut, never its port. */}
        <span className={cn("flex min-w-0 flex-1 text-xs", pending ? "text-fg-subtle" : "font-mono text-fg")} title={pending ? status : address}>
          <span className="truncate">{pending ? (isP ? portName(d) : "Generated domain") : address.slice(0, portAt)}</span>
          {!pending && isP && <span className="shrink-0">{address.slice(portAt)}</span>}
        </span>
        <span className="flex shrink-0 items-center opacity-60 transition-opacity duration-150 group-focus-within/dom:opacity-100 group-hover/dom:opacity-100">
          {!pending && (!isP || !!d.publicPort) && !noAddress(d, port) && <CopyButton text={address} what={isP ? "address" : "domain"} className="size-7" />}
          {isP && (
            <IconButton
              label={!resourceId ? "Test connection (save the service first)" : !d.publicPort ? "Test connection (the public port is assigned when you save)" : testOpen ? "Test again" : "Test connection"}
              icon={Activity}
              size="icon-sm"
              disabled={!canTest}
              onClick={runTest}
              className={whenWide}
            />
          )}
          <IconButton label="Edit" icon={Pencil} size="icon-sm" disabled={disabled} onClick={onEdit} className={whenWide} />
          <IconButton label="Delete" icon={Trash2} size="icon-sm" disabled={disabled} onClick={onDelete} className={cn(whenWide, "hover:not-disabled:text-danger")} />
          <IconButton label="More" icon={Ellipsis} size="icon-sm" onClick={onMore} aria-haspopup="menu" />
        </span>
      </div>
      <Meta wide={d.proxyProtocol} reason={reason} aside={pending && onFill ? <Button size="xs" icon={Zap} disabled={disabled} onClick={onFill}>Generate</Button> : http}>
        <span className={metaPart}>
          <ArrowRight size={11} aria-hidden className="mr-1 shrink-0" />
          {fn && !isP ? (
            <FnTargetLabel fn={fn} />
          ) : (
            <button type="button" disabled={disabled} onClick={onEdit} className="rounded-xs hover:not-disabled:text-fg k-ring" title={portTitle(d, servicePort)}>
              {isP || d.targetPort ? "Port" : "PORT"} <span className="font-mono text-fg-muted tabular">{isP ? d.port : (d.targetPort || servicePort || "")}</span>
            </button>
          )}
        </span>
        {isP && <span className={metaPart}>{d.kind.toUpperCase()}</span>}
        {d.kind === "tcp" && d.proxyProtocol && (
          <span className={metaPart}>
            <Tip content={PROXY_TIP}>
              <span>PROXY v2</span>
            </Tip>
          </span>
        )}
        {why ? (
          <NotReachable at={address} name={address.slice(d.kind === "udp" ? "udp://".length : 0, portAt)} port={why} via={d.via} word={word ?? "Open"} tone={tone} of={of} service={service} data={ports?.data} moving={moving} staged={!!of && ports?.staged && (port?.via ?? "server") !== (d.via ?? "server")} blocked={disabled && "Read only"} onVia={onVia} open={!!whyOpen} onOpenChange={(o) => onWhyOpen?.(o)} addresses={addresses} onTest={canTest ? () => onTestOpen?.(true) : undefined} className={wideWord} />
        ) : moving ? (
          <RowState word={word!} tone="wait" className={wideWord} tip={`${moving.message}. Click to see how far it is.`} onClick={() => showSwitch(moving)} />
        ) : word && <RowState word={word} tone={tone} className={wideWord} tip={canTest ? `${status}${port?.active ? ` ${port.active} connected now.` : ""} Click to test it.` : status} open={canTest ? !!testOpen : undefined} onClick={canTest ? () => onTestOpen?.(!testOpen) : undefined} />}
        {opensOn && (
          <span className={metaPart}>
            <Tip content={`The port is open on ${opensOn}. What comes in there goes to where the service runs.`}>
              <span className="truncate">via {opensOn}</span>
            </Tip>
          </span>
        )}
        {!problem && port && port.active > 0 && <span className={cn(metaPart, whenWide, "tabular")}>{port.active} connected</span>}
        {waiting && !pending && !isP && (
          <span className={metaPart}>
            <button type="button" aria-expanded={!!dnsOpen} onClick={() => onDnsOpen?.(!dnsOpen)} className="rounded-xs text-accent hover:underline k-ring">
              DNS records
            </button>
          </span>
        )}
        {cover && (
          <span className={metaPart}>
            <Tip content={`No DNS record needed: the wildcard *.${cover.base} of ${cover.name} already answers ${d.host}, so it is served at once.`}>
              <span className="truncate">via *.{cover.base}</span>
            </Tip>
          </span>
        )}
        <TrustChip show={trustHint} open={!!trustOpen} onToggle={() => onTrustOpen?.(!trustOpen)} />
        {/* Only when it isn't the plain router (the default says nothing); last on the line, so it moves nothing. */}
        {d.kind === "generated" && publisher && publisher.kind !== "router" && <PublisherChip p={publisher} className="ml-auto self-center" />}
      </Meta>
      {/* Custom domains: the connected DNS provider's records and steps (D201), all in src/dns. */}
      {d.kind === "custom" && !pending && !cover && coverKnown && <DnsDomainStatus host={d.host} target={cname} environmentId={where?.environmentId} />}
      <AnimatePresence initial={false}>
        {internal && trustOpen && ca && (
          <motion.div
            key="trust"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden pl-6"
          >
            <TrustPanel host={d.host} ca={ca} trusted={probe.data} plainHttp={isPlainHttpHost(d.host, ca)} onCheck={() => probe.refetch()} onClose={() => onTrustOpen?.(false)} />
          </motion.div>
        )}
        {canTest && testOpen && (
          <motion.div
            key="test"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden pl-6"
          >
            <div className="mt-1.5 flex flex-col gap-1.5 rounded-xs bg-bg/60 p-2 text-2xs">
              <output className="flex flex-col gap-1.5" aria-live="polite" aria-busy={test.isFetching || undefined}>
                {test.isPending ? (
                  <span className="text-fg-subtle">Testing {address}: syncing the routes, then connecting to the port and the app behind it…</span>
                ) : test.error ? (
                  <span className="text-danger">Couldn't run the test: {errorText(test.error)}</span>
                ) : (
                  <PortTestResult r={test.data!} said={reason} />
                )}
              </output>
              <span className="flex gap-1">
                <Button size="xs" variant="ghost" icon={Activity} pending={test.isFetching} onClick={() => test.refetch()}>
                  Test again
                </Button>
                <Button size="xs" variant="ghost" icon={X} onClick={() => onTestOpen?.(false)}>
                  Close
                </Button>
              </span>
            </div>
          </motion.div>
        )}
        {waiting && dnsOpen && !isP && (
          <motion.div
            key="dns"
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden pl-6"
          >
            <div className="mt-1.5 grid grid-cols-[auto_1fr_auto] items-center gap-x-2 gap-y-1 rounded-xs bg-bg/60 p-2 text-2xs">
              <span className="text-fg-subtle">Type</span>
              <span className="text-fg-subtle">Name → value</span>
              <span />
              <span className="font-mono text-fg">{apex ? "ALIAS" : "CNAME"}</span>
              <span className="min-w-0 truncate font-mono text-fg-muted" title={`${d.host} → ${cname}`}>
                {d.host} → {cname}
              </span>
              <CopyButton text={cname} what="record value" />
            </div>
            {apex && <p className="mt-1 text-2xs text-fg-subtle">A root domain can't have a CNAME: use ALIAS, ANAME or CNAME flattening at your DNS provider.</p>}
            {check.data?.found?.length ? (
              <p className="mt-1 text-2xs text-fg-subtle">
                Resolves now to <span className="font-mono text-fg-muted">{check.data.found.join(", ")}</span>
              </p>
            ) : null}
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}

/** A connection test's outcome: the verdict, each check, and how to reach the port from elsewhere. */
/** said: what the row says already, so it is not said twice. Not reachable has its own popup. */
function PortTestResult({ r, said }: { r: PortTest; said?: string }) {
  const tone = r.state === "listening" || r.state === "closed" ? "text-live" : r.state === "error" || r.state === "proxied" || r.state === "unreachable" ? "text-danger" : r.state === "not_running" ? "text-fg-muted" : "text-warning";
  return (
    <>
      {r.message !== said && r.state !== "proxied" && r.state !== "unreachable" && <p className={cn("text-xs", tone)}>{r.message}</p>}
      {r.checks.length > 0 && (
        <ul className="flex flex-col gap-0.5">
          {r.checks.map((c) => (
            <li key={c.name} className="flex items-start gap-1.5">
              {c.result === "ok" ? (
                <CircleCheck size={12} className="mt-px shrink-0 text-live" aria-label="passed" />
              ) : c.result === "failed" ? (
                <CircleX size={12} className="mt-px shrink-0 text-danger" aria-label="failed" />
              ) : (
                <CircleMinus size={12} className="mt-px shrink-0 text-fg-subtle" aria-label="skipped" />
              )}
              <span className="min-w-0">
                <span className="text-fg-muted">{c.name}</span>
                {c.detail && <span className="text-fg-subtle">: {c.detail}</span>}
              </span>
            </li>
          ))}
        </ul>
      )}
      {r.hints?.map((h) => (
        <p key={h} className="flex items-start gap-1.5 text-fg-subtle">
          <Info size={12} className="mt-px shrink-0" aria-hidden />
          <span className="min-w-0">{h}</span>
        </p>
      ))}
    </>
  );
}

/** Where a domain is being added: the environment (its publishers and your draft) and the resource (its own names aren't taken). */
type Where = { environmentId?: string; resourceId?: string };

/**
 * Whether host is free in the whole instance (GET /v1/domains/available), asked once typing pauses for
 * ui.forms.domains.check_debounce. `now` asks at once (submit), reusing a fresh answer.
 */
function useAvailability(host: string, on: boolean, where: Where = {}) {
  const wait = useSetting("ui.forms.domains.check_debounce");
  const qc = useQueryClient();
  const [settled, setSettled] = useState(host);
  useEffect(() => {
    const t = setTimeout(() => setSettled(host), wait);
    return () => clearTimeout(t);
  }, [host, wait]);
  const opts = (h: string) => ({
    queryKey: qk.domainAvailable(h, where.environmentId, where.resourceId),
    queryFn: () => api.checkDomainAvailable(h, { environmentId: where.environmentId || undefined, resourceId: where.resourceId || undefined }),
    staleTime: 10_000,
    retry: false,
  });
  const q = useQuery({ ...opts(settled), enabled: on && settled === host });
  return { data: on && settled === host ? q.data : undefined, now: () => qc.fetchQuery(opts(host)) as Promise<DomainAvailability> };
}

/** A check mark that springs in once the server says the name is free; its slot is always there, so nothing moves. */
function FreeMark({ show }: { show: boolean }) {
  const bouncy = useSpring("bouncy");
  return (
    <span className="pointer-events-none absolute top-1/2 right-2 grid size-3.5 -translate-y-1/2 place-items-center text-live">
      <AnimatePresence initial={false}>
        {show && (
          <motion.span key="free" initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={bouncy} className="grid place-items-center">
            <CircleCheck size={13} aria-label="Free" />
          </motion.span>
        )}
      </AnimatePresence>
    </span>
  );
}

function AddForm({
  kind,
  initial: edited,
  draft,
  used,
  defPort,
  servicePort,
  fn,
  publishers,
  where,
  taken,
  ports,
  onAdd,
  onCancel,
}: {
  kind: PublicDomain["kind"];
  /** The entry that is edited. */
  initial?: PublicDomain;
  /** A new entry whose name is made already. */
  draft?: PublicDomain;
  /** What the service has: a public port is not suggested twice. */
  used: PublicDomain[];
  defPort: number;
  servicePort?: number;
  /** A function's web domain: no port field (it goes to the handler). */
  fn?: FnTarget;
  /** For the wildcard cover of a custom domain (D153). */
  publishers?: PublisherView[];
  /** For the availability check. */
  where?: Where;
  taken: string[];
  /** For a new TCP or UDP port: the service it is for. */
  ports?: PortContext;
  /** port: undefined for a web domain that follows the service's PORT. proxyProtocol: TCP only. on: open it on another server. */
  onAdd: (host: string, port: number | undefined, proxyProtocol?: boolean, on?: AddOn) => void | Promise<void>;
  onCancel: () => void;
}) {
  const tcpOverride = useSetting("ui.forms.domains.tcp_host");
  const routerBase = useSetting("ui.forms.domains.base");
  // Web domains: the port is optional (empty = the service's PORT); TCP/UDP need one.
  const web = kind === "generated" || kind === "custom";
  const noPort = web && !!fn;
  const initial = edited ?? draft;
  const [host, setHost] = useState(initial?.host ?? "");
  // A generated domain's first label is editable; its base (everything after it) stays.
  const genBase = kind === "generated" && edited?.host ? edited.host.slice(edited.host.indexOf(".") + 1) : "";
  const [sub, setSub] = useState(genBase ? edited!.host.split(".")[0]! : "");
  const [typed, setTyped] = useState(edited ? String((web ? edited.targetPort : edited.port) || "") : null);
  const portRef = useRef<HTMLInputElement>(null);
  const suggest = useSuggestedPorts(noPort ? undefined : where?.resourceId);
  const proto = kind === "udp" ? "udp" : "tcp";
  const has = (n: number) => used.some((d) => d.kind === kind && d.port === n);
  const items = suggest.data?.items.filter((p) => p.protocol === proto && (web || !has(p.port))) ?? [];
  const pick = suggest.data?.[web ? "web" : proto] ?? 0;
  // The first good one is filled in while nobody typed, and stays: a later answer changes the chips, not the field.
  const [filled, setFilled] = useState(0);
  if (!filled && typed === null && pick && (web ? pick !== servicePort : !has(pick))) setFilled(pick);
  // Several, and the usual one is not among them: an empty field asks, where a wrong number would not.
  const port = typed ?? (filled ? String(filled) : web || (items.length > 0 && !items.some((p) => p.port === defPort)) ? "" : String(defPort));
  const [tried, setTried] = useState(false);
  const [proxy, setProxy] = useState(!!initial?.proxyProtocol);
  const proxyId = useId();
  const saveRef = useRef<HTMLButtonElement>(null);
  const spring = useSpring("snappy");
  const needsHost = kind === "custom";
  const name = needsHost ? canonHost(host) : genBase ? `${sub}.${genBase}` : (initial?.host ?? "");
  const hErr = needsHost ? hostError(name, taken) : null;
  const lErr = genBase ? (dnsLabelError(sub) ?? (taken.includes(name) ? "This service already has that name" : null)) : null;
  const p = Number(port);
  const follows = noPort || (web && port === "");
  const pErr = follows || portOk(p) ? null : web ? "Port 1–65535, or empty for the service's PORT" : port === "" && items.length > 0 ? "Pick one of its ports, or type one" : "Port 1–65535";
  const to = follows ? servicePort : p;
  const local = !noPort && items.some((x) => x.port === to && x.loopback);
  const silent = web && follows && !noPort && !!servicePort && !!suggest.data?.live && !items.some((x) => x.port === servicePort) && items.some((x) => x.from[0] === "listening" && !x.loopback);
  // Only a new name is checked: an unchanged one is this service's already.
  const fresh = (needsHost || !!genBase) && !hErr && !lErr && name !== canonHost(edited?.host ?? "");
  const avail = useAvailability(name, fresh, where);
  const aErr = avail.data && !avail.data.available ? (avail.data.message ?? "That name is taken.") : null;
  const cover = needsHost && !hErr ? wildcardCover(publishers, name) : undefined;
  const submit = async (on?: AddOn) => {
    setTried(true);
    if (hErr || lErr || pErr) return;
    if (fresh) {
      // A failed check (an older server, the network) lets it through: staging refuses a taken name anyway.
      const r = await avail.now().catch(() => undefined);
      if (r && !r.available) return;
    }
    await onAdd(name, follows ? undefined : p, kind === "tcp" ? proxy : undefined, on);
  };
  const keys = (e: React.KeyboardEvent) => {
    if (e.key === "Enter") {
      e.preventDefault();
      saveRef.current?.click(); // through the button, so a slow check shows its spinner
    } else if (e.key === "Escape") {
      e.stopPropagation();
      onCancel();
    }
  };
  // Name problems show as you type; an empty field only once you tried to save.
  const err = aErr ?? (tried ? (hErr ?? lErr ?? pErr) : genBase ? lErr : needsHost && host.trim() && hErr !== "Type a domain, like api.example.com" ? hErr : null);
  const portNote = noPort ? "Requests go to the function's fetch handler." : local ? `Port ${to} listens on 127.0.0.1 only, so nothing outside reaches it. Start the app on 0.0.0.0:${to}.` : silent ? `Nothing listens on the service's PORT (${servicePort}): pick one of its ports.` : web ? `Empty port: the service's PORT${servicePort ? ` (${servicePort})` : ""}.` : null;
  const hostNote = needsHost
    ? cover
      ? `*.${cover.base} (${cover.name}) already answers it: no DNS record needed, served at once.`
      : (coverNote(publishers, name) ?? "You'll get the DNS record to create next.")
    : genBase && name !== edited?.host
      ? `${edited!.host} stops answering once deployed.`
      : null;
  // A tunnel carries websites only: say it before the port has a name nobody can connect by.
  const raw = kind === "tcp" || kind === "udp" ? tcpHost(initial?.host || `${kind}.${routerBase}`, tcpOverride) : "";
  const tunnel = raw ? wildcardCover(publishers, raw) : undefined;
  // With several servers Kild knows more: it tried this one from outside.
  const elsewhere = usePlacementOn() && !web && !initial && !!where?.resourceId;
  const servers = usePortServers(where?.resourceId, kind === "udp" ? "udp" : "tcp", 0, elsewhere);
  const here = servers.data?.items.find((s) => s.id === "server");
  const nobody = elsewhere && !!here && !here.usable;
  const tunnelNote =
    tunnel && tunnel.kind !== "router" && !nobody
      ? `${raw} leads into ${tunnel.name}, which carries websites only, so nobody can connect to the port by that name unless it has a DNS record of its own (DNS only). ${kind === "tcp" ? "Add it, then make an HTTP address for it (people connect with Kild TCP), or set" : "Set"} another name first: Settings › Networking › TCP/UDP address host.`
      : null;
  const note = err ?? (hostNote || portNote || tunnelNote);
  const free = fresh && !!avail.data?.available;
  return (
    <div className="flex flex-col gap-1">
      <div className="flex items-center gap-2">
        {needsHost ? (
          <div className="relative min-w-0 flex-1">
            <Input autoFocus mono value={host} placeholder="api.example.com" aria-label="Domain" aria-invalid={!!(err && (hErr || aErr)) || undefined} spellCheck={false} autoComplete="off" onChange={(e) => setHost(e.target.value)} onKeyDown={keys} className="pr-7" />
            <FreeMark show={free} />
          </div>
        ) : genBase ? (
          <div className="relative min-w-0 flex-1">
            <Input
              autoFocus
              mono
              value={sub}
              aria-label="Subdomain"
              aria-invalid={!!(lErr || aErr) || undefined}
              spellCheck={false}
              autoComplete="off"
              maxLength={63}
              onChange={(e) => setSub(normalizeLabel(e.target.value))}
              onKeyDown={keys}
              // The base sits inside the field as a fixed suffix; ch is the mono font's glyph width.
              style={{ paddingRight: `calc(${genBase.length + 1}ch + 1.75rem)` }}
            />
            <span className="pointer-events-none absolute top-1/2 right-7 max-w-[60%] -translate-y-1/2 truncate font-mono text-xs text-fg-subtle" title={`.${genBase}`}>
              .{genBase}
            </span>
            <FreeMark show={free} />
          </div>
        ) : (
          <span className="min-w-0 flex-1 truncate text-xs text-fg-muted" title={kind === "tcp" || kind === "udp" ? `Kild picks a free public ${kind.toUpperCase()} port when you save, and keeps it.` : initial?.host}>
            {kind === "tcp" || kind === "udp" ? (initial?.publicPort ? label(initial, tcpOverride) : `Public ${kind.toUpperCase()} port, picked on save`) : (initial?.host ?? "")}
          </span>
        )}
        <ArrowRight size={12} className="shrink-0 text-fg-subtle" aria-hidden />
        {noPort ? (
          <span className="shrink-0 text-2xs text-fg-subtle">
            <FnTargetLabel fn={fn!} />
          </span>
        ) : (
        <div className="relative w-[5.5rem] shrink-0">
          <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-2xs text-fg-subtle">Port</span>
          <Input
            ref={portRef}
            autoFocus={!needsHost && !genBase}
            mono
            inputMode="numeric"
            aria-label="Target port"
            aria-invalid={!!(tried && pErr) || undefined}
            placeholder={web ? String(servicePort ?? "PORT") : undefined}
            value={port}
            onChange={(e) => setTyped(e.target.value.replace(/\D/g, "").slice(0, 5))}
            onKeyDown={keys}
            className="pl-10 tabular"
          />
        </div>
        )}
        <Button size="xs" variant="ghost" onClick={onCancel} title="Esc">
          Cancel
        </Button>
        <Button ref={saveRef} size="xs" variant={nobody ? "secondary" : "primary"} onClick={() => submit()} title={nobody ? "Add it on this server all the same" : "Enter"}>
          {edited ? "Save" : "Add"}
        </Button>
      </div>
      {!noPort && where?.resourceId && (
        <SuggestedPorts
          query={suggest}
          items={items}
          taken={!!suggest.data?.items.some((x) => x.protocol === proto)}
          value={to ?? 0}
          onPick={(n) => {
            setTyped(String(n));
            portRef.current?.focus();
          }}
        />
      )}
      {kind === "tcp" && (
        <Tip content={PROXY_TIP}>
          <div className="flex w-fit items-center gap-1.5 text-2xs text-fg-muted">
            <Switch id={proxyId} checked={proxy} onCheckedChange={setProxy} />
            <label htmlFor={proxyId}>Send the client's address (PROXY protocol v2)</label>
          </div>
        </Tip>
      )}
      {note && (
        <span className={cn("text-2xs", err ? "text-danger" : "text-fg-subtle")} role={err ? "alert" : local || silent ? "status" : undefined}>
          {err ?? (
            <>
              {hostNote} <span className={local || silent ? "text-warning" : undefined}>{portNote}</span> {tunnelNote}
            </>
          )}
        </span>
      )}
      <AnimatePresence initial={false}>
        {nobody && (
          <motion.div key="elsewhere" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-px overflow-hidden px-px">
            <section className="mt-1 mb-px flex flex-col gap-2 rounded-sm bg-surface-2 p-2.5 text-xs shadow-[0_0_0_1px_var(--color-line)]">
              <Tip content={whyNot(here)}>
                <h4 className="w-fit font-medium text-fg">Nobody gets to {kind.toUpperCase()} ports of this server</h4>
              </Tip>
              <Elsewhere
                kind={kind === "udp" ? "udp" : "tcp"}
                answer={{ ...servers.data!, items: servers.data!.items.filter((s) => s.id !== "server") }}
                error={servers.error}
                trying={servers.isFetching}
                stuck
                data={!!ports?.data}
                runBlocked={ports?.data ? "Add the port first, then switch: its data moves along" : ports?.runOn ? undefined : "Where it runs cannot be set for it"}
                onAgain={() => void servers.refetch()}
                onProxy={(to) => submit({ server: to.id })}
                onRun={(to) => submit({ server: to.id, run: true })}
              />
            </section>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
