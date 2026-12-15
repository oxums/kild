// Small pieces shared by the Data tab's sections.
import { AlertTriangle, ArrowRight, Braces, Database, Eye, FileStack, KeyRound, Rocket, RotateCw, Table2 } from "lucide-react";
import { motion } from "motion/react";
import type { ReactNode, Ref } from "react";
import { runAction } from "@/actions/registry";
import { cn } from "@/lib/cn";
import { useSpring } from "@/lib/motion";
import { Button } from "@/ui/button";
import { problemOf } from "./logic";
import type { ObjectKind } from "./types";

/** An error where the action happened: the server's title and detail (what, why, fix), never a bare "Error". */
export function Problem({ error, onRetry, className, ref }: { error: unknown; onRetry?: () => unknown; className?: string; ref?: Ref<HTMLDivElement> }) {
  const p = problemOf(error);
  const spring = useSpring("bouncy");
  return (
    <motion.div
      ref={ref}
      role="alert"
      initial={{ opacity: 0, scale: 0.97, y: -2 }}
      animate={{ opacity: 1, scale: 1, y: 0 }}
      exit={{ opacity: 0, scale: 0.98 }}
      transition={spring}
      className={cn("flex items-start gap-2.5 rounded-md bg-danger/[0.08] p-2.5 text-[13px] shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-danger)_30%,transparent)]", className)}
    >
      <AlertTriangle aria-hidden size={15} className="mt-0.5 shrink-0 text-danger" />
      <div className="min-w-0 flex-1">
        <div className="font-medium text-fg">{p.title}</div>
        {p.detail && <div className="mt-0.5 text-xs text-pretty break-words text-fg-muted">{p.detail}</div>}
      </div>
      {onRetry && (
        <Button size="xs" variant="ghost" icon={RotateCw} onClick={() => onRetry() as Promise<unknown>}>
          Retry
        </Button>
      )}
    </motion.div>
  );
}

const kindIcons = { table: Table2, view: Eye, collection: Braces, keyspace: KeyRound, database: Database } as const;

export function KindIcon({ kind, className }: { kind: ObjectKind | string; className?: string }) {
  const Icon = kindIcons[kind as ObjectKind] ?? Table2;
  return <Icon aria-hidden size={13} strokeWidth={1.8} className={cn("shrink-0", className)} />;
}

/** Redis type chip, coloured per type with the metric tokens so themes recolour it. */
const typeTone: Record<string, string> = {
  string: "text-net-in bg-net-in/12",
  hash: "text-cpu bg-cpu/12",
  list: "text-net-out bg-net-out/12",
  set: "text-ram bg-ram/12",
  zset: "text-staged bg-staged/12",
  stream: "text-live bg-live/12",
};
export function TypeChip({ type, className }: { type: string; className?: string }) {
  return (
    <span className={cn("inline-flex h-4 shrink-0 items-center rounded-full px-1.5 font-mono text-[10px] leading-none", typeTone[type] ?? "bg-tint/8 text-fg-muted", className)}>
      {type}
    </span>
  );
}

/** A fixed-height row of controls above a list or grid, so nothing below moves when its contents change. */
export function Toolbar({ children, className }: { children: ReactNode; className?: string }) {
  return <div className={cn("flex h-8 shrink-0 items-center gap-1.5", className)}>{children}</div>;
}

/** "Staged" with Review and Deploy (the canvas bar's actions), after a change that goes through the draft. */
export function StagedNote({ envId, children, ref }: { envId: string; children: ReactNode; ref?: Ref<HTMLDivElement> }) {
  const spring = useSpring("bouncy");
  return (
    <motion.div
      ref={ref}
      initial={{ opacity: 0, y: 6, scale: 0.98 }}
      animate={{ opacity: 1, y: 0, scale: 1 }}
      exit={{ opacity: 0, scale: 0.98 }}
      transition={spring}
      className="flex items-center gap-2 rounded-md bg-staged/[0.08] p-2.5 text-xs shadow-[inset_0_0_0_1px_color-mix(in_oklab,var(--color-staged)_30%,transparent)]"
    >
      <span className="size-1.5 shrink-0 rounded-full bg-staged" />
      <span className="min-w-0 flex-1 text-pretty text-fg-muted">{children}</span>
      <Button size="xs" variant="ghost" icon={FileStack} onClick={() => runAction("canvas.review", { envId })}>
        Review
      </Button>
      <Button size="xs" variant="primary" icon={Rocket} iconRight={ArrowRight} onClick={() => runAction("canvas.deploy", { envId }) as Promise<unknown>}>
        Deploy
      </Button>
    </motion.div>
  );
}
