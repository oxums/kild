// The one question before a delete, for one thing or for many. It is asked when
// - others wait for it (dependsOn, docs/17-adopted-features.md): whether they stop waiting, else the next deploy fails;
// - a queue or a key-value store goes: how much it holds and how long that is kept after the deploy;
// - it was never deployed: there is no delete to stage then, so it goes at once and no Undo brings it back.
// Specific, and not asked where Undo is enough: https://www.nngroup.com/articles/confirmation-dialog/
import { motion } from "motion/react";
import { ArrowRight } from "lucide-react";
import type { ReactNode } from "react";
import { ApiError } from "@/api/api";
import { qk } from "@/api/queries";
import type { EnvironmentView, ID, Resource } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { kvApi } from "@/kv/api";
import { bytes } from "@/lib/format";
import { useSpring } from "@/lib/motion";
import { queuesApi } from "@/queues/api";
import { compact, span } from "@/queues/logic";
import { getSetting } from "@/settings/store";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { volumeIn } from "./attach";
import type { DependentRow } from "./dependents";
import { NodeIcon } from "./NodeIcon";

interface Held {
  id: ID;
  /** "1.2k messages"; "" when it is empty, undefined when nobody could say. */
  what?: string;
  /** "7 days" */
  keep?: string;
  why?: string;
}

const plural = (n: number, one: string) => `${compact(n)} ${n === 1 ? one : `${one}s`}`;

/** What a queue or a key-value store holds; null for everything else, and for one that was never deployed. */
async function held(r: Resource): Promise<Held | null> {
  try {
    if (r.kind === "queue") {
      const v = await queuesApi.view(r.id);
      return { id: r.id, what: v.total ? plural(v.total, "message") : "", keep: span(v.graceMs) };
    }
    if (r.kind === "kv") {
      const v = await kvApi.view(r.id);
      return { id: r.id, what: v.stats.keys ? `${plural(v.stats.keys, "key")} (${bytes(v.stats.sizeBytes)})` : "", keep: span(v.graceMs) };
    }
    return null;
  } catch (e) {
    return e instanceof ApiError && e.status === 404 ? null : { id: r.id, why: e instanceof Error ? e.message : String(e) };
  }
}

const NOUNS: Partial<Record<string, string>> = { queue: "queue", kv: "store", volume: "volume" };

/** "queues" when all are; "services" for what runs, and "resources" for a mixture. */
export function nounOf(envId: ID, ids: ID[]): string {
  const v = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  const all = new Set(ids.map((id) => (volumeIn(v, id) ? "volume" : (NOUNS[v?.resources.find((r) => r.id === id)?.kind ?? ""] ?? "service"))));
  return `${all.size === 1 ? [...all][0] : "resource"}${ids.length === 1 ? "" : "s"}`;
}

/** What to say afterwards: only what was deployed is staged, the rest is gone already. `names` and `gone` by name. */
export function deletedSays(noun: string, names: string[], gone: string[]): { title: string; description: string } {
  const one = names.length === 1;
  const all = one ? names[0]! : `${names.length} ${noun}`;
  if (!gone.length) return { title: `${all} will be deleted`, description: "Staged. Deploy to apply." };
  if (gone.length === names.length) return { title: `${all} ${one ? "is" : "are"} gone`, description: "Never deployed, so at once." };
  return {
    title: `${names.length - gone.length} will be deleted, ${gone.length} ${gone.length === 1 ? "is" : "are"} gone`,
    description: `${gone.length > 3 ? `${gone.length} ${noun}` : gone.join(", ")} ${gone.length === 1 ? "was" : "were"} never deployed. The rest is staged: deploy to apply.`,
  };
}

const listClass = "mt-2.5 flex max-h-56 flex-col gap-0.5 overflow-y-auto rounded-md bg-tint/[0.04] p-1";

function Row({ children }: { children: ReactNode }) {
  const spring = useSpring("bouncy");
  return (
    <motion.li initial={{ opacity: 0, y: 4, scale: 0.98 }} animate={{ opacity: 1, y: 0, scale: 1 }} transition={spring} className="flex h-8 min-w-0 shrink-0 items-center gap-2 rounded-sm px-2 text-fg">
      {children}
    </motion.li>
  );
}

function Dependents({ rows }: { rows: DependentRow[] }) {
  return (
    <ul className={listClass}>
      {rows.map((d) => (
        <Row key={d.resource.id}>
          <NodeIcon icon={d.resource.icon} name={d.resource.name} size={16} />
          <span className="min-w-0 truncate font-medium">{d.resource.name}</span>
          <ArrowRight aria-label="waits for" size={12} className="shrink-0 text-fg-subtle" />
          <span className="flex min-w-0 flex-1 items-center gap-1.5 truncate text-fg-muted">
            {d.waitsFor.map((w) => (
              <span key={w.resource.id} className="inline-flex min-w-0 items-center gap-1">
                <NodeIcon icon={w.resource.icon} name={w.resource.name} size={13} />
                <span className="truncate">{w.resource.name}</span>
              </span>
            ))}
          </span>
          <span className="shrink-0 text-2xs text-fg-subtle tabular-nums">{d.waitsFor[0]?.condition || "healthy"}</span>
        </Row>
      ))}
    </ul>
  );
}

