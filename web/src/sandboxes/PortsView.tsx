// A sandbox's Ports tab (D119): expose a port and get its https URL at once
// (E2B's getHost), private by default with the sandbox's access token, an
// optional custom domain with its DNS state, the ports listening inside as
// one-click suggestions, and every row's actions in its context menu.
// Each port is published through a publisher (D126): the router, Cloudflare
// Tunnel or Tailscale, net.publish.sandbox_ports by default, picked per port
// in the add form or moved with "Publish via ▸" (the URL changes, so it asks).
import { useQuery } from "@tanstack/react-query";
import { ChevronDown, Copy, ExternalLink, Globe, KeyRound, Lock, MoreHorizontal, Plus, Route, SquareTerminal, Trash2, TriangleAlert } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type FormEvent, type ReactNode } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import { queryClient } from "@/app/queryClient";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu, useContextMenu } from "@/ui/context-menu";
import type { MenuEntry } from "@/ui/menu-types";
import type { PublisherView } from "@/publishing/api";
import { CopyButton } from "@/panel/CopyButton";
import { usePublishers, type Publishers } from "@/publishing/hooks";
import { publisherOfEntry, relabel } from "@/publishing/logic";
import { KIND_ICON, PublisherChip } from "@/publishing/PublisherChip";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { SpinnerFill, SpinnerTrace } from "@/ui/spinners";
import { DropdownMenu } from "@/ui/dropdown";
import { toneText } from "@/ui/status";
import { toast } from "@/ui/toast";
import { Tip } from "@/ui/tooltip";
import { sandboxesApi, type PortExpose, type Sandbox, type SandboxPort, type SandboxPortList } from "./api";
import { copy } from "./actions";
import { curlFor, listenHint, openUrl, parseDomain, parsePort, portLabel, portTone, suggestions } from "./ports-logic";
import { putSandbox, sandboxOf } from "./queries";

const qkPorts = (id: string) => ["sandbox-ports", id] as const;
const qkListening = (id: string) => ["sandbox-listening", id] as const;

/** Changes the cached sandbox's ports at once; sandbox.updated brings the server's copy right after. */
function patchPorts(s: Sandbox, f: (l: SandboxPort[]) => SandboxPort[]) {
  const cur = sandboxOf(s.environmentId, s.id) ?? s;
  putSandbox(s.environmentId, { ...cur, ports: f(cur.ports ?? []) });
}

async function exposePort(s: Sandbox, body: PortExpose) {
  const x = await toast.promise(sandboxesApi.expose(s.id, body), {
    loading: `Exposing port ${body.port}…`,
    success: (r) => ({ title: `Port ${r.port} is ${r.state === "ready" ? "live" : portLabel[r.state].toLowerCase()}`, description: r.url }),
    error: `Couldn't expose port ${body.port}`,
  });
  const { accessToken, openUrl: _open, ...port } = x;
  queryClient.setQueryData<SandboxPortList>(qkPorts(s.id), (l) => (l ? { ...l, accessToken: accessToken ?? l.accessToken } : l));
  if (accessToken && !queryClient.getQueryData(qkPorts(s.id))) void queryClient.invalidateQueries({ queryKey: qkPorts(s.id) });
  patchPorts(s, (l) => [...l.filter((p) => p.port !== port.port), port].sort((a, b) => a.port - b.port));
  return x;
}

async function removePort(s: Sandbox, p: SandboxPort) {
  const ok = await confirm({
    title: `Stop exposing port ${p.port}?`,
    body: `${p.url}${p.domain ? ` and ${p.domain}` : ""} stop answering at once. The app inside keeps running, and exposing the port again gives the same URL.`,
    confirmLabel: "Stop exposing",
    danger: true,
  });
  if (!ok) return;
  await toast.promise(sandboxesApi.unexpose(s.id, p.port), {
    loading: `Removing port ${p.port}…`,
    success: () => (patchPorts(s, (l) => l.filter((x) => x.port !== p.port)), { title: `Port ${p.port} is no longer exposed` }),
    error: `Couldn't remove port ${p.port}`,
  });
}

