// Tunnel domains (D88): a host published through a Cloudflare Tunnel (n/cf)
// or this host's own Tailscale (n/ts, D109) instead of an open port on this host. The form
// and row the service's Networking › Domains list uses for kind "tunnel",
// and the exposures panel on the project's Certificates and pages screen.
// Status comes from GET /v1/ingress/exposures (each exposure's routes).
import { useQuery } from "@tanstack/react-query";
import { CircleCheck, CircleDashed, Clock3, Copy, Ellipsis, ExternalLink, Pencil, Trash2, TriangleAlert, Waypoints } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import type { PublicDomain } from "@/api/types";
import { egressApi, type Exposure } from "@/egress/api";
import { Meta, metaPart, RowState, toneClass, whenWide } from "@/forms/widgets/DomainMeta";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { CopyButton } from "@/panel/CopyButton";
import { copy, errorText } from "@/panel/ops";
import { dnsFreeHostError, suggestUnder, underWildcard, wildcardBase } from "@/publishing/logic";
import { Hold } from "@/ui/skeleton";
import { Button, IconButton } from "@/ui/button";
import { openContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import { Select } from "@/ui/select";
import { Tip, Truncated } from "@/ui/tooltip";

export const exposuresKey = ["ingress.exposures"] as const;
export const useExposures = () => useQuery({ queryKey: exposuresKey, queryFn: () => egressApi.exposures(), staleTime: 15_000 });

const kindName = (c: string) => (c === "n/cf" ? "Cloudflare Tunnel" : c === "n/ts" ? "Tailscale" : c);
const hostRe = /^(?=.{1,253}$)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$/;

/** Why host can't go through x, or null. The component checks the rest (zone depth, apex). */
export function tunnelHostError(host: string, x: Exposure | undefined, taken: string[]): string | null {
  if (!host) return "Enter the public name, e.g. app.example.com";
  if (!hostRe.test(host)) return "Use a DNS name like app.example.com (letters, digits and hyphens; no wildcard)";
  if (taken.includes(host)) return `${host} is already on this service`;
  if (!x) return "Pick the tunnel that publishes it";
  if (x.dnsFree) return dnsFreeHostError(host, x);
  const suf = x.hostSuffixes ?? [];
  if (suf.length && !suf.some((s) => host.endsWith(`.${s}`))) return `${x.name} publishes names under ${suf.join(", ")}; pick one of those or another tunnel`;
  return null;
}

export function TunnelDomainForm({ initial, taken, onAdd, onCancel }: { initial?: PublicDomain; taken: string[]; onAdd(d: PublicDomain): void; onCancel(): void }) {
  const ex = useExposures();
  const list = (ex.data ?? []).filter((x) => x.enabled);
  const [host, setHost] = useState(initial?.host ?? "");
  const [picked, setPicked] = useState<string | null>(initial?.exposure ?? null);
  const [tried, setTried] = useState(false);
  const id = picked ?? list.find((x) => x.isDefault)?.id ?? list[0]?.id ?? "";
  const x = list.find((e) => e.id === id);
  const h = host.trim().toLowerCase();
  const err = tunnelHostError(h, x, taken);
  // DNS-free (D137): only names one label under the wildcard work; offer the closest one.
  const dnsBase = x?.dnsFree ? wildcardBase(x.wildcard) : "";
  const suggestion = dnsBase && h && !underWildcard(h, dnsBase) ? suggestUnder(h, dnsBase) : null;
  const submit = () => {
    setTried(true);
    if (!err) onAdd({ ...initial, kind: "tunnel", host: h, exposure: id });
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
  if (ex.isSuccess && !list.length)
    return (
      <p className="flex items-start gap-2 rounded-sm bg-accent/[0.08] px-2.5 py-2 text-xs text-accent">
        <Waypoints size={14} className="mt-px shrink-0" />
        No tunnel yet. Add an n/cf instance (Cloudflare Tunnel: an API token and your zone) or an n/ts instance (Tailscale: this host's own, installed with the installer's --with tailscale and logged in) under Settings › Components, then come back.
      </p>
    );
  const note =
    tried && err
      ? err
      : ex.error
        ? `Couldn't list the tunnels: ${errorText(ex.error)}`
        : x
          ? dnsBase
            ? `Names one label under *.${dnsBase}: the record you made covers them, so no DNS change is needed.`
            : `No port opens on this host: ${kindName(x.component)} carries the traffic.`
          : null;
  return (
    <div className="flex flex-col gap-1">
      <div className="flex items-center gap-2">
        <Input autoFocus mono value={host} placeholder={dnsBase ? `app.${dnsBase}` : x?.hostSuffixes?.[0] ? `app.${x.hostSuffixes[0]}` : "app.example.com"} aria-label="Public name" aria-invalid={!!(tried && err) || undefined} spellCheck={false} autoComplete="off" onChange={(e) => setHost(e.target.value)} onKeyDown={keys} className="min-w-0 flex-1" />
        <Select
          aria-label="Tunnel"
          className="w-44 shrink-0"
          value={id || null}
          onChange={setPicked}
          placeholder={ex.isPending ? "Loading…" : "Tunnel"}
          items={list.map((e) => ({ value: e.id, label: e.name, description: `${kindName(e.component)}${e.hostSuffixes?.length ? ` · ${e.hostSuffixes.join(", ")}` : ""}`, badge: e.isDefault ? "Default" : undefined }))}
        />
        <Button size="xs" variant="ghost" onClick={onCancel} title="Esc">
          Cancel
        </Button>
        <Button size="xs" variant="primary" onClick={submit} title="Enter">
          {initial ? "Save" : "Add"}
        </Button>
      </div>
      {note && (
        <span className={cn("text-2xs", tried && err ? "text-danger" : "text-fg-subtle")} role={tried && err ? "alert" : undefined}>
          {note}
          {suggestion && tried && err && suggestion !== h && !taken.includes(suggestion) && (
            <button type="button" className="ml-1.5 rounded-xs font-mono text-accent underline-offset-2 transition-transform duration-150 hover:underline active:scale-[0.97] k-ring" onClick={() => setHost(suggestion)}>
              Use {suggestion}
            </button>
          )}
        </span>
      )}
    </div>
  );
}

/** Where host stands on its exposure: ready, pending or a problem, in a word and in full. */
function statusOf(d: PublicDomain, list: Exposure[] | undefined) {
  const x = list?.find((e) => e.id === d.exposure);
  if (!list) return { tone: "wait" as const, word: "Checking", text: "Checking the tunnel…", x };
  if (!x) return { tone: "problem" as const, word: "Tunnel gone", text: `The tunnel ${d.exposure ?? ""} is gone. Edit this domain and pick another one.`, x };
  if (x.unreachable) return { tone: "problem" as const, word: "Tunnel unreachable", text: x.unreachable, x };
  const r = x.routes?.find((rt) => rt.publicUrls?.some((u) => new URL(u).hostname === d.host));
  if (!r) return { tone: "idle" as const, word: "Not deployed", text: `Published through ${x.name} once this change is deployed.`, x };
  if (r.state === "ready") return { tone: "ok" as const, word: "Serving", text: `Serving through ${x.name}`, x };
  return { ...(r.state === "error" ? { tone: "problem" as const, word: "Not served" } : { tone: "wait" as const, word: "Setting up" }), text: r.message || `${x.name} is setting it up…`, x };
}

export function TunnelDomainRow({
  d,
  editing,
  disabled,
  taken,
  onEdit,
  onDone,
  onDelete,
  onMore,
}: {
  d: PublicDomain;
  editing: boolean;
  disabled?: boolean;
  taken: string[];
  onEdit(): void;
  onDone(next?: PublicDomain): void;
  onDelete(): void;
  /** Opens the row's menu at the button. */
  onMore(e: React.MouseEvent): void;
}) {
  const ex = useExposures();
  const bouncy = useSpring("bouncy");
  const s = statusOf(d, ex.data);
  if (editing)
    return (
      <div className="p-2">
        <TunnelDomainForm initial={d} taken={taken} onAdd={(n) => onDone(n)} onCancel={() => onDone()} />
      </div>
    );
  return (
    <div className="group/dom @container px-2.5 py-2">
      <div className="flex items-center gap-2">
        <Tip content={s.text}>
          <span className={cn("grid size-4 shrink-0 place-items-center transition-[color] duration-200", toneClass[s.tone])}>
            <AnimatePresence initial={false} mode="popLayout">
              <motion.span key={s.tone} className="grid place-items-center" initial={{ scale: 0.4, opacity: 0 }} animate={{ scale: 1, opacity: 1 }} exit={{ scale: 0.4, opacity: 0 }} transition={bouncy}>
                {s.tone === "problem" ? <TriangleAlert size={14} aria-label={s.text} /> : s.tone === "wait" ? <Clock3 size={14} aria-label={s.text} /> : s.tone === "idle" ? <CircleDashed size={14} aria-label={s.text} /> : <CircleCheck size={14} aria-label={s.text} />}
              </motion.span>
            </AnimatePresence>
          </span>
        </Tip>
        <span className="min-w-0 flex-1 truncate font-mono text-xs text-fg" title={d.host}>
          {d.host}
        </span>
        <span className="flex shrink-0 items-center opacity-60 transition-opacity duration-150 group-focus-within/dom:opacity-100 group-hover/dom:opacity-100">
          <CopyButton text={d.host} what="domain" className="size-7" />
          <IconButton label="Edit" icon={Pencil} size="icon-sm" disabled={disabled} onClick={onEdit} className={whenWide} />
          <IconButton label="Delete" icon={Trash2} size="icon-sm" disabled={disabled} onClick={onDelete} className={cn(whenWide, "hover:not-disabled:text-danger")} />
          <IconButton label="More" icon={Ellipsis} size="icon-sm" onClick={onMore} aria-haspopup="menu" />
        </span>
      </div>
      <Meta reason={s.tone === "problem" ? s.text : undefined}>
        <span className={metaPart}>
          <Waypoints size={11} aria-hidden className="mr-1 shrink-0" />
          <Tip content={`No port opens on this host: ${s.x ? kindName(s.x.component) : "the tunnel"} carries the traffic.`}>
            <span className="truncate">{s.x ? s.x.name : "Tunnel"}</span>
          </Tip>
        </span>
        <RowState word={s.word} tone={s.tone} tip={s.text} />
      </Meta>
    </div>
  );
}

/** Every exposure (n/cf, n/ts) and what it publishes now. */
export function ExposuresPanel() {
  const ex = useExposures();
  const spring = useSpring("gentle");
  const reduce = useReduce();
  if (ex.isPending) return <Hold />;
  if (!ex.data?.length && !ex.error) return null;
  return (
    <section aria-label="Tunnels" className="flex flex-col gap-2">
      <div>
        <h2 className="text-[13px] font-semibold">Tunnels</h2>
        <p className="text-xs text-fg-muted">Names published through Cloudflare Tunnel or Tailscale, with no port open on this host. Add one to a service under Networking › Through a tunnel.</p>
      </div>
      {ex.error ? (
        <p className="text-xs text-danger">{errorText(ex.error)}</p>
      ) : (
        <AnimatePresence initial={false}>
          {ex.data!.map((x) => (
            <motion.div key={x.id} layout={!reduce} initial={reduce ? false : { opacity: 0, y: 6 }} animate={{ opacity: 1, y: 0 }} transition={spring}>
              <ExposureCard x={x} />
            </motion.div>
          ))}
        </AnimatePresence>
      )}
    </section>
  );
}

function ExposureCard({ x }: { x: Exposure }) {
  const routes = x.routes ?? [];
  return (
    <div className="flex flex-col gap-1.5 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-center gap-2">
        <Waypoints size={15} className="text-fg-muted" />
        <span className="truncate text-[13px] font-medium">{x.name}</span>
        <span className="shrink-0 font-mono text-2xs text-fg-subtle">{x.component}</span>
        {x.isDefault && <span className="shrink-0 rounded-full bg-accent/14 px-1.5 text-2xs leading-4 text-accent">Default</span>}
        <span className="flex-1" />
        <span className="truncate text-2xs text-fg-muted">{x.hostSuffixes?.join(", ")}</span>
      </div>
      {x.unreachable ? (
        <p className="text-2xs text-warning">{x.unreachable}</p>
      ) : !routes.length ? (
        <p className="text-2xs text-fg-muted">Publishes nothing yet.</p>
      ) : (
        routes.map((r) => (
          <div
            key={r.routeId}
            className="flex items-center gap-2 pl-6 text-xs"
            onContextMenu={(e) =>
              openContextMenu(e, [
                { kind: "item", label: "Open", icon: ExternalLink, disabled: r.publicUrls?.[0] ? false : "Not published yet", onSelect: () => window.open(r.publicUrls![0], "_blank", "noreferrer") },
                { kind: "item", label: "Copy address", icon: Copy, disabled: r.publicUrls?.[0] ? false : "Not published yet", onSelect: () => void copy(r.publicUrls![0]!, "Address") },
              ])
            }
          >
            <span className={cn("size-1.5 shrink-0 rounded-full", r.state === "ready" ? "bg-live" : r.state === "error" ? "bg-danger" : "bg-warning")} />
            <span className="truncate font-mono">{r.publicUrls?.join(", ") || r.routeId}</span>
            {r.kild && <span className="shrink-0 rounded-full bg-tint/[0.06] px-1.5 text-2xs leading-4 text-fg-muted">Kild</span>}
            {r.message && <Truncated className="text-2xs text-fg-muted">{r.message}</Truncated>}
          </div>
        ))
      )}
    </div>
  );
}
