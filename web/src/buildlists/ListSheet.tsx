// Makes or changes a build list (D493): who shares the builds, how the next one
// is picked, and who builds when none of them can, in order. Where a build
// would run by it is at the bottom all the time, by the server's own rule.
//
// Research: GitHub's and Buildkite's queue editors ask for names of machines
// by heart, so here they are picked; Apple HIG on lists that are put in order
// (a handle, and the same by keyboard); NN/g on live previews of a rule.
import { useQueryClient } from "@tanstack/react-query";
import { ArrowDown, ArrowUp, GripVertical, Plus, RotateCw, TriangleAlert, X } from "lucide-react";
import { AnimatePresence, Reorder, useDragControls } from "motion/react";
import { useId, useRef, useState } from "react";
import { ApiError } from "@/api/api";
import { Checkbox } from "@/envs/parts";
import { DocsLink, Reveal } from "@/forms/widgets/common";
import { cn } from "@/lib/cn";
import { useDebounced } from "@/lib/debounced";
import { useSpring } from "@/lib/motion";
import { useSetting } from "@/settings/store";
import { errText } from "@/traces/http";
import { Button, IconButton } from "@/ui/button";
import { Choice } from "@/ui/choice";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { DropdownMenu } from "@/ui/dropdown";
import { Field, FieldTitle, Input } from "@/ui/input";
import type { MenuEntry } from "@/ui/menu-types";
import { Segmented } from "@/ui/segmented";
import { Select } from "@/ui/select";
import { toast } from "@/ui/toast";
import { blk, buildListsApi, useWhere, type At, type BuildListsView, type BuildMachineOption, type Draft as Asked } from "./api";
import type { Editing } from "./ListsCard";
import { addFallback, archTitle, cacheOf, CACHES, draftOf, fallbackChoices, machineOf, move, STRATEGIES, togglePool, type Draft } from "./logic";
import { WhereLine } from "./parts";

const GUIDE = "../site/src/content/docs/guides/build-machines.mdx#build-lists";
const box = "flex flex-col rounded-md bg-surface-2/60 px-3 shadow-[0_0_0_1px_var(--color-line)]";
const title = "text-xs font-medium text-fg-muted";