async function setPublic(s: Sandbox, p: SandboxPort, pub: boolean) {
  if (pub) {
    const ok = await confirm({
      title: `Make port ${p.port} public?`,
      body: `Anyone with ${p.url} reaches it, without the access token. Anything the app serves is then on the internet.`,
      confirmLabel: "Make public",
      danger: true,
    });
    if (!ok) return;
  }
  await exposePort(s, { port: p.port, domain: p.domain, public: pub, via: p.via });
}

/** Re-exposes the port through another publisher (D126); its URL changes, so it asks first. */
async function moveTo(s: Sandbox, p: SandboxPort, to: PublisherView) {
  const next = `https://${relabel(p.host, to.base)}`;
  const ok = await confirm({
    title: `Publish port ${p.port} through ${to.name}?`,
    body: `Its URL becomes ${next}. ${p.url} stops working at once, so update anything that uses it.${to.kind === "ts" ? " Only devices on your tailnet reach it." : ""}${p.public ? "" : " It stays private: it still needs the access token."}`,
    confirmLabel: `Move to ${to.name}`,
    danger: true,
  });
  if (ok) await exposePort(s, { port: p.port, domain: p.domain, public: p.public, via: to.via });
}

/** Who publishes the port, one checked: the row's publisher button and the row menu's submenu. */
function publisherItems(s: Sandbox, p: SandboxPort, pubs: Publishers): MenuEntry[] {
  const cur = publisherOfEntry(pubs.publishers, p.host, p.via);
  return pubs.publishers.map((x) => ({
    kind: "item",
    label: x.name,
    icon: KIND_ICON[x.kind],
    checked: x.via === cur?.via,
    disabled: x.via === cur?.via ? "Already published through it" : !x.base ? x.why || `${x.name} can't make names yet: set it up in Settings › Networking › Publishing.` : false,
    onSelect: () => void moveTo(s, p, x).catch(() => {}),
  }));
}

/** Who gets in, one checked (the row's access button). */
function accessItems(s: Sandbox, p: SandboxPort): MenuEntry[] {
  return [
    { kind: "item", label: "Private", icon: Lock, checked: !p.public, disabled: p.public ? false : "It is private: it needs the sandbox's access token", onSelect: () => void setPublic(s, p, false).catch(() => {}) },
    { kind: "item", label: p.public ? "Public" : "Public…", icon: Globe, checked: p.public, disabled: p.public ? "It is public: anyone with the URL reaches it" : false, onSelect: () => void setPublic(s, p, true).catch(() => {}) },
  ];
}

/** The row menu (exported for tests). */
export function portMenu(s: Sandbox, p: SandboxPort, token: string | undefined, pubs: Publishers): MenuEntry[] {
  const live = p.state === "ready" ? false : `It is ${portLabel[p.state].toLowerCase()}`;
  return [
    { kind: "item", label: "Open in browser", icon: ExternalLink, disabled: live, onSelect: () => window.open(openUrl(p, token), "_blank", "noopener") },
    { kind: "item", label: "Copy URL", icon: Copy, onSelect: () => copy(p.url, "URL") },
    ...(!p.public
      ? ([{ kind: "item", label: "Copy link that lets a browser in", icon: KeyRound, disabled: token ? false : "Loading the access token", onSelect: () => copy(openUrl(p, token), "Link") }] as MenuEntry[])
      : []),
    { kind: "item", label: "Copy curl command", icon: SquareTerminal, onSelect: () => copy(curlFor(p, token), "Command") },
    { kind: "separator" },
    p.public
      ? { kind: "item", label: "Make private", icon: Lock, onSelect: () => void setPublic(s, p, false).catch(() => {}) }
      : { kind: "item", label: "Make public…", icon: Globe, onSelect: () => void setPublic(s, p, true).catch(() => {}) },
    {
      kind: "submenu",
      label: "Publish via",
      icon: Route,
      disabled: pubs.loaded ? false : "Loading the publishers",
      items: publisherItems(s, p, pubs),
    },
    { kind: "separator" },
    { kind: "item", label: "Stop exposing…", icon: Trash2, danger: true, onSelect: () => void removePort(s, p).catch(() => {}) },
  ];
}

