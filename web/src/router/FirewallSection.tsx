// Firewall presets on a service's Router tab (D197, D200): block countries,
// allow only some addresses, block known bad bots, limit the request size.
// Each adds ordinary router rules to the draft (one mechanism, staged and
// tried like any rule), after Vercel's firewall templates and Cloudflare's
// custom rules builder. Country presets need a GeoIP database: without one
// the card says where to get it. The managed rules live in the WAF tab, one
// row away. Every card has a context menu with its actions; each is also a
// button.
import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { Bot, Braces, ChevronDown, ChevronRight, Earth, Globe2, Network, Plus, Scale, Shield } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState, type ReactNode } from "react";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { getPanel } from "@/panel/panel-store";
import { Button } from "@/ui/button";
import { useContextMenu } from "@/ui/context-menu";
import { Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import type { Rule } from "./api";
import { allowOnly, blockCountries, validCountry } from "./gate";
import { gateApi } from "./gateApi";

const split = (s: string) =>
  s
    .split(/[\s,]+/)
    .map((x) => x.trim())
    .filter(Boolean);

export function FirewallSection({
  projectId,
  rules,
  onAdd,
  bodyLimit,
  onBodyLimit,
  waf,
}: {
  projectId?: string;
  rules: Rule[];
  onAdd(rs: Omit<Rule, "id">[]): void;
  /** The service's own limit (config.maxBodyBytes); undefined: the setting. */
  bodyLimit?: number | null;
  onBodyLimit?(bytes: number | null): void;
  /** The service has a WAF tab (managed rules, D217): a row opens it. */
  waf?: boolean;
}) {
  const [open, setOpen] = useState(false);
  const spring = useSpring("snappy");
  const reduce = useReduce();
  const presets = useQuery({ queryKey: ["router.firewall-presets", projectId], queryFn: () => gateApi.presets(projectId), staleTime: 60_000, enabled: open });
  const p = presets.data;
  const [countries, setCountries] = useState("");
  const [ranges, setRanges] = useState("");
  const [size, setSize] = useState("");
  const codes = split(countries).map((c) => c.toUpperCase());
  const badCodes = codes.filter((c) => !validCountry(c));
  const have = new Set(rules.map((r) => JSON.stringify(r.when ?? null)));

  return (
    <section aria-labelledby="firewall-h" className="flex flex-col gap-2">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((o) => !o)}
        className="flex cursor-pointer items-center gap-2 self-start rounded-sm text-sm font-semibold k-ring"
      >
        <span id="firewall-h">Firewall</span>
        <span className="text-xs font-normal text-fg-subtle">countries, addresses, bots, request size</span>
        <ChevronDown size={14} className={cn("text-fg-muted transition-transform duration-200", open && "rotate-180")} aria-hidden />
      </button>
      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="fw"
            initial={{ height: 0, opacity: 0, y: reduce ? 0 : -4 }}
            animate={{ height: "auto", opacity: 1, y: 0 }}
            exit={{ height: 0, opacity: 0 }}
            transition={spring}
            className="overflow-hidden"
          >
            <div className="grid gap-2 sm:grid-cols-2">
              <Preset
                icon={Earth}
                title="Block countries"
                text="Visitors from these countries get 403."
                rule={codes.length && !badCodes.length ? blockCountries(codes) : undefined}
                onAdd={onAdd}
                disabled={!p ? "Loading" : !p.geoip ? "Needs a GeoIP database" : !codes.length ? "Type country codes first" : badCodes.length ? `${badCodes.join(", ")}: not a country code` : false}
              >
                <Input value={countries} onChange={(e) => setCountries(e.target.value)} placeholder="RU, KP, IR" mono aria-label="Country codes" className="uppercase" />
                {p && !p.geoip && (
                  <p className="text-2xs text-paused">
                    No GeoIP database yet.{" "}
                    <Link to="/settings" hash="geoip.database.path" className="underline underline-offset-2">
                      Download DB-IP Lite in Settings › GeoIP
                    </Link>
                  </p>
                )}
                {badCodes.length > 0 && <p className="text-2xs text-crashed">Use two-letter ISO codes, like DE or US.</p>}
              </Preset>
              <Preset
                icon={Network}
                title="Allow only these addresses"
                text="Everyone outside these addresses and ranges gets 403."
                rule={split(ranges).length ? allowOnly(split(ranges)) : undefined}
                onAdd={onAdd}
                disabled={!split(ranges).length && "Type addresses or ranges first"}
              >
                <Input value={ranges} onChange={(e) => setRanges(e.target.value)} placeholder="203.0.113.0/24, 2001:db8::/32" mono aria-label="Addresses" />
              </Preset>
              <Preset icon={Bot} title="Block known bad bots" text={`Bot lists bundled with Kild${p ? ` (${p.botsVersion})` : ""}, matched on the User-Agent.`}>
                <div className="flex flex-col gap-1">
                  {(p?.bots ?? []).map((b) => (
                    <BotRow key={b.id} name={b.name} description={b.description} added={have.has(JSON.stringify(b.rule.when ?? null))} suggested={b.block} onAdd={() => onAdd([b.rule])} rule={b.rule} />
                  ))}
                  {!p && <div className="h-16" aria-hidden />}
                </div>
              </Preset>
              <Preset icon={Scale} title="Limit request size" text={`Bodies over the limit get 413 at the router (n/caddy, n/nginx).${p ? ` Default here: ${p.bodyMax ? `${p.bodyMax} bytes` : "no limit of Kild's own"}.` : ""}`}>
                <div className="flex items-center gap-1.5">
                  <Input value={size} onChange={(e) => setSize(e.target.value)} placeholder={bodyLimit != null ? String(bodyLimit) : "10485760"} inputMode="numeric" className="w-32 tabular-nums" aria-label="Bytes" />
                  <span className="text-xs text-fg-muted">bytes</span>
                  <Button size="xs" disabled={!onBodyLimit || !/^\d+$/.test(size)} onClick={() => onBodyLimit?.(Number(size))}>
                    Set
                  </Button>
                  {bodyLimit != null && (
                    <Button size="xs" variant="ghost" onClick={() => onBodyLimit?.(null)}>
                      Use default
                    </Button>
                  )}
                </div>
              </Preset>
              {waf && (
                <button
                  type="button"
                  onClick={() => getPanel()?.setTab("waf")}
                  className="group flex items-center gap-2 rounded-[12px] bg-surface-2 px-3 py-2.5 text-left shadow-[0_0_0_1px_var(--color-line)] transition-[background-color,scale] duration-[calc(160ms*var(--k-dur,1))] ease-out hover:bg-surface-3 active:scale-[0.99] k-ring sm:col-span-2"
                >
                  <Shield size={15} className="shrink-0 text-fg-muted" aria-hidden />
                  <span className="min-w-0 flex-1">
                    <span className="block text-[13px] font-medium">Managed rules</span>
                    <span className="block text-2xs text-fg-subtle">SQL injection, cross-site scripting and other known attacks: Settings › WAF.</span>
                  </span>
                  <ChevronRight size={14} className="shrink-0 text-fg-subtle transition-transform duration-[calc(160ms*var(--k-dur,1))] ease-out group-hover:translate-x-0.5" aria-hidden />
                </button>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

function Preset({
  icon: Icon,
  title,
  text,
  rule,
  onAdd,
  disabled,
  children,
}: {
  icon: typeof Globe2;
  title: string;
  text: string;
  rule?: Omit<Rule, "id">;
  onAdd?(rs: Omit<Rule, "id">[]): void;
  disabled?: string | false;
  children?: ReactNode;
}) {
  const entries = (): MenuEntry[] =>
    rule || onAdd
      ? [
          { kind: "item", label: "Add rule", icon: Plus, disabled: disabled || (!rule && "Nothing to add yet"), onSelect: () => rule && onAdd?.([rule]) },
          { kind: "item", label: "Copy rule as JSON", icon: Braces, disabled: !rule && "Nothing to copy yet", onSelect: () => rule && void copy(JSON.stringify(rule, null, 2), "rule") },
        ]
      : [{ kind: "label", label: title }];
  const menu = useContextMenu(entries);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- the menu's actions are buttons on the card too
    <div onContextMenu={menu} className="flex flex-col gap-2 rounded-[12px] bg-surface-2 px-3 py-2.5 shadow-[0_0_0_1px_var(--color-line)]">
      <div className="flex items-start gap-2">
        <Icon size={15} className="mt-0.5 shrink-0 text-fg-muted" aria-hidden />
        <div className="min-w-0 flex-1">
          <h4 className="text-[13px] font-medium">{title}</h4>
          <p className="text-2xs text-fg-subtle">{text}</p>
        </div>
        {onAdd && (
          <Button size="xs" icon={Plus} disabled={!!disabled || !rule} title={disabled || undefined} onClick={() => rule && onAdd([rule])}>
            Add rule
          </Button>
        )}
      </div>
      {children}
    </div>
  );
}

function BotRow({ name, description, added, suggested, onAdd, rule }: { name: string; description: string; added: boolean; suggested: boolean; onAdd(): void; rule: Rule }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: `Block ${name}`, icon: Plus, disabled: added && "Already in the rules", onSelect: onAdd },
    { kind: "item", label: "Copy rule as JSON", icon: Braces, onSelect: () => void copy(JSON.stringify(rule, null, 2), "rule") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-static-element-interactions -- Block is also a button
    <div onContextMenu={menu} className="flex items-center gap-2 text-xs">
      <span className="min-w-0 flex-1 truncate" title={description}>
        {name}
        {suggested && <span className="text-fg-subtle"> · suggested</span>}
      </span>
      <Button size="xs" variant={added ? "ghost" : "secondary"} disabled={added} onClick={onAdd} className="min-w-16">
        {added ? "Added" : "Block"}
      </Button>
    </div>
  );
}
