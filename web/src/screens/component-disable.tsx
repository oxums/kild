// Disabling the default instance of a component kind (core/api handOverDefault).
// One step, not two: the confirmation itself asks which instance takes over
// (NN/g, "Confirmation Dialogs Can Prevent User Errors": say exactly what will
// happen, and make the safe choice the easy one). When it is the only instance
// and resources use it, the dialog explains why it can't be disabled instead
// of offering a button that would fail.
import { useState, useSyncExternalStore } from "react";
import type { ComponentInstance } from "@/api/types";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { motion } from "motion/react";
import { useSetting } from "@/settings/store";
import { Button } from "@/ui/button";
import { Dialog } from "@/ui/dialog";
import { HealthBadge } from "./component-state";

type Usage = { count: number; resources: { id: string; name: string }[] };
type Req =
  | { id: number; kind: "pick"; c: ComponentInstance; others: ComponentInstance[]; resolve(v: string | null): void }
  | { id: number; kind: "blocked"; c: ComponentInstance; usage: Usage; resolve(v: null): void };

let current: Req | null = null;
let seq = 0;
const listeners = new Set<() => void>();
const set = (r: Req | null) => {
  current = r;
  listeners.forEach((f) => f());
};

/** Asks which instance becomes the default; resolves its id, or null when cancelled. */
export function pickNewDefault(c: ComponentInstance, others: ComponentInstance[]): Promise<string | null> {
  return new Promise((resolve) => set({ id: ++seq, kind: "pick", c, others, resolve }));
}

/** Explains why the only instance of a kind can't be disabled while resources use it. */
export function explainInUse(c: ComponentInstance, usage: Usage): Promise<null> {
  return new Promise((resolve) => set({ id: ++seq, kind: "blocked", c, usage, resolve }));
}

/** "“A”, “B”, “C” and 4 more". */
export function namesOf(usage: Usage, max: number): string {
  const names = usage.resources.slice(0, max).map((r) => `“${r.name}”`);
  const more = usage.count - names.length;
  if (more > 0) return `${names.join(", ")} and ${more} more`;
  return names.length > 1 ? `${names.slice(0, -1).join(", ")} and ${names.at(-1)}` : (names[0] ?? "");
}

/** Mounted once in the signed-in shell. */
export function ComponentDialogHost() {
  const r = useSyncExternalStore(
    (f) => {
      listeners.add(f);
      return () => listeners.delete(f);
    },
    () => current,
  );
  const [last, setLast] = useState(r);
  if (r && r !== last) setLast(r);
  const shown = r ?? last;
  if (!shown) return null;
  const done = (v: string | null) => {
    shown.resolve(v as null);
    set(null);
  };
  return shown.kind === "pick" ? (
    <PickDialog key={shown.id} req={shown} open={r === shown} done={done} />
  ) : (
    <BlockedDialog key={shown.id} req={shown} open={r === shown} done={done} />
  );
}

/** The heir Kild recommends, and why in one line (docs/12-ui-ux.md #20). */
export function recommendHeir(others: ComponentInstance[]): { id: string; why: string } {
  const running = others.find((o) => o.enabled && (o.state === "serving" || o.state === "healthy"));
  if (running) return { id: running.id, why: `${running.name} is already running, so nothing waits for it to start.` };
  const first = others.find((o) => o.enabled) ?? others[0]!;
  return { id: first.id, why: `None is running now; ${first.name} starts as soon as you switch.` };
}

function PickDialog({ req, open, done }: { req: Extract<Req, { kind: "pick" }>; open: boolean; done(v: string | null): void }) {
  const { c, others } = req;
  const rec = recommendHeir(others);
  const [pick, setPick] = useState(rec.id);
  const spring = useSpring("bouncy");
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && done(null)}
      title={`Disable ${c.name}?`}
      description={`${c.name} is the default for its kind. Choose the instance that takes over; it starts now if it is stopped. ${c.name} stops and stays stopped until you enable it.`}
      size="sm"
      footer={
        <>
          <Button variant="ghost" onClick={() => done(null)}>
            Cancel
          </Button>
          <Button variant="danger" onClick={() => done(pick)}>
            Disable and switch
          </Button>
        </>
      }
    >
      <fieldset className="flex flex-col gap-1">
        <legend className="mb-1.5 text-xs font-medium text-fg-muted">New default</legend>
        {others.map((o) => {
          const on = pick === o.id;
          return (
            <label
              key={o.id}
              className={cn(
                "relative flex h-11 cursor-default items-center gap-3 rounded-md px-3 transition-[background-color,scale] duration-150 ease-out select-none active:scale-[0.99]",
                on ? "bg-white/[0.06]" : "hover:bg-white/[0.03]",
              )}
            >
              <input type="radio" name="new-default" value={o.id} checked={on} onChange={() => setPick(o.id)} className="peer sr-only" />
              <span
                aria-hidden
                className={cn(
                  "grid size-4 shrink-0 place-items-center rounded-full transition-[box-shadow] duration-150 peer-focus-visible:outline-2 peer-focus-visible:outline-offset-2 peer-focus-visible:outline-accent",
                  on ? "shadow-[inset_0_0_0_1.5px_var(--color-fg)]" : "shadow-[inset_0_0_0_1.5px_var(--color-line-strong)]",
                )}
              >
                <motion.span initial={false} animate={{ scale: on ? 1 : 0, opacity: on ? 1 : 0 }} transition={spring} className="size-2 rounded-full bg-fg" />
              </span>
              <span className="min-w-0 flex-1">
                <span className="flex items-center gap-1.5 truncate text-[13px] text-fg">
                  {o.name}
                  {o.id === rec.id && <span className="rounded-xs bg-accent/14 px-1 text-2xs font-medium text-accent">Recommended</span>}
                </span>
                <span className="block truncate font-mono text-2xs text-fg-subtle">{o.component}</span>
              </span>
              <HealthBadge state={o.state} enabled={o.enabled} />
            </label>
          );
        })}
        <p className="mt-1 px-1 text-2xs text-fg-subtle">{rec.why}</p>
      </fieldset>
    </Dialog>
  );
}

function BlockedDialog({ req, open, done }: { req: Extract<Req, { kind: "blocked" }>; open: boolean; done(v: null): void }) {
  const max = useSetting("ui.components.usage_preview");
  const { c, usage } = req;
  return (
    <Dialog
      open={open}
      onOpenChange={(o) => !o && done(null)}
      title={`${c.name} can't be disabled yet`}
      size="sm"
      footer={
        <Button variant="primary" onClick={() => done(null)}>
          OK
        </Button>
      }
    >
      <p className="text-pretty text-fg-muted">
        It is the only instance of its kind, and {namesOf(usage, max)} {usage.count === 1 ? "uses" : "use"} it. Add another instance of this kind first; disabling {c.name} then lets you pick it
        as the new default.
      </p>
    </Dialog>
  );
}