const asking = new Set<string>();

/** Asks what there is to ask before these are deleted. True at once when there is nothing, and false while the same is asked already: Delete was pressed twice. */
export async function confirmDelete(envId: ID, ids: ID[], dependents: DependentRow[] = []): Promise<boolean> {
  const key = ids.toSorted().join();
  if (asking.has(key)) return false;
  asking.add(key);
  try {
    return await ask(envId, ids, dependents);
  } finally {
    asking.delete(key);
  }
}

/** Says that the server is asked, once that takes a while. */
async function reading<T>(p: Promise<T>, what: string): Promise<T> {
  let id: string | undefined;
  const t = setTimeout(() => (id = toast({ title: `Reading what ${what}…`, duration: Infinity })), getSetting("ui.feedback.spinner_delay"));
  return p.finally(() => {
    clearTimeout(t);
    if (id) toast.dismiss(id);
  });
}

async function ask(envId: ID, ids: ID[], dependents: DependentRow[]): Promise<boolean> {
  const v = queryClient.getQueryData<EnvironmentView>(qk.env(envId));
  const created = new Set(v?.changeset?.changes.filter((c) => c.op === "create").map((c) => c.resourceId));
  const fresh = ids.filter((id) => created.has(id));
  const known = new Map(v?.resources.map((r) => [r.id, r]));
  const holds = (
    await reading(Promise.all(ids.flatMap((id) => (created.has(id) || !known.has(id) ? [] : held(known.get(id)!)))), ids.length === 1 ? `${known.get(ids[0]!)?.name} holds` : "they hold")
  ).filter((h) => h !== null);
  if (!dependents.length && !holds.length && !fresh.length) return true;

  const nameOf = (id: ID) => known.get(id)?.name ?? volumeIn(v, id)?.volume.name ?? id;
  const one = ids.length === 1;
  const noun = nounOf(envId, ids);
  const what = one ? `“${nameOf(ids[0]!)}”` : `these ${ids.length} ${noun}`;
  const n = dependents.length;
  const full = holds.some((h) => h.what !== "");
  const says: ReactNode[] = [];
  if (n)
    says.push(
      <>
        {n === 1 ? "It starts after" : "They start after"} {what}. Delete it alone and the next deploy fails, because they would wait for something that is gone. Remove the
        dependency from {n === 1 ? "it" : "them"} too?
        <Dependents rows={dependents} />
      </>,
    );
  if (one && holds[0]) {
    const h = holds[0];
    const queue = known.get(h.id)?.kind === "queue";
    says.push(
      `${h.what ? `${nameOf(h.id)} holds ${h.what}.` : h.what === "" ? `${nameOf(h.id)} is empty.` : `What ${nameOf(h.id)} holds could not be read: ${h.why}.`} When you deploy, services that use it get 404 at once${full ? `, but what it holds is kept for ${h.keep ?? "a while"} (${queue ? "queue" : "kv"}.delete_grace): undoing the delete in that time brings it back. After that it is erased for good` : ""}.${full && !queue ? " Export first to keep a copy." : ""}`,
    );
  } else if (holds.length)
    says.push(
      <>
        When you deploy, services that use them get 404 at once.{full && " What they hold is kept for the time below: undoing the delete in that time brings it back. After that it is erased for good."}
        <ul className={listClass}>
          {holds.map((h) => (
            <Row key={h.id}>
              <NodeIcon icon={known.get(h.id)?.icon} name={nameOf(h.id)} size={16} />
              <span className="min-w-0 flex-1 truncate font-medium">{nameOf(h.id)}</span>
              <span className={h.what === undefined ? "truncate text-warning" : "shrink-0 text-fg-muted tabular-nums"} title={h.why}>
                {h.what === undefined ? `Could not be read: ${h.why}` : h.what || "empty"}
              </span>
              {h.what && <span className="shrink-0 text-2xs text-fg-subtle tabular-nums">kept {h.keep}</span>}
            </Row>
          ))}
        </ul>
      </>,
    );
  if (fresh.length)
    says.push(
      `${fresh.length === ids.length ? (one ? "It was" : "They were") : fresh.length <= 3 ? `${fresh.map(nameOf).join(", ")} ${fresh.length === 1 ? "was" : "were"}` : `${fresh.length} of the ${ids.length} were`} never deployed, so ${fresh.length === 1 ? "it goes" : "they go"} at once, with every setting. This can't be undone.`,
    );
  if (fresh.length < ids.length) says.push(`${fresh.length ? "The rest is" : n || !one ? "All of it is" : "It is"} staged: Undo or Review brings it back until you deploy.`);

  return confirm({
    title: n ? (n === 1 ? `${dependents[0]!.resource.name} waits for ${what}` : `${n} services wait for ${what}`) : one ? `Delete ${nameOf(ids[0]!)}?` : `Delete ${ids.length} ${noun}?`,
    body: (
      <div className="flex flex-col gap-2.5">
        {says.map((s, i) => (
          // oxlint-disable-next-line react/no-array-index-key -- written once, never reordered
          <div key={i}>{s}</div>
        ))}
      </div>
    ),
    confirmLabel: n ? "Remove the dependency and delete" : `Delete ${noun}`,
    danger: true,
  });
}