export function ListSheet({ ui, v, at, onClose }: { ui: Editing; v: BuildListsView; at: At; onClose(): void }) {
  const qc = useQueryClient();
  const name = useRef<HTMLInputElement>(null);
  const [edit, setEdit] = useState(ui.edit);
  const [d, setD] = useState<Draft>(() => (ui.edit ? draftOf(ui.edit) : ui.from!));
  const [error, setError] = useState<{ title: string; detail?: string; newer?: boolean } | null>(null);
  const group = useId();
  const set = (p: Partial<Draft>) => {
    setD((o) => ({ ...o, ...p }));
    setError(null);
  };
  const places = v.places.filter((p) => p.manage);
  const empty = !d.everyMachine && !d.pool.length;
  const asked: Asked | undefined = empty ? undefined : { list: { ...d, name: d.name.trim() || "New list" }, id: edit?.id, workspaceId: d.scopeId || at.workspaceId };
  const text = useDebounced(asked ? JSON.stringify(asked) : "", useSetting("ui.forms.error_delay"));
  const where = useWhere(text ? (JSON.parse(text) as Asked) : undefined);
  const save = async () => {
    setError(null);
    const l = { ...d, cache: cacheOf(d) };
    try {
      await (edit ? buildListsApi.update(edit.id, edit.revision, l) : buildListsApi.create(l));
      toast({ tone: "success", title: edit ? `${d.name.trim()} is changed` : `${d.name.trim()} is ready`, description: edit ? "Builds that wait go by it. One that runs stays where it is." : "Nothing uses it yet. Choose it for everything here, or in the Build settings of a service." });
      void qc.invalidateQueries({ queryKey: blk.all });
      onClose();
    } catch (e) {
      const api = e instanceof ApiError ? e : undefined;
      setError({ title: api ? api.message : "The list was not saved", detail: api ? api.detail : errText(e), newer: api?.code === "list_changed" });
      if (api?.code === "name_taken") name.current?.focus();
    }
  };
  /** Somebody else was faster: theirs, to change once more. */
  const load = async () => {
    const fresh = (await qc.fetchQuery({ queryKey: blk.list(at, true), queryFn: () => buildListsApi.list(at, true) })).items.find((l) => l.id === edit!.id);
    if (!fresh) return setError({ title: "This build list is gone", detail: "Somebody deleted it. Close this, and make a new one." });
    setEdit(fresh);
    setD(draftOf(fresh));
    setError(null);
  };
  const machines = [...v.machines, ...[...d.pool, ...d.fallbacks].filter((id) => !v.machines.some((m) => m.id === id)).map((id) => machineOf(v.machines, id))];
  const more = fallbackChoices(d, v.machines);
  const slow = machines.filter((m) => m.slow && (d.everyMachine ? m.builds : d.pool.includes(m.id) || d.fallbacks.includes(m.id)));
  return (
    <Sheet
      open={ui.open}
      onOpenChange={(o) => !o && onClose()}
      initialFocus={edit ? undefined : name}
      title={edit ? `Build list ${edit.name}` : "New build list"}
      description={
        <>
          Which machines build, and who takes over when they can't. <DocsLink href={GUIDE}>Guide</DocsLink>
        </>
      }
      footer={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant="primary" disabled={!d.name.trim() || empty} title={empty ? "Tick a machine first" : !d.name.trim() ? "Give it a name first" : undefined} onClick={save}>
            {edit ? "Save" : "Make the list"}
          </Button>
        </>
      }
    >
      <form
        className="flex flex-col gap-5"
        onSubmit={(e) => {
          e.preventDefault();
          if (d.name.trim() && !empty) void save();
        }}
      >
        <div className="flex flex-wrap gap-3">
          <Field label="Name" htmlFor={`${group}-name`} className="min-w-48 flex-1">
            <Input id={`${group}-name`} ref={name} value={d.name} maxLength={64} placeholder="Fast machines" autoComplete="off" onChange={(e) => set({ name: e.target.value })} />
          </Field>
          {!edit && places.length > 1 && (
            <div className="flex min-w-48 flex-1 flex-col gap-1.5">
              <span className={title}>For</span>
              <Select aria-label="For" value={d.scope === "workspace" ? d.scopeId : "instance"} onChange={(id) => set(id === "instance" ? { scope: "instance", scopeId: undefined } : { scope: "workspace", scopeId: id })} items={places.map((p) => ({ value: p.scopeId ?? "instance", label: p.scope === "instance" ? "Every workspace" : `Only ${p.name}` }))} />
            </div>
          )}
        </div>

        <section className="flex flex-col gap-2">
          <FieldTitle label="Who builds" className={title} />
          <Segmented<"all" | "some">
            aria-label="Who builds"
            className="self-start"
            value={d.everyMachine ? "all" : "some"}
            onChange={(m) => set(m === "all" ? { everyMachine: true, pool: [] } : { everyMachine: false, pool: v.machines.filter((x) => x.builds && !d.fallbacks.includes(x.id)).map((x) => x.id) })}
            items={[
              { value: "all", label: "Every machine", title: "Every machine that may build, also those that join later" },
              { value: "some", label: "Only these", title: "The machines you tick, and no other" },
            ]}
          />
          <Reveal show={!d.everyMachine}>
            <ul aria-label="Machines that share the builds" className={cn(box, "mt-0.5")}>
              {machines.map((m) => {
                const on = d.pool.includes(m.id);
                return (
                  <li key={m.id} className="relative flex min-h-11 items-center gap-3 py-1.5 not-first:border-t not-first:border-line/60">
                    {/* oxlint-disable-next-line jsx-a11y/label-has-associated-control -- Checkbox renders the input inside */}
                    <label className="flex min-w-0 flex-1 items-center gap-3 select-none">
                      <Checkbox checked={on} disabled={!m.builds && !on} onChange={(x) => set(togglePool(d, m.id, x))} />
                      <MachineText m={m} on={on} />
                    </label>
                  </li>
                );
              })}
            </ul>
          </Reveal>
        </section>

        <fieldset className="flex flex-col gap-2">
          <legend className={cn(title, "mb-2")}>How the next machine is picked</legend>
          {STRATEGIES.map((s) => (
            <Choice key={s.value} group={`${group}-how`} on={d.strategy === s.value} title={s.title} text={s.text} onPick={() => set({ strategy: s.value })} />
          ))}
        </fieldset>

        <section className="flex flex-col gap-2">
          <div className="flex min-h-6 items-center gap-2">
            <FieldTitle label="When none of them can" hint="In this order. A machine that is only busy is waited for." className={title} />
            <span className="flex-1" />
            <DropdownMenu
              align="end"
              entries={more.length ? more.map((m): MenuEntry => ({ kind: "item", label: m.name, onSelect: () => set(addFallback(d, m.id)) })) : [{ kind: "item", label: "No other machine builds", disabled: "Let one on Settings, Nodes", onSelect: () => {} }]}
              trigger={
                <Button size="xs" icon={Plus}>
                  Add a fallback
                </Button>
              }
            />
          </div>
          {d.fallbacks.length ? (
            <Reorder.Group as="ol" axis="y" values={d.fallbacks} onReorder={(fallbacks) => set({ fallbacks })} className={box} aria-label="Fallbacks, in order">
              <AnimatePresence initial={false}>
                {d.fallbacks.map((id, i) => (
                  <Fallback key={id} m={machineOf(v.machines, id)} i={i} n={d.fallbacks.length} onMove={(to) => set({ fallbacks: move(d.fallbacks, i, to) })} onRemove={() => set({ fallbacks: d.fallbacks.filter((x) => x !== id) })} />
                ))}
              </AnimatePresence>
            </Reorder.Group>
          ) : (
            <p className="rounded-md px-3 py-3 text-xs text-pretty text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">No fallback: a build fails when none of them can take it.</p>
          )}
        </section>

        <fieldset className="flex flex-col gap-2">
          <legend className={cn(title, "mb-2")}>Build cache of services</legend>
          {CACHES.map((c) => (
            <Choice key={c.value} group={`${group}-cache`} on={cacheOf(d) === c.value} title={c.title} text={c.text} onPick={() => set({ cache: c.value })} />
          ))}
          <Reveal show={cacheOf(d) === "share" && !!v.shareNote}>
            <p className="flex items-start gap-2 text-xs text-pretty text-warning">
              <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0" /> {v.shareNote}
            </p>
          </Reveal>
        </fieldset>

        {slow.length > 0 && (
          <p className="text-2xs leading-4 text-pretty text-fg-subtle">
            {slow.map((m) => m.name).join(", ")} {slow.length === 1 ? "connects" : "connect"} over HTTP. TCP is faster for builds.
          </p>
        )}

        <div data-bottom-bar className="sticky -bottom-4 -mx-5 -mb-4 flex flex-col gap-2 border-t border-line bg-surface px-5 py-3">
          <Reveal show={!!error}>
            <div role="alert" className="flex items-start gap-2 pb-1 text-xs text-pretty text-danger">
              <TriangleAlert size={13} aria-hidden className="mt-0.5 shrink-0" />
              <span className="min-w-0 flex-1">
                <span className="block font-medium">{error?.title}</span>
                {error?.detail}
              </span>
              {error?.newer && (
                <Button size="xs" icon={RotateCw} onClick={load}>
                  Load theirs
                </Button>
              )}
            </div>
          </Reveal>
          {empty ? (
            <div className="flex min-h-12 items-center rounded-md bg-surface-2/60 px-3 py-2 text-xs text-fg-subtle shadow-[inset_0_0_0_1px_var(--color-line)]">Tick at least one machine.</div>
          ) : (
            <WhereLine where={where.data} error={where.error} busy={where.isPlaceholderData} />
          )}
        </div>
        <button type="submit" hidden aria-label="Save" />
      </form>
    </Sheet>
  );
}

