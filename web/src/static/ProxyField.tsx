// The static kind's "Proxy rules" field (x-ui.widget "staticProxy"): rows of
// a path and the service or function of the environment that answers it. The
// router sends those paths straight to the service, so a site's forms and API
// calls work on its own address (Netlify's and Cloudflare's proxy rewrites).
// Rows spring in and out; each says what is wrong with it, in place.
import { ArrowRight, Plus, X } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useEnvironmentView } from "@/api/queries";
import { NodeIcon } from "@/canvas/NodeIcon";
import { whole } from "@/data/ha/parts";
import { cn } from "@/lib/cn";
import { useReduce, useSpring } from "@/lib/motion";
import { copy } from "@/panel/ops";
import { openContextMenu } from "@/ui/context-menu";
import { IconButton } from "@/ui/button";
import { Input } from "@/ui/input";
import { Select } from "@/ui/select";
import type { ProxyRule } from "./api";
import { proxyErrors } from "./logic";

const rulesOf = (v: unknown): ProxyRule[] =>
  Array.isArray(v) ? v.filter((x): x is ProxyRule => !!x && typeof x === "object").map((x) => ({ path: String(x.path ?? ""), service: String(x.service ?? "") })) : [];

let seq = 0;

export function StaticProxyField({ value, onChange, envId, resourceId, disabled }: { value: unknown; onChange(v: ProxyRule[] | undefined): void; envId?: string; resourceId?: string; disabled?: boolean }) {
  const rows = rulesOf(value);
  const spring = useSpring("bouncy");
  const reduce = useReduce();
  const view = useEnvironmentView(envId ?? "").data;
  const services = whole(view?.resources ?? []).filter((r) => (r.kind === "service" || r.kind === "function") && r.id !== resourceId).sort((a, b) => a.name.localeCompare(b.name));
  const known = view ? new Set(services.map((r) => r.id)) : undefined;
  const errors = proxyErrors(rows, known);
  // Stable keys per row, so removing one animates that row (adjusted while rendering when the list changes outside: discard, reset).
  const [keys, setKeys] = useState<number[]>(() => rows.map(() => ++seq));
  if (keys.length !== rows.length) setKeys(rows.length > keys.length ? [...keys, ...rows.slice(keys.length).map(() => ++seq)] : keys.slice(0, rows.length));

  const commit = (next: ProxyRule[], nextKeys: number[]) => {
    setKeys(nextKeys);
    onChange(next.length ? next : undefined);
  };
  const edit = (i: number, patch: Partial<ProxyRule>) => commit(rows.map((r, j) => (j === i ? { ...r, ...patch } : r)), keys);
  const remove = (i: number) => commit(rows.filter((_, j) => j !== i), keys.filter((_, j) => j !== i));
  const add = () => {
    commit([...rows, { path: rows.length ? "" : "/api/*", service: services.length === 1 ? services[0]!.id : "" }], [...keys, ++seq]);
    // The new row's path field, once it is in the DOM.
    requestAnimationFrame(() => document.querySelector<HTMLInputElement>(`[data-proxy-row="${rows.length}"]`)?.focus());
  };
  const items = services.map((r) => ({ value: r.id, label: r.name, icon: <NodeIcon icon={r.icon} name={r.name} size={14} />, hint: r.kind === "function" ? "function" : undefined }));

  return (
    <div className={cn("flex flex-col gap-1.5", disabled && "opacity-60")}>
      <AnimatePresence initial={false}>
        {rows.map((r, i) => {
          const e = errors[i];
          return (
            <motion.div
              key={keys[i] ?? i}
              initial={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.98 }}
              animate={{ height: "auto", opacity: 1, scale: 1 }}
              exit={{ height: 0, opacity: 0, scale: reduce ? 1 : 0.98, transition: { duration: 0.15 } }}
              transition={spring}
              className="overflow-hidden"
              onContextMenu={(ev) =>
                openContextMenu(ev, [
                  { kind: "item", label: "Copy path", onSelect: () => void copy(r.path, "path") },
                  { kind: "item", label: "Duplicate below", disabled: disabled ? "Read only" : false, onSelect: () => commit([...rows.slice(0, i + 1), { ...r }, ...rows.slice(i + 1)], [...keys.slice(0, i + 1), ++seq, ...keys.slice(i + 1)]) },
                  { kind: "separator" },
                  { kind: "item", label: "Remove", danger: true, disabled: disabled ? "Read only" : false, onSelect: () => remove(i) },
                ])
              }
            >
              <div className="grid grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)_auto] items-center gap-1.5 py-px">
                <Input
                  data-proxy-row={i}
                  mono
                  aria-label={`Path ${i + 1}`}
                  aria-invalid={!!e?.path || undefined}
                  disabled={disabled}
                  spellCheck={false}
                  autoComplete="off"
                  placeholder="/api/*"
                  value={r.path}
                  onChange={(ev) => edit(i, { path: ev.target.value })}
                />
                <ArrowRight size={13} className="text-fg-faint" aria-hidden />
                <Select aria-label={`Service for ${r.path || `row ${i + 1}`}`} disabled={disabled} className="w-full" placeholder={services.length ? "Service…" : "No services yet"} value={r.service} onChange={(id) => edit(i, { service: id })} items={items} />
                <IconButton label="Remove" icon={X} size="icon-sm" disabled={disabled} onClick={() => remove(i)} />
              </div>
              {(e?.path || e?.service) && <p className="px-0.5 pt-0.5 text-2xs text-danger">{[e.path, e.service].filter(Boolean).join(" · ")}</p>}
            </motion.div>
          );
        })}
      </AnimatePresence>
      <div>
        <button
          type="button"
          disabled={disabled}
          onClick={add}
          className="-mx-1 inline-flex h-6 items-center gap-1 rounded-xs px-1 text-xs text-fg-muted transition-[color,scale] duration-150 ease-out hover:text-fg active:scale-[0.97] k-ring disabled:cursor-not-allowed"
        >
          <Plus size={12} aria-hidden />
          Add proxy rule
        </button>
        {!rows.length && <span className="ml-1 text-2xs text-fg-subtle">e.g. /api/* to your API service</span>}
      </div>
    </div>
  );
}