export function PortsView({ s }: { s: Sandbox }) {
  const poll = useSetting("ui.sandboxes.ports_poll");
  const list = useQuery({ queryKey: qkPorts(s.id), queryFn: () => sandboxesApi.ports(s.id), staleTime: Infinity });
  const running = s.state === "running";
  const listening = useQuery({
    queryKey: qkListening(s.id),
    queryFn: () => sandboxesApi.listening(s.id),
    enabled: running,
    refetchInterval: poll > 0 ? poll : false,
    retry: false,
  });
  const ports = s.ports ?? [];
  const pubs = usePublishers({ environmentId: s.environmentId });
  const token = list.data?.accessToken;
  const [pending, setPending] = useState<number[]>([]); // sent, not answered yet: shown at once (no wait for the router)
  const spring = useSpring("snappy");
  const listen = running ? listening.data : undefined;
  const hints = suggestions(listen, ports).filter((x) => !pending.includes(x.port));

  const expose = async (body: PortExpose) => {
    setPending((l) => [...l, body.port]);
    try {
      return await exposePort(s, body);
    } finally {
      setPending((l) => l.filter((x) => x !== body.port));
    }
  };

  return (
    <div className="flex flex-col gap-4 p-4">
      <AddPort s={s} pubs={pubs} defaultPublic={list.data?.defaultPublic ?? false} full={!!list.data && ports.length >= list.data.max} onExpose={expose}>
        <div className="flex h-7 items-center gap-1.5 overflow-x-auto px-1 text-2xs" aria-live="polite">
          <span className="shrink-0 text-fg-subtle">Listening:</span>
          {!running ? (
            <span className="text-fg-subtle">shown while the sandbox runs</span>
          ) : listening.error ? (
            <span className="truncate text-fg-subtle" title={errText(listening.error)}>
              couldn't read them ({errText(listening.error)})
            </span>
          ) : !listening.data ? (
            <span className="text-fg-subtle">checking…</span>
          ) : hints.length === 0 ? (
            <span className="text-fg-subtle">{listening.data.length ? "every listening port is exposed" : "nothing yet: start a server and it shows up here"}</span>
          ) : (
            <AnimatePresence initial={false} mode="popLayout">
              {hints.map((h) => (
                <motion.span key={h.port} layout initial={{ opacity: 0, scale: 0.9 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0, scale: 0.9 }} transition={spring}>
                  <Tip content={h.loopback ? `Listening on 127.0.0.1 only: the router can't reach it. Start it on 0.0.0.0:${h.port} first.` : `Expose port ${h.port}`}>
                    <button
                      type="button"
                      onClick={() => void expose({ port: h.port }).catch(() => {})}
                      className={cn(
                        "inline-flex h-6 items-center gap-1 rounded-full px-2 font-mono tabular-nums shadow-[0_0_0_1px_var(--color-line)] outline-none transition-[background-color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out active:scale-[0.96] focus-visible:ring-2 focus-visible:ring-accent",
                        h.loopback ? "text-warning hover:bg-warning/10" : "text-fg hover:bg-tint/[0.06]",
                      )}
                    >
                      {h.loopback ? <TriangleAlert size={11} aria-hidden /> : <Plus size={11} aria-hidden />}
                      {h.port}
                    </button>
                  </Tip>
                </motion.span>
              ))}
            </AnimatePresence>
          )}
        </div>
      </AddPort>

      <ul className="flex flex-col divide-y divide-line overflow-hidden rounded-md shadow-[0_0_0_1px_var(--color-line)]" aria-label="Exposed ports">
        <AnimatePresence initial={false}>
          {pending
            .filter((n) => !ports.some((p) => p.port === n))
            .map((n) => (
              <motion.li key={`pending-${n}`} layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0 }} transition={spring}>
                <div className="flex h-12 items-center gap-3 px-2.5">
                  <PortPill port={n}>
                    <SpinnerFill size={12} className="text-building" />
                  </PortPill>
                  <span className="text-xs text-fg-subtle">Programming the router…</span>
                </div>
              </motion.li>
            ))}
          {ports.map((p) => (
            <PortRow key={p.port} s={s} p={p} token={token} listening={listen} pubs={pubs} />
          ))}
        </AnimatePresence>
        {ports.length === 0 && pending.length === 0 && (
          <li className="k-rise rounded-md px-3 py-6 text-center text-[13px] text-pretty text-fg-subtle">
            No ports exposed. Start a server in the sandbox on 0.0.0.0 (for example <code className="font-mono text-xs text-fg-muted">python3 -m http.server 8000</code>) and expose its port:
            it gets its own https address at once, with no deploy.
          </li>
        )}
      </ul>

      <Access s={s} token={token} anyPrivate={ports.some((p) => !p.public)} />
    </div>
  );
}

