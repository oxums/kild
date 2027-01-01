// A node that does not answer, said where it hurts (D356): on the panel of a
// service whose replicas or data are on it, and of the volume itself. Since
// when, what runs elsewhere already, what waits and why, and the two ways on:
// bring it back (nothing is lost) or start it elsewhere (./MoveSheet says from
// what: a backup, an old copy, nothing). Calm on purpose: most silent machines
// come back.
import { ArrowRightLeft, LifeBuoy, Unplug } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useState } from "react";
import { useNow } from "@/backups/parts";
import { DocsLink } from "@/forms/widgets/common";
import { useSpring } from "@/lib/motion";
import { CommandLine } from "@/screens/doctor-parts";
import { Button } from "@/ui/button";
import { Hold } from "@/ui/skeleton";
import { AGENT_LOG, clock } from "./logic";
import { openMove } from "./move-store";
import { usePlacesPending, type Places } from "./placement-queries";
import { lostSummary } from "./placement-logic";

export function LostNode({ envId, places }: { envId: string; places: Places }) {
  const spring = useSpring("gentle");
  const lost = places.replicas.some((r) => r.state === "unreachable") || places.volumes.some((v) => v.state === "unreachable");
  if (usePlacesPending(envId)) return <Hold />;
  return (
    <AnimatePresence initial={false}>
      {lost && (
        <motion.div key="lost" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="-mx-1 shrink-0 overflow-hidden px-1">
          <Banner envId={envId} places={places} />
        </motion.div>
      )}
    </AnimatePresence>
  );
}

function Banner({ envId, places }: { envId: string; places: Places }) {
  const now = useNow(1000);
  const spring = useSpring("gentle");
  const [help, setHelp] = useState(false);
  const s = lostSummary(places.replicas, places.volumes, now);
  const volume = places.volumes.find((v) => v.state === "unreachable");
  if (!s) return null;
  return (
    <section aria-label={`${s.node} does not answer`} className="mb-0.5 rounded-[12px] bg-[color-mix(in_oklab,var(--color-warning)_7%,var(--color-surface))] px-3 py-2.5 shadow-[0_0_0_1px_color-mix(in_oklab,var(--color-warning)_24%,transparent)]">
      <div className="flex gap-3">
        <span className="grid size-7 shrink-0 place-items-center rounded-full bg-warning/12 text-warning">
          <Unplug size={14} strokeWidth={2} aria-hidden />
        </span>
        <div className="min-w-0 flex-1">
          <div className="text-[13px] leading-5 font-medium text-fg">
            {s.node} does not answer since {clock(s.since, now)}
          </div>
          <ul className="flex flex-col gap-0.5 text-xs leading-4 text-pretty text-fg-muted">
            {s.lines.map((l) => (
              <li key={l}>{l}</li>
            ))}
            {!s.lines.length && !s.soon && <li>What runs there may still run. Kild cannot see it until it answers.</li>}
            {s.soon > 0 && (
              <li>
                {s.soon === 1 ? "1 replica starts" : `${s.soon} replicas start`} on another node {s.left ? "in " : "now"}
                {s.left && <span className="tabular font-mono text-fg">{s.left}</span>}
                {s.left && ", unless it is back before."}
              </li>
            )}
          </ul>
          <div className="flex flex-wrap gap-2 pt-2">
            <Button size="sm" variant="primary" icon={LifeBuoy} aria-expanded={help} onClick={() => setHelp(!help)}>
              Bring it back
            </Button>
            {volume && (
              <Button size="sm" icon={ArrowRightLeft} onClick={() => openMove(envId, volume.id)}>
                Start it elsewhere…
              </Button>
            )}
          </div>
        </div>
      </div>
      <AnimatePresence initial={false}>
        {help && (
          <motion.div key="help" initial={{ height: 0, opacity: 0 }} animate={{ height: "auto", opacity: 1 }} exit={{ height: 0, opacity: 0 }} transition={spring} className="overflow-hidden">
            <div className="pt-3 pl-10">
              <BringBack node={s.node} data={s.data} />
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </section>
  );
}

const step = "flex flex-col gap-1.5 text-xs text-pretty text-fg-muted";

/** What to look at, in the order it usually is: the machine, Kild's agent on it, the way between them. */
export function BringBack({ node, data }: { node: string; data: boolean }) {
  return (
    <ol className="flex list-none flex-col gap-3">
      <li className={step}>
        <span>
          <b className="font-medium text-fg">1. Is it on?</b> Look at {node} itself or at your provider's page, and start it there if it is off.
        </span>
      </li>
      <li className={step}>
        <span>
          <b className="font-medium text-fg">2. Does Kild's agent run?</b> On {node}, in a terminal:
        </span>
        <CommandLine command="sudo systemctl status kild-agent" />
        <span>If it does not say active (running), start it again:</span>
        <CommandLine command="sudo systemctl restart kild-agent" />
      </li>
      <li className={step}>
        <span>
          <b className="font-medium text-fg">3. Does it reach the server?</b> Its log says what stops it:
        </span>
        <CommandLine command={AGENT_LOG} />
      </li>
      <li className="text-xs text-pretty text-fg-subtle">As soon as it answers, everything here goes on by itself{data ? ", with its data as it was" : ""}. <DocsLink href="../site/src/content/docs/guides/nodes.mdx#a-lost-node">More about lost nodes</DocsLink></li>
    </ol>
  );
}
