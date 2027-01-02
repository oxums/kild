// A machine's card on the canvas, in the service card's visual language
// (docs/18-ui-design.md) and a line taller: the system's logo and the name,
// its public address or what it is made of, its address on the network (click
// to copy), its state, and the four sparklines. Every line has a fixed height,
// so nothing moves when the machine's own view arrives.
import { AnimatePresence, motion } from "motion/react";
import { useEffect, useRef } from "react";
import { useCanvasEnv, useIsStaged } from "@/canvas/ctx";
import { DomainLine } from "@/canvas/DomainLine";
import { cardLinks } from "@/canvas/domains";
import { startRename, useIsRenaming } from "@/canvas/handle";
import { NodeIcon } from "@/canvas/NodeIcon";
import { rename } from "@/canvas/ops";
import type { CanvasStore } from "@/canvas/engine/store";
import { Sparklines } from "@/canvas/Sparklines";
import { StateDots } from "@/canvas/StateDots";
import { pullStatusLabel } from "@/lib/pull-format";
import { useSpring } from "@/lib/motion";
import { usePull } from "@/live/pull";
import { errorText } from "@/panel/ops";
import { useSetting } from "@/settings/store";
import { Skeleton } from "@/ui/skeleton";
import { Tip } from "@/ui/tooltip";
import { useVmSetting } from "./config";
import { sizeOf, sizeText, systemName, troubleOf } from "./logic";
import { AddressChip, MachineLine } from "./parts";
import { useMachine } from "./queries";

function RenameInput({ envId, id, name }: { envId: string; id: string; name: string }) {
  const ref = useRef<HTMLInputElement>(null);
  useEffect(() => {
    ref.current?.focus();
    ref.current?.select();
  }, []);
  const done = (commit: boolean) => {
    const v = ref.current?.value ?? name;
    startRename(null);
    if (commit) void rename(envId, id, v);
  };
  return (
    <input
      ref={ref}
      defaultValue={name}
      aria-label="Machine name"
      spellCheck={false}
      data-nodrag
      className="k-node-title -mx-1 min-w-0 flex-1 rounded-[5px] bg-tint/[0.06] px-1 ring-1 ring-accent/60 outline-none"
      onKeyDown={(e) => {
        e.stopPropagation();
        if (e.key === "Enter") done(true);
        if (e.key === "Escape") done(false);
      }}
      onBlur={() => done(true)}
    />
  );
}

export function VMNode({ id, store }: { id: string; store: CanvasStore }) {
  const envId = useCanvasEnv();
  const { r, q, v, m } = useMachine(envId, id);
  const staged = useIsStaged(envId, id);
  const renaming = useIsRenaming(id);
  const width = useSetting("ui.canvas.node.width");
  const height = useSetting("ui.canvas.node.height") + useVmSetting("ui.vm.node_height");
  const spring = useSpring("bouncy");
  const pulling = pullStatusLabel(usePull(r?.status?.state === "deploying" ? r.status.deploymentId : undefined));
  if (!r) return <div style={{ width, height }} />;

  const links = cardLinks(r);
  // One problem at a time in the line under the name: the newest deploy's first, then cloud-init's.
  const problem = r.status?.lastDeployFailed
    ? { label: "Last deploy failed", tip: r.status.message || "The newest deployment failed. The machine runs on with its old settings." }
    : v?.cloudInit?.status === "error"
      ? { label: "Cloud-init failed", tip: v.cloudInit.errors[0] ?? "A step of its first start failed. Its page has the log." }
      : r.routeErrors?.[0]
        ? { label: "Not reachable", tip: r.routeErrors[0].message }
        : troubleOf(v, r.status)
          ? { label: "Needs a look", tip: troubleOf(v, r.status)! }
          : undefined;
  const about = `${systemName(r.source?.image)} · ${sizeText(sizeOf(r.config))}`;

  return (
    <div className="k-node group/node" data-staged={staged || undefined} data-tone={m.tone} style={{ width }}>
      <StateDots store={store} id={id} tone={m.tone} loading={q.isLoading} />
      <div className="k-card relative" style={{ height }}>
        <div className="flex h-6 items-center gap-2 pr-14">
          <NodeIcon icon={r.icon} name={r.name} size={20} />
          {renaming ? (
            <RenameInput envId={envId} id={id} name={r.name} />
          ) : (
            <span id={`k-title-${id}`} className="k-node-title truncate" title={r.name} onDoubleClick={(e) => (e.stopPropagation(), startRename(id))}>
              {r.name}
            </span>
          )}
        </div>
        {problem ? (
          <Tip content={problem.tip}>
            <p className="mt-1 mr-14 h-4 truncate text-xs leading-4 text-crashed">{problem.label}</p>
          </Tip>
        ) : links.length ? (
          <DomainLine links={links} name={r.name} />
        ) : (
          <p className="mt-1 mr-14 h-4 truncate text-xs leading-4 text-fg-subtle" title={about}>
            {systemName(r.source?.image)}
          </p>
        )}
        <div className="mt-1 flex h-[18px] items-center pr-14 text-2xs text-fg-faint">
          {v?.address ? (
            <AddressChip address={v.address} />
          ) : q.isLoading ? (
            <Skeleton className="h-2.5 w-20" />
          ) : q.isError ? (
            <span className="truncate text-fg-subtle" title={errorText(q.error)}>
              Couldn't read it
            </span>
          ) : m.state === "running" ? (
            "Waiting for an address"
          ) : m.state === "none" ? (
            "Deploy to make it"
          ) : null}
        </div>
        <div id={`k-status-${id}`} className="absolute right-16 bottom-3 left-3.5" title={m.state === "failed" || m.state === "crashed" ? r.status?.message : m.state === "unknown" ? v?.message : undefined}>
          <MachineLine m={m} label={pulling} />
        </div>
        <div className="absolute top-3.5 right-3.5 bottom-3.5 w-9">
          <Sparklines id={id} className="block size-full" />
        </div>
        <AnimatePresence>
          {staged && (
            <motion.span
              key="staged"
              aria-label="Staged changes"
              title="Staged changes, not deployed yet"
              className="k-staged-dot absolute -top-1 -right-1 size-3 rounded-full"
              initial={{ scale: 0.5, opacity: 0 }}
              animate={{ scale: 1, opacity: 1 }}
              exit={{ scale: 0.5, opacity: 0, transition: { duration: 0.12 } }}
              transition={spring}
            />
          )}
        </AnimatePresence>
      </div>
    </div>
  );
}