/** A publisher's glyph for a select row (globe, cloud, network). */
function glyph(p: PublisherView) {
  const Icon = KIND_ICON[p.kind];
  return <Icon size={13} strokeWidth={1.9} aria-hidden />;
}

/** A field and a divider inside the add bar, which draws the box and the focus ring. */
const bare = "k-no-ring h-8 rounded-sm bg-transparent px-2.5 text-[13px] text-fg outline-none placeholder:text-fg-subtle aria-invalid:text-danger";
const rule = "h-4 w-px shrink-0 bg-line-strong";

/** The add bar. children: the line under it, whose place an error takes, so nothing moves. */
function AddPort({ s, pubs, defaultPublic, full, onExpose, children }: { s: Sandbox; pubs: Publishers; defaultPublic: boolean; full: boolean; onExpose(b: PortExpose): Promise<unknown>; children: ReactNode }) {
  const [port, setPort] = useState("");
  const [domain, setDomain] = useState("");
  const [vis, setVis] = useState<"private" | "public" | undefined>(undefined);
  // "": the default (net.publish.sandbox_ports at this sandbox's environment), resolved by the server.
  const [via, setVia] = useState("");
  const def = pubs.publishers.find((p) => p.via === pubs.sandboxVia);
  const picked = via ? pubs.publishers.find((p) => p.via === via) : def;
  const visibility = vis ?? (defaultPublic ? "public" : "private");
  const pp = parsePort(port);
  const dd = parseDomain(domain);
  const blocked =
    s.network === "none"
      ? "This sandbox has no network (created with network none): nothing outside can reach it."
      : s.state === "failed" || s.state === "stopped"
        ? `It is ${s.state}: create another sandbox.`
        : full
          ? "It exposes the most ports sandbox.ports.max_per_sandbox allows. Remove one first."
          : undefined;
  const error = pp.error ?? dd.error;
  const problem = error ?? blocked;
  const submit = async () => {
    if (!pp.port || dd.error || blocked) return;
    await onExpose({ port: pp.port, domain: dd.domain, public: visibility === "public", ...(via ? { via } : {}) }).then(
      () => {
        setPort("");
        setDomain("");
      },
      () => {},
    );
  };
  return (
    // Enter in a field clicks the submit button, whose onClick sends (and shows the busy state).
    <form onSubmit={(e: FormEvent) => e.preventDefault()} className="flex flex-col gap-2">
      {/* One bar, as a browser's address field: what is typed on the left, how it is published on the right. */}
      <div className="flex min-h-10 flex-wrap items-center gap-y-1 rounded-md bg-surface-2 p-1 shadow-[0_0_0_1px_var(--color-line)] transition-shadow duration-[calc(140ms*var(--k-dur,1))] ease-out hover:shadow-[0_0_0_1px_var(--color-line-strong)] has-[input:focus]:shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-accent)_70%,transparent),0_0_0_3px_color-mix(in_oklab,var(--color-accent)_22%,transparent)]">
        <input
          aria-label="Port"
          inputMode="numeric"
          placeholder="Port"
          value={port}
          onChange={(e) => setPort(e.target.value)}
          aria-invalid={!!pp.error || undefined}
          className={cn(bare, "w-16 shrink-0 font-mono tabular-nums placeholder:font-sans")}
        />
        <span aria-hidden className={rule} />
        <input
          aria-label="Custom domain (optional)"
          placeholder="Custom domain (optional)"
          value={domain}
          onChange={(e) => setDomain(e.target.value)}
          aria-invalid={!!dd.error || undefined}
          className={cn(bare, "min-w-44 flex-1")}
        />
        <div className="ml-auto flex shrink-0 items-center gap-1.5">
          <Segmented<"private" | "public">
            aria-label="Access"
            size="sm"
            value={visibility}
            onChange={setVis}
            className="bg-transparent shadow-none"
            items={[
              { value: "private", label: "Private", icon: Lock, title: "Needs the sandbox's access token (header, or the link Kild opens)" },
              { value: "public", label: "Public", icon: Globe, title: "Anyone with the URL reaches it" },
            ]}
          />
          <span aria-hidden className={rule} />
          <Select<string>
            aria-label="Publish via"
            variant="bare"
            className="h-7 w-32 min-w-0 rounded-sm px-2 text-[13px]"
            value={via}
            onChange={setVia}
            items={[
              ...(def ? [] : [{ value: "", label: "Default", description: "net.publish.sandbox_ports" }]),
              // The default is sent as "", so the server resolves it.
              ...pubs.publishers.map((p) => ({
                value: p === def ? "" : p.via,
                label: p.name,
                icon: glyph(p),
                badge: p === def ? "Default" : undefined,
                description: p.base ? `Names under ${p.base}` : (p.why ?? "Can't make names yet"),
                disabled: !p.base && p !== def,
              })),
            ]}
          />
          <Button type="submit" variant="primary" size="sm" icon={Plus} disabled={!pp.port || !!error || !!blocked} title={blocked ?? (picked ? `Publish through ${picked.name}` : undefined)} onClick={() => submit()}>
            Expose
          </Button>
        </div>
      </div>
      <div className="grid items-center *:col-start-1 *:row-start-1 *:transition-[opacity,visibility] *:duration-[calc(160ms*var(--k-dur,1))]">
        <div className={cn("min-w-0", problem && "invisible opacity-0")}>{children}</div>
        <p role={problem ? "alert" : undefined} className={cn("px-1 text-2xs text-pretty text-danger", !problem && "invisible opacity-0")}>
          {problem}
        </p>
      </div>
    </form>
  );
}

