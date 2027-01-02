// One node in full, at /settings/nodes?node=<id>: what its state asks for, its
// checks with their fixes, what runs there, its load, and its facts.
import { Copy, ExternalLink, Globe, ListChecks, PauseCircle, RotateCw, Server, TriangleAlert, Truck, Undo2 } from "lucide-react";
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useEffectEvent, useState, type ReactNode } from "react";
import { mentionItem, resourceMention } from "@/assistant/mention-menu";
import { useKeepFocus } from "@/fixes/keep-focus";
import { NodeGpus } from "@/gpu/NodeGpus";
import { ago } from "@/lib/format";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { CommandLine, StatusGlyph } from "@/screens/doctor-parts";
import { SettingLink, SettingText } from "@/settings/SettingLink";
import { Button, IconButton } from "@/ui/button";
import { CheckButton } from "@/ui/check-button";
import { useContextMenu } from "@/ui/context-menu";
import { Sheet } from "@/ui/dialog";
import { EmptyState } from "@/ui/empty-state";
import { SpinnerClassic } from "@/ui/spinners";
import { Tip, Truncated } from "@/ui/tooltip";
import type { Node, NodeList, NodesCheck, Work } from "./api";
import { Checklist } from "./Checklist";
import { Connection } from "./Connection";
import { AGENT_LOG, builds, cannotUpdate, checksOf, clock, describe, facts, isBuild, onlyBuilds, rest, restarts, runsSandboxes } from "./logic";
import { addressOf, nodeMenu, type PageActions } from "./menus";
import { NodePorts, NodeRole } from "./NodeRole";
import * as ops from "./ops";
import { Processors } from "./Processors";
import { Purpose } from "./Purpose";
import { asOf, CheckFix, MoreButton, sentence, StateWord, UsageBars } from "./parts";
import { useNodeMemory } from "./queries";
import { movedOut } from "./swap-logic";

export function NodeSheet({ id, list, now, page, onClose }: { id: string | undefined; list: NodeList; now: number; page: PageActions; onClose(): void }) {
  const found = id ? list.nodes.find((n) => n.id === id || n.name === id) : undefined;
  // What was shown stays while the sheet slides out, which it also does when the node is removed.
  const [last, setLast] = useState(found);
  if (found && found !== last) setLast(found);
  const removed = !!id && !found && (last?.id === id || last?.name === id);
  const leave = useEffectEvent(onClose);
  useEffect(() => {
    if (removed) leave();
  }, [removed]);
  const n = found ?? (!id || removed ? last : undefined);
  const close = (o: boolean) => !o && onClose();
  if (!n)
    return (
      <Sheet open={!!id} onOpenChange={close} title="Node">
        <EmptyState icon={Server} title="This node is gone" body="It was removed from this Kild, or the link names another one." action={<Button size="sm" onClick={onClose}>Show all nodes</Button>} />
      </Sheet>
    );
  const entries = nodeMenu(n, list.nodes, list.version, page);
  const machine = page.emulation?.find((x) => x.node === n.id);
  // Of no use on a node that only builds: shown while something is on that somebody may want off.
  const only = !n.server && onlyBuilds(n);
  const processors = (!only || machine?.emulators.some((x) => x.state === "on")) && (
    <Section title="Processors">
      <Processors n={n} m={machine} error={page.emulationError} />
    </Section>
  );
  const purpose = (
    <Section title="What it is for">
      <Purpose key={n.id} n={n} />
    </Section>
  );
  return (
    <Sheet
      open={!!id && !removed}
      onOpenChange={close}
      title={n.server ? "Server" : n.name}
      description={facts(n) || "It has not said what it is yet"}
      footer={
        <>
          {!n.server && (
            <Button size="sm" icon={Copy} disabled={!addressOf(n)} onClick={() => ops.copy(addressOf(n), "the address")}>
              Copy address
            </Button>
          )}
          <span className="flex-1" />
          <MoreButton n={n} entries={entries} />
          <Button size="sm" variant="ghost" onClick={onClose}>
            Close
          </Button>
        </>
      }
    >
      <div className="flex flex-col gap-5">
        <State n={n} list={list} now={now} />
        <Section
          title="Load"
          note={asOf(n, now)}
          action={
            <Button size="xs" variant="ghost" disabled={n.stale} onClick={() => page.swap(n)}>
              {n.usage && !n.usage.swapTotal ? "Add swap file…" : "Manage swap…"}
            </Button>
          }
        >
          <UsageBars n={n} />
        </Section>
        <NodeGpus node={n.id} stale={n.stale} />
        {n.server ? (
          <>
            {list.nodes.length > 1 && (
              <>
                {purpose}
                <Section title="For services">
                  <NodeRole n={n} all={list.nodes} />
                </Section>
              </>
            )}
            {processors}
            <p className="text-xs text-pretty text-fg-muted">
              Kild itself runs here, with every service, database, cron and sandbox that is not on a node. They are listed in their projects. To keep new sandboxes off it, name another machine in <SettingLink k="sandbox.node" />.
            </p>
          </>
        ) : (
          <>
            {n.state === "joining" || !n.checkedAt ? (
              <Section title="Joining">
                <Checklist n={n} />
              </Section>
            ) : (
              <Checks n={n} />
            )}
            <WorkList n={n} />
            {purpose}
            <Section title="Connection">
              <Connection key={n.id} n={n} listener={list.listener} />
            </Section>
            {(!only || n.public) && (
              <Section title="For services">
                <NodeRole n={n} all={list.nodes} />
              </Section>
            )}
            <Section title="Public ports" note={n.ports?.length ? String(n.ports.length) : ""}>
              <NodePorts n={n} />
            </Section>
            {processors}
          </>
        )}
        <Facts n={n} list={list} now={now} />
      </div>
    </Sheet>
  );
}

