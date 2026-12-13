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
// Status: generated domains and TCP proxies are served at once; a custom one
// waits for its DNS record, checked with GET /v1/domains/check every
// ui.forms.domains.dns_poll until it points at the service, then springs to Serving.
// shortcut: polls REST; switch to ingress.v1 RouteStatus.hosts once the router status is relayed live.
import { useQuery } from "@tanstack/react-query";
import { ArrowRight, ChevronsLeftRightEllipsis, CircleCheck, Clock3, Copy, EthernetPort, ExternalLink, Info, Link, Pencil, Trash2, Zap } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { api } from "@/api/api";
import { qk } from "@/api/queries";
import type { PublicDomain } from "@/api/types";
import { errorText } from "@/panel/ops";
import { CopyButton } from "@/panel/CopyButton";
import { cn } from "@/lib/cn";
import { slugLabel } from "@/lib/dns";
import { useReduce, useSpring } from "@/lib/motion";
import { getSetting, useSetting } from "@/settings/store";
import { Button, IconButton } from "@/ui/button";
import { confirm } from "@/ui/confirm";
import { openContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Tip } from "@/ui/tooltip";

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

const portOk = (p: number) => Number.isInteger(p) && p >= 1 && p <= 65535;
/** A raw TCP or UDP port (not a web domain). */
export const isPort = (d: PublicDomain) => d.kind === "tcp" || d.kind === "udp";
/** `tcp.host:23817`, `udp://udp.host:23818`; before the server assigned the public port, `…:…`. */
export const label = (d: PublicDomain) => (isPort(d) ? `${d.kind === "udp" ? "udp://" : ""}${d.host}:${d.publicPort || "…"}` : d.host);
const urlOf = (d: PublicDomain) => (isPort(d) ? undefined : `https://${d.host.replace(/^\*\./, "")}`);
const portName = (d: PublicDomain) => (d.kind === "udp" ? "UDP port" : "TCP proxy");

type Adding = null | "custom" | "tcp" | "udp";

