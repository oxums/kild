// Settings that hold a component instance id (def.widget "instance:<kind>", e.g.
// sandbox.backend, deploy.instance.c, telemetry.instance): an editable combobox
// (WAI-ARIA APG "list autocomplete", like the AI model field) over the instances
// of that kind. Typing filters by name, id or component; Enter or a click picks;
// Escape restores. A value no instance has (a typo, a component id such as
// "c/container" instead of an instance id, a deleted instance) is flagged in
// place, with what to pick instead, before anything tries to use it.
import { Autocomplete as Base } from "@base-ui/react/autocomplete";
import { useQuery } from "@tanstack/react-query";
import { AlertTriangle } from "lucide-react";
import { useRef, useState } from "react";
import type { ComponentInstance } from "@/api/types";
import { cn } from "@/lib/cn";
import { componentStateLabel, componentTone } from "@/screens/component-state";
import { useSetting } from "@/settings/store";
import { Input } from "@/ui/input";
import { Tip } from "@/ui/tooltip";
import { componentsQuery } from "./components-card";
import type { Change } from "./screen-controls";
import type { SettingDef } from "./types";

/** The instances a widget "instance:<kind>" offers: kind prefix of the component id (c/…, o/…, f/…). */
export function instancesOf(list: readonly ComponentInstance[], widget: string): ComponentInstance[] {
  const kind = widget.slice("instance:".length);
  return list.filter((i) => i.kind === kind || i.component.startsWith(kind + "/"));
}

/** Instances whose name, id or component contain every word typed. */
export function matchInstance(i: ComponentInstance, q: string): boolean {
  const hay = `${i.name} ${i.id} ${i.component}`.toLowerCase();
  return q.toLowerCase().split(/\s+/).filter(Boolean).every((w) => hay.includes(w));
}

const dot: Record<string, string> = { running: "bg-running", building: "bg-building", crashed: "bg-crashed", queued: "bg-queued", old: "bg-fg-subtle", restarting: "bg-restarting" };

export function InstanceControl({ def, value, onChange, id, fallback }: { def: SettingDef; value: unknown; onChange: Change; id: string; fallback: React.ReactNode }) {
  const q = useQuery(componentsQuery);
  const density = useSetting("ui.menu.density");
  const v = typeof value === "string" ? value : "";
  const [text, setText] = useState<string | null>(null);
  // Enter on a highlighted suggestion is the list's; Enter on free text commits it.
  const highlighted = useRef<string | undefined>(undefined);
  // Not an admin (the list is admin-only) or it failed: a plain text field still works.
  if (q.isError) return fallback;
  const all = instancesOf(q.data ?? [], def.widget ?? "");
  const byId = new Map(all.map((i) => [i.id, i]));
  const shown = text ?? v;
  const filtered = text === null || !text.trim() ? all : all.filter((i) => matchInstance(i, text));
  const commit = (t: string) => {
    setText(null);
    if (t.trim() !== v) onChange(t.trim());
  };
  const missing = !!v && !!q.data && !byId.has(v);
  const likely = missing ? all.find((i) => i.component === v) : undefined;
  return (
    <div className="flex items-center gap-1.5">
      <Base.Root
        items={all.map((i) => i.id)}
        filteredItems={filtered.map((i) => i.id)}
        value={shown}
        openOnInputClick
        onItemHighlighted={(x) => {
          highlighted.current = x;
        }}
        onValueChange={(x, d) => (d.reason === "item-press" ? commit(x) : setText(x))}
      >
        <Base.Input
          render={
            <Input
              id={id}
              mono
              autoComplete="off"
              spellCheck={false}
              aria-label={def.title}
              aria-invalid={missing || undefined}
              placeholder="Default"
              className="h-8 w-64 text-xs"
              onBlur={(e) => text !== null && commit(e.currentTarget.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter" && !highlighted.current) commit(e.currentTarget.value);
                if (e.key === "Escape" && text !== null) setText(null);
              }}
            />
          }
        />
        <Base.Portal>
          <Base.Positioner sideOffset={4} collisionPadding={8} className="z-[60] outline-none">
            <Base.Popup
              className={cn(
                "k-no-ring flex max-h-[min(var(--available-height),22rem)] w-[max(var(--anchor-width),20rem)] origin-(--transform-origin) flex-col overflow-hidden rounded-md border border-line bg-overlay p-1 text-fg shadow-pop backdrop-blur-xl outline-none",
                "transition-[opacity,scale] duration-[calc(180ms*var(--k-dur,1))] ease-[cubic-bezier(0.34,1.3,0.64,1)]",
                "data-starting-style:scale-95 data-starting-style:opacity-0 data-ending-style:opacity-0 data-ending-style:duration-[calc(100ms*var(--k-dur,1))]",
                all.length && "not-has-[[role=option]]:hidden",
              )}
            >
              <Base.List className="min-h-0 overflow-y-auto overscroll-contain">
                {(iid: string) => {
                  const i = byId.get(iid);
                  return (
                    <Base.Item
                      key={iid}
                      value={iid}
                      className={cn(
                        "flex cursor-default items-center gap-2 rounded-sm px-2 outline-none select-none data-highlighted:bg-tint/[0.08]",
                        density === "comfortable" ? "min-h-[34px]" : "min-h-[30px]",
                        iid === v && "bg-accent/[0.12]",
                      )}
                    >
                      {i && (
                        <span className="flex min-w-0 flex-1 items-center gap-2 py-1">
                          <span className={cn("size-1.5 shrink-0 rounded-full", i.enabled ? dot[componentTone(i.state)] : "bg-fg-subtle")} title={componentStateLabel(i.state, i.enabled)} />
                          <span className="flex min-w-0 flex-1 flex-col">
                            <span className="truncate text-[13px]">{i.name}</span>
                            <span className="truncate font-mono text-2xs text-fg-subtle">
                              {i.id} · {i.component}
                            </span>
                          </span>
                          {i.isDefault && <span className="shrink-0 rounded-full bg-accent/14 px-1.5 text-2xs leading-4 font-medium text-accent">default</span>}
                        </span>
                      )}
                    </Base.Item>
                  );
                }}
              </Base.List>
              {!all.length && q.data && (
                <p className="px-2 py-1.5 text-2xs text-pretty text-fg-subtle">No instances of this kind yet. Add one in Settings → Components; until then the default applies.</p>
              )}
            </Base.Popup>
          </Base.Positioner>
        </Base.Portal>
      </Base.Root>
      {missing && (
        <Tip
          content={
            likely
              ? `“${v}” is a component, not an instance. Pick its instance “${likely.name}” (${likely.id}).`
              : `No instance has the id “${v}”: it was deleted, or the id is mistyped. Pick one from the list, or clear the field for the default.`
          }
        >
          <AlertTriangle size={13} className="shrink-0 text-warning" aria-label="Unknown instance" />
        </Tip>
      )}
    </div>
  );
}