export function Section({ title, note, action, children }: { title: string; note?: string; action?: ReactNode; children: ReactNode }) {
  return (
    <section className="flex flex-col gap-2">
      <div className="flex h-6 items-center gap-2">
        <h3 className="text-xs font-medium text-fg-muted">{title}</h3>
        {note && <span className="tabular text-2xs text-fg-subtle">{note}</span>}
        <span className="flex-1" />
        {action}
      </div>
      {children}
    </section>
  );
}

/** The state, what it means, and the buttons it asks for. */
function State({ n, list, now }: { n: Node; list: NodeList; now: number }) {
  const spring = useSpring("snappy");
  const s = describe(n, now);
  const away = n.state === "unreachable" && !n.blocked && !n.closed;
  const keep = useKeepFocus(`${n.state} ${!!n.blocked && !n.blocked.switches}`, true);
  return (
    <div className="flex flex-col gap-2.5">
      <div {...keep} tabIndex={-1} className="rounded-lg bg-surface-2 px-3.5 py-3 outline-none">
        <div className="flex min-h-6 items-center gap-2 max-sm:flex-wrap">
          <StateWord n={n} now={now} className={cn("text-[13px]", n.state === "draining" && "max-sm:w-full")} />
          <span className="flex-1" />
          {n.state === "draining" && (
            <Button size="xs" variant="ghost" icon={Undo2} onClick={() => ops.cancelDrain(n)}>
              Cancel drain
            </Button>
          )}
          {n.state === "draining" && (
            <Button size="xs" icon={PauseCircle} disabled={n.stale} onClick={() => ops.drainNode(n, true)}>
              {rest(n)} the rest now
            </Button>
          )}
          {(n.state === "cordoned" || n.state === "drained") && (
            <Button size="xs" onClick={() => ops.setCordon(n, false)}>
              Allow new work
            </Button>
          )}
          {n.state === "cordoned" && n.work.some((w) => w.running) && (
            <Button size="xs" icon={Truck} disabled={n.stale} onClick={() => ops.drainNode(n)}>
              Move work away
            </Button>
          )}
          {n.blocked && !n.blocked.switches && (
            <Button size="xs" icon={Globe} onClick={() => ops.overHttp(n)}>
              Use HTTP instead
            </Button>
          )}
        </div>
        <p className="mt-0.5 text-xs text-pretty text-fg-muted select-text">
          <SettingText text={s.detail} />
          {n.drain && ` Started at ${clock(n.drain.startedAt, now)}.`}
        </p>
        {away && (
          <div className="mt-2 flex flex-col gap-1.5">
            <p className="text-xs text-pretty text-fg-muted">Check that the machine is on and online. Then read its agent&apos;s log on it:</p>
            <CommandLine command={AGENT_LOG} />
          </div>
        )}
        {n.blocked && !n.blocked.switches && (n.blocked.command ?? n.blocked.rule) && (
          <div className="mt-2 flex flex-col gap-1.5">
            <p className="text-xs text-pretty text-fg-muted">{n.blocked.command ? "To open the port on this server:" : "To let it in, add this to the grants in your tailnet's access controls:"}</p>
            <CommandLine command={(n.blocked.command ?? n.blocked.rule)!} what={n.blocked.command ? undefined : "rule"} />
          </div>
        )}
      </div>
      <AnimatePresence initial={false}>
        {n.warnings.map((w) => (
          <motion.div key={w} initial={{ opacity: 0, scale: 0.98 }} animate={{ opacity: 1, scale: 1 }} exit={{ opacity: 0 }} transition={spring} className="flex items-start gap-2 rounded-md bg-warning/10 px-3 py-2 text-xs text-pretty text-fg select-text">
            <TriangleAlert size={13} aria-label="Warning" className="mt-0.5 shrink-0 text-warning" />
            <span className="min-w-0 break-words">
              <SettingText text={sentence(w)} />
            </span>
          </motion.div>
        ))}
      </AnimatePresence>
      {n.needsUpdate && !cannotUpdate(n, list.nodes, list.version) && (
        <Button size="sm" variant="primary" icon={RotateCw} className="self-start" onClick={() => ops.updateNode(n, list.version)}>
          Update to {list.version}
        </Button>
      )}
    </div>
  );
}