export function Domains({
  value,
  onChange,
  serviceName,
  disabled,
}: {
  value: unknown;
  onChange: (v: PublicDomain[] | undefined) => void;
  serviceName: string;
  disabled?: boolean;
}) {
  const list = Array.isArray(value) ? (value as PublicDomain[]) : [];
  const base = useSetting("ui.forms.domains.base");
  const max = useSetting("ui.forms.domains.max");
  const maxCustom = useSetting("ui.forms.domains.max_custom");
  const maxTcp = useSetting("ui.forms.domains.max_tcp");
  const defPort = useSetting("ui.forms.domains.default_port");
  const [adding, setAdding] = useState<Adding>(null);
  const [editing, setEditing] = useState<number | null>(null);
  const spring = useSpring("snappy");
  const reduce = useReduce();

  const web = list.filter((d) => !isPort(d));
  const custom = list.filter((d) => d.kind === "custom");
  // TCP and UDP ports share ui.forms.domains.max_tcp.
  const tcp = list.filter(isPort);
  const generated = list.find((d) => d.kind === "generated");
  const full = web.length >= max;
  const limit =
    full ? `This service has ${max} ${max === 1 ? "domain" : "domains"}, the limit.` : custom.length >= maxCustom ? `This service has ${maxCustom} custom ${maxCustom === 1 ? "domain" : "domains"}, the limit.` : tcp.length >= maxTcp ? `This service has ${maxTcp} public TCP/UDP ${maxTcp === 1 ? "port" : "ports"}, the limit.` : null;
  const ro: string | false = disabled ? "Read only" : false;

  const commit = (next: PublicDomain[]) => onChange(next.length ? next : undefined);
  const put = (i: number, d: PublicDomain) => commit(list.map((x, j) => (j === i ? d : x)));
  const remove = async (i: number) => {
    const d = list[i]!;
    const ok = await confirm({
      title: isPort(d) ? `Delete this ${portName(d)}?` : `Delete ${d.host}?`,
      body: `${label(d)} stops answering once this change is deployed.${d.kind === "custom" ? " You can add it again; its DNS record stays with your provider." : ""}`,
      confirmLabel: "Delete",
      danger: true,
    });
    if (ok) commit(list.filter((_, j) => j !== i));
  };
  const generate = () => {
    const taken = new Set(list.map((d) => d.host));
    let host = "";
    for (let n = 0; n < 8 && (!host || taken.has(host)); n++) host = generateDomain(serviceName, base, getSetting("ui.forms.domains.suffix_length"));
    commit([...list, { kind: "generated", host, port: defPort }]);
  };
  // No publicPort: the server picks a free one from its pool and keeps it.
  const addPort = (kind: "tcp" | "udp", port: number) => {
    commit([...list, { kind, host: `${kind}.${base}`, port }]);
    setAdding(null);
  };

  const menu = (i: number): MenuEntry[] => {
    const d = list[i]!;
    const url = urlOf(d);
    return [
      { kind: "item", label: isPort(d) ? "Copy address" : "Copy domain", icon: Copy, disabled: isPort(d) && !d.publicPort ? "The public port is assigned when you save" : false, onSelect: () => void navigator.clipboard.writeText(label(d)) },
      { kind: "item", label: "Open", icon: ExternalLink, disabled: url ? false : `A ${portName(d)} has no web page`, onSelect: () => window.open(url, "_blank", "noreferrer") },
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
                key={isPort(d) ? `${d.kind}:${d.port}:${list.slice(0, i).filter((x) => x.kind === d.kind && x.port === d.port).length}` : `${d.kind}:${d.host}`}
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
                  cname={generated?.host ?? `${slugLabel(serviceName) || "app"}.${base}`}
                  onEdit={() => setEditing(i)}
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

      <AnimatePresence initial={false}>
        {adding && (
          <motion.div
            key={adding}
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: "auto", opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <AddForm
              kind={adding}
              defPort={defPort}
              taken={list.map((d) => d.host)}
              onCancel={() => setAdding(null)}
              onAdd={(host, port) => {
                if (adding === "tcp" || adding === "udp") return addPort(adding, port);
                commit([...list, { kind: "custom", host, port }]);
                setAdding(null);
              }}
            />
          </motion.div>
        )}
      </AnimatePresence>

      <div className="flex flex-wrap gap-1.5">
        <Button size="sm" icon={Zap} disabled={disabled || full || !!generated} title={generated ? "This service already has a generated domain" : undefined} onClick={generate}>
          Generate domain
        </Button>
        <Button size="sm" icon={Link} disabled={disabled || full || custom.length >= maxCustom} aria-expanded={adding === "custom"} onClick={() => setAdding((a) => (a === "custom" ? null : "custom"))}>
          Custom domain
        </Button>
        <Button size="sm" icon={EthernetPort} disabled={disabled || tcp.length >= maxTcp} aria-expanded={adding === "tcp"} onClick={() => setAdding((a) => (a === "tcp" ? null : "tcp"))}>
          TCP proxy
        </Button>
        <Button size="sm" icon={ChevronsLeftRightEllipsis} disabled={disabled || tcp.length >= maxTcp} aria-expanded={adding === "udp"} onClick={() => setAdding((a) => (a === "udp" ? null : "udp"))}>
          UDP port
        </Button>
      </div>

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
              <span>
                {limit} An admin can raise it in Settings (<span className="font-mono text-2xs">ui.forms.domains</span>).
              </span>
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
  onEdit,
  onDone,
  onDelete,
}: {
  d: PublicDomain;
  editing: boolean;
  disabled?: boolean;
  taken: string[];
  cname: string;
  onEdit: () => void;
  onDone: (next?: PublicDomain) => void;
  onDelete: () => void;
}) {
  const [dns, setDns] = useState(false);
  const spring = useSpring("snappy");
  const bouncy = useSpring("bouncy");
  const poll = useSetting("ui.forms.domains.dns_poll");
  const check = useQuery({
    queryKey: qk.domainDns(d.host, cname),
    queryFn: () => api.checkDomainDns(d.host, cname),
    enabled: d.kind === "custom" && !editing,
    refetchInterval: (q) => (q.state.data?.ready ? false : poll),
    retry: false,
  });
  const waiting = d.kind === "custom" && !check.data?.ready;
  const status = !waiting
    ? "Serving"
    : check.error
      ? `Couldn't check DNS: ${errorText(check.error)}`
      : (check.data?.message ?? "Waiting for DNS: create the record below.");
  const apex = d.host.replace(/^\*\./, "").split(".").length === 2;

  if (editing)
    return (
      <div className="p-2">
        <AddForm
          kind={d.kind}
          initial={d}
          defPort={d.port}
          taken={taken}
          onCancel={() => onDone()}
          onAdd={(host, port) => onDone({ ...d, host: d.kind === "custom" ? host : d.host, port })}
        />
      </div>
    );

  return (
    <div className="group/dom px-2.5 py-2">
      <div className="flex items-center gap-2">
        <Tip content={status}>
          <span className={cn("grid size-4 shrink-0 place-items-center transition-[color] duration-200", waiting ? "text-warning" : "text-live")}>
            <AnimatePresence initial={false} mode="popLayout">
              <motion.span
                key={waiting ? "wait" : "ok"}
                className="grid place-items-center"
                initial={{ scale: 0.4, opacity: 0 }}
                animate={{ scale: 1, opacity: 1 }}
                exit={{ scale: 0.4, opacity: 0 }}
                transition={bouncy}
              >
                {waiting ? <Clock3 size={14} aria-label={status} /> : <CircleCheck size={14} aria-label="Serving" />}
              </motion.span>
            </AnimatePresence>
          </span>
        </Tip>
        <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={label(d)}>
          {label(d)}
        </span>
        <span className="flex shrink-0 items-center opacity-60 transition-opacity duration-150 group-focus-within/dom:opacity-100 group-hover/dom:opacity-100">
          <CopyButton text={label(d)} what={isPort(d) ? "address" : "domain"} />
          <IconButton label="Edit" icon={Pencil} size="icon-sm" disabled={disabled} onClick={onEdit} />
          <IconButton label="Delete" icon={Trash2} size="icon-sm" disabled={disabled} onClick={onDelete} className="hover:not-disabled:text-danger" />
        </span>
      </div>
      <div className="flex h-5 items-center gap-1 pl-6 text-2xs text-fg-subtle">
        <ArrowRight size={11} aria-hidden />
        <button type="button" disabled={disabled} onClick={onEdit} className="rounded-xs hover:text-fg k-ring">
          Port <span className="font-mono text-fg-muted">{d.port}</span>
        </button>
        {isPort(d) && <span>· {d.kind.toUpperCase()}</span>}
        {isPort(d) && !d.publicPort && <span title="The server picks a free public port from its pool and keeps it">· public port assigned on save</span>}
        {waiting && (
          <>
            <span>·</span>
            <button type="button" aria-expanded={dns} onClick={() => setDns((x) => !x)} className="rounded-xs text-accent hover:underline k-ring">
              DNS records
            </button>
          </>
        )}
      </div>
      <AnimatePresence initial={false}>
        {waiting && dns && (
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

function AddForm({
  kind,
  initial,
  defPort,
  taken,
  onAdd,
  onCancel,
}: {
  kind: PublicDomain["kind"];
  initial?: PublicDomain;
  defPort: number;
  taken: string[];
  onAdd: (host: string, port: number) => void;
  onCancel: () => void;
}) {
  const [host, setHost] = useState(initial?.host ?? "");
  const [port, setPort] = useState(String(initial?.port ?? defPort));
  const [tried, setTried] = useState(false);
  const needsHost = kind === "custom";
  const hErr = needsHost ? hostError(host.trim().toLowerCase(), taken) : null;
  const p = Number(port);
  const pErr = portOk(p) ? null : "Port 1–65535";
  const submit = () => {
    setTried(true);
    if (!hErr && !pErr) onAdd(host.trim().toLowerCase(), p);
  };
  const keys = (e: React.KeyboardEvent) => {
    if (e.key === "Enter") {
      e.preventDefault();
      submit();
    } else if (e.key === "Escape") {
      e.stopPropagation();
      onCancel();
    }
  };
  const err = tried ? (hErr ?? pErr) : null;
  const note = err ?? (kind === "custom" ? "You'll get the DNS record to create next." : null);
  return (
    <div className="flex flex-col gap-1">
      <div className="flex items-center gap-2">
        {needsHost ? (
          <Input autoFocus mono value={host} placeholder="api.example.com" aria-label="Domain" aria-invalid={!!(tried && hErr) || undefined} spellCheck={false} autoComplete="off" onChange={(e) => setHost(e.target.value)} onKeyDown={keys} className="min-w-0 flex-1" />
        ) : (
          <span className="min-w-0 flex-1 truncate text-xs text-fg-muted" title={kind === "tcp" || kind === "udp" ? `Kild picks a free public ${kind.toUpperCase()} port when you save, and keeps it.` : undefined}>
            {kind === "tcp" || kind === "udp" ? (initial?.publicPort ? label(initial) : `Public ${kind.toUpperCase()} port, picked on save`) : (initial?.host ?? "")}
          </span>
        )}
        <ArrowRight size={12} className="shrink-0 text-fg-subtle" aria-hidden />
        <div className="relative w-[5.5rem] shrink-0">
          <span className="pointer-events-none absolute top-1/2 left-2.5 -translate-y-1/2 text-2xs text-fg-subtle">Port</span>
          <Input
            autoFocus={!needsHost}
            mono
            inputMode="numeric"
            aria-label="Target port"
            aria-invalid={!!(tried && pErr) || undefined}
            value={port}
            onChange={(e) => setPort(e.target.value.replace(/\D/g, "").slice(0, 5))}
            onKeyDown={keys}
            className="pl-10 tabular"
          />
        </div>
        <Button size="xs" variant="ghost" onClick={onCancel} title="Esc">
          Cancel
        </Button>
        <Button size="xs" variant="primary" onClick={submit} title="Enter">
          {initial ? "Save" : "Add"}
        </Button>
      </div>
      {note && (
        <span className={cn("text-2xs", err ? "text-danger" : "text-fg-subtle")} role={err ? "alert" : undefined}>
          {note}
        </span>
      )}
    </div>
  );
}