/** The port number and its state in one pill, the same width in every row. */
function PortPill({ port, children }: { port: number; children: ReactNode }) {
  return (
    <span className="inline-flex h-7 w-[4.75rem] shrink-0 items-center gap-2 rounded-sm bg-surface-2 px-2 shadow-[0_0_0_1px_var(--color-line)]">
      <span className="grid size-3 shrink-0 place-items-center">{children}</span>
      <span className="font-mono text-[13px] leading-none font-medium tabular-nums text-fg">{port}</span>
    </span>
  );
}

/** A fact of the row that opens the menu which changes it. Its width is fixed, so rows line up and a change moves nothing. */
function FactMenu({ label, entries, icon, className, children }: { label: string; entries: MenuEntry[]; icon: ReactNode; className: string; children: ReactNode }) {
  return (
    <DropdownMenu
      entries={entries}
      trigger={
        <button
          type="button"
          aria-label={label}
          className={cn(
            "group/fact k-ring inline-flex h-7 shrink-0 cursor-pointer items-center gap-1.5 rounded-xs px-2 text-xs text-fg-muted outline-none transition-[background-color,color,scale] duration-[calc(140ms*var(--k-dur,1))] ease-out hover:bg-tint/[0.06] hover:text-fg active:scale-[0.97] aria-expanded:bg-tint/[0.06] aria-expanded:text-fg @max-[44rem]:w-auto",
            className,
          )}
        >
          {icon}
          <span className="min-w-0 truncate @max-[44rem]:hidden">{children}</span>
          <ChevronDown size={11} aria-hidden className="ml-auto shrink-0 opacity-40 transition-opacity duration-[calc(140ms*var(--k-dur,1))] group-hover/fact:opacity-100 group-aria-expanded/fact:opacity-100" />
        </button>
      }
    />
  );
}