function Checks({ n }: { n: Node }) {
  const checks = checksOf(n);
  return (
    <Section
      title="Checks"
      note={n.checkedAt ? `${ago(n.checkedAt)}` : ""}
      action={
        n.stale ? undefined : (
          <CheckButton size="xs" icon={ListChecks} run={() => ops.checkNode(n)}>
            Run checks
          </CheckButton>
        )
      }
    >
      {checks.length === 0 ? (
        <p className="text-xs text-fg-subtle">Nothing was checked yet.</p>
      ) : (
        <ul className={cn("flex flex-col rounded-lg bg-surface-2 px-3.5 py-1.5 transition-opacity duration-200", n.checking && "opacity-60")}>
          {checks.map((c) => (
            <CheckRow key={c.step + c.name} c={c} />
          ))}
        </ul>
      )}
    </Section>
  );
}

function CheckRow({ c }: { c: NodesCheck }) {
  const menu = useContextMenu(() => [
    { kind: "item", label: "Copy command", icon: Copy, disabled: c.command ? false : c.ok ? "Nothing to fix" : "This fix isn't a command", onSelect: () => void ops.copy(c.command ?? "", "the command") },
    { kind: "item", label: "Copy result", disabled: c.detail ? false : "It said nothing more", onSelect: () => void ops.copy(c.detail ?? "", "the result") },
  ]);
  return (
    // oxlint-disable-next-line jsx-a11y/no-noninteractive-element-interactions -- right-click shortcut only: the fix has its own copy button, and the text can be selected
    <li onContextMenu={menu} className="py-1">
      <div className="flex min-h-5 items-start gap-2.5">
        <StatusGlyph status={c.ok ? "ok" : c.step === "builds" && !c.fix ? "skip" : "fail"} className="mt-[3px]" />
        {c.ok ? (
          <p className="min-w-0 flex-1 text-xs leading-5 select-text">
            <span className="text-fg">{c.name}</span>
            {c.detail && <span className="text-fg-subtle"> {c.detail}</span>}
          </p>
        ) : (
          <div className="min-w-0 flex-1 pb-1">
            <CheckFix check={c} />
          </div>
        )}
      </div>
    </li>
  );
}

function WorkList({ n }: { n: Node }) {
  return (
    <Section title={n.state === "drained" ? "Kept here" : "What runs here"} note={n.work.length ? String(n.work.length) : ""}>
      {n.work.length === 0 ? (
        <p className="text-xs text-pretty text-fg-subtle">
          Nothing.{" "}
          {onlyBuilds(n) ? (
            "What is built here is listed while it is built."
          ) : (
            <>
              {runsSandboxes(n) && (
                <>
                  While <SettingLink k="sandbox.node" /> is auto, a new sandbox runs on the machine with the most free memory.{" "}
                </>
              )}
              Services go where <SettingLink k="placement.strategy" /> says with their next deployment.{builds(n) && " What is built here is listed while it is built."}
            </>
          )}
        </p>
      ) : (
        <ul className="flex flex-col rounded-lg bg-surface-2 p-1">
          <AnimatePresence initial={false}>
            {n.work.map((w) => (
              <WorkRow key={w.kind + w.id} w={w} />
            ))}
          </AnimatePresence>
        </ul>
      )}
    </Section>
  );
}