function MachineText({ m, on }: { m: BuildMachineOption; on: boolean }) {
  const facts = [archTitle(m.architecture), m.onlyBuilds && "only builds", m.running > 0 && `${m.running} ${m.running === 1 ? "build" : "builds"} now`].filter(Boolean).join(" · ");
  const bad = on && !!m.reason;
  return (
    <span className="min-w-0 flex-1">
      <span className={cn("block truncate text-[13px] leading-[18px] transition-colors duration-150", on ? "text-fg" : "text-fg-muted")}>{m.name}</span>
      <span className={cn("block text-2xs leading-4 text-pretty", bad ? "text-warning" : "text-fg-subtle")}>{[facts, m.reason].filter(Boolean).join(" · ")}</span>
    </span>
  );
}

function Fallback({ m, i, n, onMove, onRemove }: { m: BuildMachineOption; i: number; n: number; onMove(to: number): void; onRemove(): void }) {
  const drag = useDragControls();
  const spring = useSpring("snappy");
  const menu = useContextMenu(() => [
    { kind: "item", label: "Move up", icon: ArrowUp, disabled: !i && "It is the first", onSelect: () => onMove(i - 1) },
    { kind: "item", label: "Move down", icon: ArrowDown, disabled: i === n - 1 && "It is the last", onSelect: () => onMove(i + 1) },
    { kind: "separator" },
    { kind: "item", label: "Remove", icon: X, danger: true, onSelect: onRemove },
  ]);
  return (
    <Reorder.Item as="li" value={m.id} dragListener={false} dragControls={drag} transition={spring} initial={{ opacity: 0, y: -6 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} onContextMenu={menu} className="relative flex min-h-11 items-center gap-3 py-1.5 not-first:border-t not-first:border-line/60">
      <span aria-hidden className="tabular grid size-4 shrink-0 place-items-center rounded-full bg-tint/[0.08] text-2xs text-fg-muted">{i + 1}</span>
      <MachineText m={m} on />
      <IconButton label={`Remove ${m.name}`} size="icon-sm" icon={X} onClick={onRemove} />
      <button
        type="button"
        aria-label={`Move ${m.name}, ${i + 1} of ${n}. Use the arrow keys`}
        onPointerDown={(e) => drag.start(e)}
        onKeyDown={(e) => {
          if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return;
          e.preventDefault();
          const to = i + (e.key === "ArrowUp" ? -1 : 1);
          if (to >= 0 && to < n) onMove(to);
        }}
        className="k-ring grid size-7 shrink-0 cursor-grab touch-none place-items-center rounded-xs text-fg-subtle outline-none hover:text-fg active:cursor-grabbing"
      >
        <GripVertical size={14} />
      </button>
    </Reorder.Item>
  );
}