function PortRow({ s, p, token, listening, pubs }: { s: Sandbox; p: SandboxPort; token?: string; listening?: { port: number; loopback: boolean; exposed: boolean }[]; pubs: Publishers }) {
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => portMenu(s, p, token, pubs));
  const ready = p.state === "ready";
  const hint = ready ? listenHint(p.port, listening) : undefined;
  // A port that works says so with its dot; words are for what needs doing.
  const problem = hint ?? (ready ? undefined : p.message || portLabel[p.state]);
  const color = hint ? "text-warning" : toneText[portTone(p.state)];
  const publisher = publisherOfEntry(pubs.publishers, p.host, p.via);
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -4, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} exit={{ opacity: 0, scale: 0.97 }} transition={spring}>
      {/* oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu is a shortcut; every entry is also a button */}
      <div onContextMenu={menu} className="@container transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:bg-tint/[0.03]">
        {/* 48 px holds the address with or without a line under it, so the row keeps its height. */}
        <div className={cn("flex min-h-12 gap-x-3 gap-y-1 px-2.5 py-1.5 @max-[30rem]:flex-wrap", p.domain ? "items-start" : "items-center")}>
          <Tip content={hint ? "Nothing answers yet" : portLabel[p.state]}>
            <span className="inline-flex">
              <PortPill port={p.port}>
                {p.state === "provisioning" ? <SpinnerTrace size={12} className="text-building" /> : <span className={cn("size-1.5 rounded-full bg-current transition-colors duration-[calc(300ms*var(--k-dur,1))]", color)} />}
              </PortPill>
              <span className="sr-only">{portLabel[p.state]}</span>
            </span>
          </Tip>
          <div className={cn("min-w-0 flex-1 @max-[30rem]:order-last @max-[30rem]:basis-full", p.domain && "pt-1")}>
            <motion.div layout="position" transition={spring} className="flex h-5 items-center gap-1">
              <a
                href={openUrl(p, token)}
                target="_blank"
                rel="noopener noreferrer"
                title={p.host}
                className="k-ring min-w-0 truncate rounded-xs font-mono text-xs text-fg outline-none transition-colors duration-[calc(140ms*var(--k-dur,1))] hover:text-accent hover:underline"
              >
                {p.host}
              </a>
              <CopyButton text={p.url} what="URL" className="h-5" />
            </motion.div>
            {p.domain && <DomainLine p={p} />}
            <AnimatePresence initial={false} mode="popLayout">
              {problem && (
                // In full: what is wrong here ends with how to fix it.
                <motion.p key="problem" initial={{ opacity: 0 }} animate={{ opacity: 1 }} exit={{ opacity: 0 }} transition={spring} className={cn("text-2xs [overflow-wrap:anywhere]", p.state === "paused" ? "text-fg-subtle" : color)}>
                  {problem}
                </motion.p>
              )}
            </AnimatePresence>
          </div>
          <div className="flex shrink-0 items-center gap-1 @max-[30rem]:ml-auto">
            <FactMenu label={`Published through ${publisher?.name ?? "…"}: change`} entries={publisherItems(s, p, pubs)} className="w-32" icon={<PublisherChip p={publisher} />}>
              {publisher?.name}
            </FactMenu>
            <FactMenu label={`${p.public ? "Public" : "Private"}: change`} entries={accessItems(s, p)} className="w-24" icon={p.public ? <Globe size={12} aria-hidden /> : <Lock size={12} aria-hidden />}>
              {p.public ? "Public" : "Private"}
            </FactMenu>
            <Button size="xs" icon={ExternalLink} className="ml-1 h-7 px-2.5" aria-label="Open in browser" title={ready ? undefined : `It is ${portLabel[p.state].toLowerCase()}`} disabled={!ready} onClick={() => void window.open(openUrl(p, token), "_blank", "noopener")}>
              <span className="@max-[44rem]:hidden">Open</span>
            </Button>
            <IconButton label="More" size="icon-sm" icon={MoreHorizontal} onClick={(e) => openContextMenu({ clientX: e.clientX, clientY: e.clientY, currentTarget: e.currentTarget }, portMenu(s, p, token, pubs))} />
          </div>
        </div>
      </div>
    </motion.li>
  );
}