function WorkRow({ w }: { w: Work }) {
  const spring = useSpring("snappy");
  const why = ops.cannotOpen(w);
  const menu = useContextMenu(() => [
    { kind: "item", label: isBuild(w) ? "Open its deployment" : "Open", icon: ExternalLink, disabled: why, onSelect: () => void ops.openWork(w) },
    { kind: "separator" },
    ...(ops.ON_CANVAS.has(w.kind) && w.environmentId ? [mentionItem(resourceMention(w.environmentId, w.id, w.name))] : []),
    { kind: "item", label: "Copy name", icon: Copy, onSelect: () => void ops.copy(w.name, "the name") },
    { kind: "item", label: "Copy ID", onSelect: () => void ops.copy(w.id, "the ID") },
  ]);
  const row = (
    <>
      {isBuild(w) ? <SpinnerClassic size={12} className="-mx-[3px] shrink-0 text-building" /> : <span className={cn("size-1.5 shrink-0 rounded-full", w.running ? "bg-live" : "bg-old")} aria-hidden />}
      <Truncated className="min-w-0 flex-1 text-[13px] text-fg">{w.name}</Truncated>
      <span className="shrink-0 text-2xs text-fg-subtle">{w.kind}</span>
      <span className="w-24 shrink-0 text-right text-2xs text-fg-muted">{w.inUse && w.kind !== "service with a volume" && !isBuild(w) ? `${w.state}, in use` : w.state}</span>
    </>
  );
  const cls = "flex h-8 w-full items-center gap-2.5 rounded-md px-2.5 text-left";
  return (
    <motion.li layout="position" initial={{ opacity: 0, y: -4 }} animate={{ opacity: 1, y: 0 }} exit={{ opacity: 0, scale: 0.98 }} transition={spring} onContextMenu={menu}>
      {!why ? (
        <button type="button" onClick={() => void ops.openWork(w)} className={cn(cls, "outline-none transition-[background-color,scale] duration-150 ease-out hover:bg-tint/[0.05] active:scale-[0.985] k-ring")}>
          {row}
        </button>
      ) : (
        <div className={cls}>{row}</div>
      )}
    </motion.li>
  );
}

function Facts({ n, list, now }: { n: Node; list: NodeList; now: number }) {
  const why = cannotUpdate(n, list.nodes, list.version);
  const swap = useNodeMemory(n.id, !n.stale && !!n.usage?.swapTotal).data?.swap;
  const moved = movedOut(swap);
  const own = (n.addresses ?? []).filter((a) => a !== n.address);
  const rows: [string, ReactNode, string?][] = [
    ["Address", n.address, n.address],
    ["Its own addresses", own.join(", "), own.join("\n")],
    ["Host name", n.hostname, n.hostname],
    ["Kernel", n.kernel, n.kernel],
    [
      "Version",
      n.version && (
        <span className="inline-flex items-center gap-2">
          {n.version}
          {!n.server &&
            (n.updating ? (
              <SpinnerClassic size={12} />
            ) : (
              <Tip content={why || `Runs its own updater for ${list.version}. ${restarts(n)}`}>
                <Button size="xs" className="h-5 font-sans" aria-disabled={!!why || undefined} disabled={!!why} onClick={() => ops.updateNode(n, list.version)}>
                  Update
                </Button>
              </Tip>
            ))}
        </span>
      ),
      n.version,
    ],
    ["Certificate", n.certificateExpiresAt && `renews by itself, valid until ${clock(n.certificateExpiresAt, now)}`],
    ["Joined", n.joinedAt && new Date(n.joinedAt).toLocaleString()],
    ["Last heard of", n.lastSeen && (n.stale ? new Date(n.lastSeen).toLocaleString() : "just now")],
    [
      "Paused services",
      moved && (
        <Tip content={`Their memory goes to swap in a quiet moment, and comes back when they wake.${swap?.pausedMemory?.why ? ` ${swap.pausedMemory.why}.` : ""}`}>
          <span>{moved}</span>
        </Tip>
      ),
    ],
    ["ID", n.id, n.id],
  ];
  return (
    <Section title="Details">
      <dl className="grid grid-cols-[8.5rem_1fr] gap-x-4 gap-y-1 text-[13px]">
        {rows
          .filter(([, v]) => v)
          .map(([k, v, text]) => (
            <div key={k} className="group contents">
              <dt className="leading-6 text-fg-subtle">{k}</dt>
              <dd className="tabular flex min-h-6 min-w-0 items-center gap-1 font-mono text-xs text-fg">
                <span className="min-w-0 break-words select-text">{v}</span>
                {text && <IconButton label={`Copy ${k.toLowerCase()}`} size="icon-sm" icon={Copy} className="size-6 shrink-0 opacity-0 group-hover:opacity-100 focus-visible:opacity-100" onClick={() => ops.copy(text, k.toLowerCase())} />}
              </dd>
            </div>
          ))}
      </dl>
    </Section>
  );
}
