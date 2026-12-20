// Release actions (D196): the rollout bar, the service card's context menu and
// the palette run these, so every surface asks the same questions. Abort,
// Promote fully, Switch traffic and Switch back confirm first; on a protected
// environment they ask to hold (a production switch).
import { ArrowLeftRight, CirclePause, CirclePlay, FastForward, OctagonX, StepForward, Undo2 } from "lucide-react";
import type { LucideIcon } from "lucide-react";
import { registerActions, type ActionCtx } from "@/actions/registry";
import { qk } from "@/api/queries";
import type { EnvironmentView } from "@/api/types";
import { queryClient } from "@/app/queryClient";
import { errorText } from "@/panel/ops";
import { confirm } from "@/ui/confirm";
import { toast } from "@/ui/toast";
import { allowed, pct, releaseApi, type ReleaseAction, type Rollout } from "./api";
import { putRollout, rolloutOf } from "./live";

interface Spec {
  action: ReleaseAction;
  title: string;
  icon: LucideIcon;
  danger?: boolean;
  done: string;
  /** Asks first; null: runs at once. */
  ask?: (r: Rollout) => { title: string; body: string; label: string } | null;
}

const old = "the old version";
export const RELEASE_ACTIONS: Spec[] = [
  { action: "promote", title: "Promote", icon: StepForward, done: "Promoted to the next step" },
  {
    action: "promote-full",
    title: "Promote fully",
    icon: FastForward,
    done: "Promoting fully",
    ask: (r) => ({
      title: "Promote fully?",
      body: `The new version takes all traffic now (it has ${pct(r.weight)}), skipping the remaining steps and analysis, and ${old} stops.`,
      label: "Promote fully",
    }),
  },
  { action: "pause", title: "Pause release", icon: CirclePause, done: "Release paused" },
  { action: "resume", title: "Resume release", icon: CirclePlay, done: "Release resumed" },
  {
    action: "abort",
    title: "Abort release",
    icon: OctagonX,
    danger: true,
    done: "Aborting: the new version's share goes to 0",
    ask: (r) => ({
      title: "Abort this release?",
      body: `All traffic goes back to ${old} (the new version has ${pct(r.weight)} now), then the new version drains and stops. Visitors pinned to it move back on their next request.`,
      label: "Abort release",
    }),
  },
  {
    action: "switch",
    title: "Switch traffic",
    icon: ArrowLeftRight,
    done: "Switching traffic to the new version",
    ask: () => ({
      title: "Switch traffic to the new version?",
      body: "Every request goes to the new version. The old version keeps running for a while, so you can switch back.",
      label: "Switch traffic",
    }),
  },
  {
    action: "switch-back",
    title: "Switch back",
    icon: Undo2,
    danger: true,
    done: "Switching back to the old version",
    ask: () => ({
      title: "Switch back to the old version?",
      body: "Every request goes to the old version again, and the new one drains and stops.",
      label: "Switch back",
    }),
  },
];

const protectedEnv = (envId: string) => !!queryClient.getQueryData<EnvironmentView>(qk.env(envId))?.environment.protected;

/** Runs one action on a rollout, asking first when it needs to. Returns false when cancelled. */
export async function runRelease(r: Rollout, action: ReleaseAction): Promise<boolean> {
  const spec = RELEASE_ACTIONS.find((s) => s.action === action)!;
  const q = spec.ask?.(r);
  if (q) {
    const prod = protectedEnv(r.environmentId);
    const ok = await confirm({ title: q.title, body: q.body, confirmLabel: prod ? `Hold to ${q.label.toLowerCase()}` : q.label, hold: prod, danger: spec.danger || prod });
    if (!ok) return false;
  }
  try {
    const out = await releaseApi.act(r.id, action);
    if (out) putRollout(out);
    toast({ title: spec.done, tone: "success" });
  } catch (e) {
    toast({ title: `Couldn't ${spec.title.toLowerCase()}`, description: errorText(e), tone: "danger" });
  }
  return true;
}

/** The rollout an action targets: a deployment subject first, else the targeted service's newest release. */
function target(c: ActionCtx): Rollout | undefined {
  const envId = c.subject?.envId ?? c.envId;
  const rid = c.subject?.resourceId ?? c.targets[0];
  if (!envId || !rid) return undefined;
  const r = rolloutOf(envId, rid);
  return r && (!c.subject?.deploymentId || r.id === c.subject.deploymentId) ? r : undefined;
}

const reason = (r: Rollout | undefined, a: ReleaseAction): string | false => {
  if (!r) return "No release is running for this service";
  if (allowed(r).has(a)) return false;
  return `The release is ${r.state}`;
};

registerActions(
  RELEASE_ACTIONS.map((s) => ({
    id: `release.${s.action}`,
    title: s.title,
    group: "Release",
    icon: s.icon,
    danger: s.danger,
    keywords: ["release", "canary", "blue-green", "rollout"],
    when: (c: ActionCtx) => !!target(c),
    disabled: (c: ActionCtx) => reason(target(c), s.action),
    run: async (c: ActionCtx) => {
      const r = target(c);
      if (r) await runRelease(r, s.action);
    },
  })),
);