/** A custom domain and whether its DNS points at the generated host yet (the services' check, GET /v1/domains/check). */
function DomainLine({ p }: { p: SandboxPort }) {
  const poll = useSetting("ui.forms.domains.dns_poll");
  const check = useQuery({
    queryKey: qk.domainDns(p.domain!, p.host),
    queryFn: () => api.checkDomainDns(p.domain!, p.host),
    refetchInterval: (q) => (q.state.data?.ready ? false : poll),
    retry: false,
  });
  const ready = check.data?.ready;
  const word = ready ? "DNS ready" : check.data ? "Waiting for DNS" : check.error ? "DNS check failed" : "Checking DNS";
  const why = ready ? undefined : check.data ? (check.data.message ?? `Add a CNAME record ${p.domain} → ${p.host}`) : check.error ? `Couldn't check DNS: ${errText(check.error)}` : undefined;
  return (
    <div className="text-2xs">
      <p className="flex gap-1 text-fg-muted">
        <span className="truncate font-mono" title={p.domain}>
          {p.domain}
        </span>
        <span className={cn("shrink-0", ready ? "text-live" : "text-warning")}>· {word}</span>
      </p>
      {why && <p className="text-fg-subtle [overflow-wrap:anywhere]">{why}</p>}
    </div>
  );
}

function Access({ s, token, anyPrivate }: { s: Sandbox; token?: string; anyPrivate: boolean }) {
  const cmd = `curl -X POST "$KILD_URL/v1/sandboxes/${s.id}/ports" \\\n  -H "Authorization: Bearer $KILD_TOKEN" \\\n  -d '{"port":3000}'`;
  return (
    <div className="flex flex-col gap-3 border-t border-line pt-4">
      {anyPrivate && (
        <div className="flex items-center gap-2 text-[13px]">
          <KeyRound size={14} className="shrink-0 text-fg-subtle" />
          <span className="text-fg-muted">Access token</span>
          <code className="min-w-0 flex-1 truncate font-mono text-xs text-fg-subtle">{token ? `${token.slice(0, 4)}${"•".repeat(16)}` : "…"}</code>
          <Button size="xs" icon={Copy} disabled={!token} onClick={() => void (token && copy(token, "Access token"))}>
            Copy
          </Button>
        </div>
      )}
      {anyPrivate && (
        <p className="text-2xs text-pretty text-fg-subtle">
          Private ports let in requests with the <code className="font-mono">X-Kild-Access-Token</code> header, and browsers that opened the port's link from here once (it sets a cookie for that host).
        </p>
      )}
      <div className="flex flex-col gap-1.5">
        <div className="flex items-center justify-between">
          <h3 className="text-xs font-medium text-fg-muted">From code</h3>
          <IconButton label="Copy" size="icon-sm" icon={Copy} onClick={() => copy(cmd, "Command")} />
        </div>
        <pre className="overflow-x-auto rounded-md bg-surface-2 p-3 font-mono text-2xs leading-4 text-fg-muted">{cmd}</pre>
      </div>
    </div>
  );
}
